package credits

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/platform/backoff"
)

// A paid purchase that reached the failed state needs a person, and the billing page tells the
// tenant that support knows. The reconcile run sends one alert per purchase on the channels every
// platform alert uses: the Slack webhook and email list in auth-api's platform_alert_channels,
// email going through notifications-api. The row records the alert, so it is sent once, and a
// failed send is retried with the same backoff and attempt limit as a grant.

// ErrNoAlertChannel means nobody can be told until a platform admin sets a channel in auth-api.
var ErrNoAlertChannel = errors.New("no Slack webhook or alert email is set in platform_alert_channels")

// PurchaseAlert tells the platform admins about one failed purchase. nil means it was accepted.
type PurchaseAlert func(ctx context.Context, is PurchaseIssue, tenantName string) error

// WithPurchaseAlert sets how failed purchases are reported.
func (s *Service) WithPurchaseAlert(a PurchaseAlert) *Service {
	s.purchaseAlert = a
	return s
}

// NewPurchaseAlert sends on Slack and email. One channel that accepts it is enough: retrying the
// other would repeat the alert.
func NewPurchaseAlert(auth, notifications *serviceclient.Client, internalKey string, log *zap.Logger) PurchaseAlert {
	slack := &http.Client{Timeout: 8 * time.Second}
	key := map[string]string{"X-API-Key": internalKey}
	return func(ctx context.Context, is PurchaseIssue, tenantName string) error {
		resp, err := auth.Get(ctx, "/api/v1/s2s/platform-alert-settings", key)
		if err != nil {
			return fmt.Errorf("platform alert settings: %w", err)
		}
		if !resp.IsSuccess() {
			return fmt.Errorf("platform alert settings: status %d", resp.StatusCode)
		}
		var ch struct {
			Slack string `json:"slack_webhook_url"`
			Email string `json:"alert_email_to"`
		}
		if err := resp.DecodeJSON(&ch); err != nil {
			return fmt.Errorf("platform alert settings: %w", err)
		}
		title := "A paid credit purchase was not granted"
		text := fmt.Sprintf("%s (tenant %s) paid for credits, but the credits could not be added after %d attempts. "+
			"Payment intent: %s. Last error: %s. Fix the cause, then grant it as platform owner with "+
			"POST /api/v1/admin/tenants/%s/credits/purchases/%s/grant on subscriptions-api. Do not add the units by hand: "+
			"a later confirm would add them again.",
			tenantName, is.TenantID, is.Attempts, is.IntentID, is.LastError, is.TenantID, is.IntentID)

		sent := false
		var errs []error
		if strings.HasPrefix(ch.Slack, "https://") {
			if err := postSlack(ctx, slack, ch.Slack, ":warning: "+title+"\n"+text); err != nil {
				errs = append(errs, err)
			} else {
				sent = true
			}
		}
		if to := splitAddresses(ch.Email); len(to) > 0 {
			resp, err := notifications.Post(ctx, "/api/v1/notifications/messages", map[string]any{
				"channel": "email", "tenant": "codevertex", "template": "shared/generic_notification", "to": to,
				"data":     map[string]any{"name": "team", "title": title, "message": text},
				"metadata": map[string]any{"subject": title + ": " + tenantName},
			}, map[string]string{"X-API-Key": internalKey, "Idempotency-Key": "credit-purchase-failed-" + is.IntentID.String()})
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("alert email: %w", err))
			case !resp.IsSuccess():
				errs = append(errs, fmt.Errorf("alert email: status %d", resp.StatusCode))
			default:
				sent = true
			}
		}
		if sent {
			if len(errs) > 0 {
				log.Warn("credit purchase alert went out on one channel only", zap.Error(errors.Join(errs...)))
			}
			return nil
		}
		if len(errs) == 0 {
			return ErrNoAlertChannel
		}
		return errors.Join(errs...)
	}
}

// postSlack posts to an incoming webhook. Its errors never carry the webhook URL, which is a secret.
func postSlack(ctx context.Context, c *http.Client, hook, text string) error {
	body, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hook, bytes.NewReader(body))
	if err != nil {
		return errors.New("alert slack: the webhook is not a valid URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return errors.New("alert slack: the webhook could not be reached")
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("alert slack: status %d", resp.StatusCode)
	}
	return nil
}

func splitAddresses(list string) []string {
	var out []string
	for _, a := range strings.Split(list, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// sendPurchaseAlerts sends the due alerts, at most Batch of them, each claimed on its own.
func (s *Service) sendPurchaseAlerts(ctx context.Context, now time.Time, set ReconcileSettings) error {
	if s.purchaseAlert == nil {
		return nil
	}
	store := s.reconcile()
	for i := 0; i < set.Batch; i++ {
		is, attempt, tenantName, ok, err := store.claimAlert(ctx, now, now.Add(reconcileLease), set.MaxAttempts)
		if err != nil || !ok {
			return err
		}
		actx, cancel := context.WithTimeout(ctx, set.AttemptTimeout)
		aerr := s.purchaseAlert(actx, is, tenantName)
		cancel()
		var next *time.Time
		if aerr != nil {
			fields := append(issueFields(is, set), zap.Int("alert_attempt", attempt), zap.Error(aerr))
			if attempt >= set.MaxAttempts {
				s.log.Error("platform admins were not told about a failed credit purchase; no more tries", fields...)
			} else {
				t := now.Add(backoff.Delay(attempt, set.RetryBase, set.RetryCap))
				next = &t
				if errors.Is(aerr, ErrNoAlertChannel) {
					s.log.Error("a paid credit purchase failed and no platform alert channel is configured", fields...)
				} else {
					s.log.Warn("credit purchase alert failed, retrying later", fields...)
				}
			}
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = store.saveAlert(sctx, is, attempt, aerr == nil, next)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

// claimAlert takes the next due alert, counts the attempt and holds it until lease.
func (st reconcileStore) claimAlert(ctx context.Context, now, lease time.Time, maxAttempts int) (is PurchaseIssue, attempt int, tenantName string, ok bool, err error) {
	if st.db == nil {
		return is, 0, "", false, errNoLedgerDB
	}
	rows, err := st.db.QueryContext(ctx, `
		WITH due AS (
			SELECT id FROM credit_purchase_retries
			WHERE status = 'failed' AND alerted_at IS NULL AND alert_attempts < $3 AND next_alert_at <= $1
			ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE credit_purchase_retries r SET alert_attempts = r.alert_attempts + 1, next_alert_at = $2, updated_at = now()
		FROM due WHERE r.id = due.id
		RETURNING r.tenant_id, r.intent_id, r.status, r.attempts, r.last_error, r.alert_attempts,
			COALESCE((SELECT t.name FROM tenants t WHERE t.id = r.tenant_id), 'Unknown tenant')`, now, lease, maxAttempts)
	if err != nil {
		return is, 0, "", false, fmt.Errorf("claim credit purchase alert: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return is, 0, "", false, rows.Err()
	}
	if err := rows.Scan(&is.TenantID, &is.IntentID, &is.Status, &is.Attempts, &is.LastError, &attempt, &tenantName); err != nil {
		return is, 0, "", false, fmt.Errorf("claim credit purchase alert: %w", err)
	}
	return is, attempt, tenantName, true, rows.Err()
}

func (st reconcileStore) saveAlert(ctx context.Context, is PurchaseIssue, attempt int, sent bool, next *time.Time) error {
	if _, err := st.db.ExecContext(ctx, `
		UPDATE credit_purchase_retries
		SET alerted_at = CASE WHEN $4 THEN now() END, next_alert_at = $5, updated_at = now()
		WHERE tenant_id = $1 AND intent_id = $2 AND alert_attempts = $3 AND alerted_at IS NULL`,
		is.TenantID, is.IntentID, attempt, sent, next); err != nil {
		return fmt.Errorf("save credit purchase alert: %w", err)
	}
	return nil
}

// purchaseAlerted is when the one alert for a purchase went out, for tests and support.
func (st reconcileStore) purchaseAlerted(ctx context.Context, intentID uuid.UUID) (at *time.Time, attempts int, next *time.Time, err error) {
	err = st.db.QueryRowContext(ctx, `SELECT alerted_at, alert_attempts, next_alert_at FROM credit_purchase_retries WHERE intent_id = $1`,
		intentID).Scan(&at, &attempts, &next)
	return at, attempts, next, err
}
