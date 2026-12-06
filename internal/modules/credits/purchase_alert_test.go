package credits

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// notificationsMessage is notifications-api's CreateMessageRequest, field for field; the fake refuses
// unknown fields, which notifications-api itself would drop silently.
type notificationsMessage struct {
	Channel  string         `json:"channel"`
	Tenant   string         `json:"tenant"`
	Template string         `json:"template"`
	Data     map[string]any `json:"data"`
	To       []string       `json:"to"`
	Cc       []string       `json:"cc"`
	Metadata map[string]any `json:"metadata"`
}

func TestPurchaseAlertEmailsTheAlertList(t *testing.T) {
	settings := `{"slack_webhook_url":"","alert_email_to":"ops@example.test, owner@example.test"}`
	var got []notificationsMessage
	var idem []string
	mailStatus := http.StatusAccepted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "svc-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/s2s/platform-alert-settings":
			_, _ = w.Write([]byte(settings))
		case "POST /api/v1/notifications/messages":
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			var m notificationsMessage
			if err := dec.Decode(&m); err != nil {
				t.Errorf("notifications-api would not read this body: %v", err)
			}
			got, idem = append(got, m), append(idem, r.Header.Get("Idempotency-Key"))
			w.WriteHeader(mailStatus)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client := func() *serviceclient.Client {
		return serviceclient.New(serviceclient.DefaultConfig(srv.URL, "fake", zap.NewNop()))
	}
	send := NewPurchaseAlert(client(), client(), "svc-key", zap.NewNop())
	is := PurchaseIssue{TenantID: uuid.New(), IntentID: uuid.New(), Attempts: 8, LastError: "treasury 503"}
	if err := send(context.Background(), is, "Alpha Shop"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Channel != "email" || got[0].Template != "shared/generic_notification" || len(got[0].To) != 2 || got[0].To[1] != "owner@example.test" {
		t.Fatalf("message %+v", got)
	}
	msg, _ := got[0].Data["message"].(string)
	if !strings.Contains(msg, "Alpha Shop") || !strings.Contains(msg, is.IntentID.String()) || idem[0] != "credit-purchase-failed-"+is.IntentID.String() {
		t.Fatalf("message %q key %q", msg, idem[0])
	}
	mailStatus = http.StatusBadRequest
	if err := send(context.Background(), is, "Alpha Shop"); err == nil {
		t.Fatal("a refused email is not a sent alert")
	}
	settings = `{}`
	if err := send(context.Background(), is, "Alpha Shop"); !errors.Is(err, ErrNoAlertChannel) {
		t.Fatalf("no channel configured: %v", err)
	}
}

func TestSlackErrorsHideTheWebhook(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL + "/services/webhook-path"
	if err := postSlack(context.Background(), srv.Client(), url, "x"); err == nil || strings.Contains(err.Error(), "webhook-path") {
		t.Fatalf("refused: %v", err)
	}
	srv.Close()
	if err := postSlack(context.Background(), http.DefaultClient, url, "x"); err == nil || strings.Contains(err.Error(), "webhook-path") {
		t.Fatalf("unreachable: %v", err)
	}
}

// reconcileSettings are read from service_configs, so the whole run uses these.
func (f *fixture) setReconcile(t *testing.T, key, value string) {
	t.Helper()
	if err := f.orm.ServiceConfig.Create().SetConfigKey(key).SetConfigValue(value).SetConfigType("int").Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A purchase that gives up raises one alert. A failed send is retried later, and once it went out no
// later run sends it again.
func TestGivingUpAlertsOnceInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.withTreasury(t).Store(true)
	f.setReconcile(t, ReconcileMaxAttemptsKey, "2")
	ctx, now, intent := context.Background(), time.Now().UTC(), uuid.New()
	calls, fail := 0, true
	f.svc.WithPurchaseAlert(func(_ context.Context, is PurchaseIssue, name string) error {
		calls++
		if is.IntentID != intent || is.TenantID != f.tenantID || name != "Alpha" || is.LastError == "" {
			t.Errorf("alert %+v for %q", is, name)
		}
		if fail {
			return errors.New("notifications down")
		}
		return nil
	})
	f.queue(t, intent, now)
	run := func(at time.Time) {
		t.Helper()
		if _, err := f.svc.RunPurchaseReconcile(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	run(now)
	if calls != 0 {
		t.Fatal("alerted while it is still retrying")
	}
	now = now.Add(24 * time.Hour)
	run(now) // the last attempt: gives up, and the first alert fails
	run(now) // not due yet
	if calls != 1 {
		t.Fatalf("%d alerts, want 1", calls)
	}
	if is := f.issues(t); is[0].Status != PurchaseFailed || is[0].SupportAlerted {
		t.Fatalf("support_alerted before any alert went out: %+v", is)
	}
	defer func() {
		if is := f.issues(t); !is[0].SupportAlerted {
			t.Errorf("support_alerted missing after the alert: %+v", is)
		}
	}()
	fail = false
	for i := 1; i <= 3; i++ {
		run(now.Add(time.Duration(i) * 24 * time.Hour))
	}
	at, attempts, next, err := f.svc.reconcile().purchaseAlerted(ctx, intent)
	if err != nil || calls != 2 || at == nil || attempts != 2 || next != nil {
		t.Fatalf("calls %d alerted %v attempts %d next %v err %v", calls, at, attempts, next, err)
	}
}

// An alert that never gets through stops after the attempt limit.
func TestAlertRetriesAreBoundedInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.withTreasury(t).Store(true)
	f.setReconcile(t, ReconcileMaxAttemptsKey, "3")
	ctx, now, intent := context.Background(), time.Now().UTC(), uuid.New()
	calls := 0
	f.svc.WithPurchaseAlert(func(context.Context, PurchaseIssue, string) error { calls++; return errors.New("down") })
	f.queue(t, intent, now)
	for i := 0; i < 12; i++ {
		if _, err := f.svc.RunPurchaseReconcile(ctx, now.Add(time.Duration(i)*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	at, _, next, err := f.svc.reconcile().purchaseAlerted(ctx, intent)
	if err != nil || calls != 3 || at != nil || next != nil {
		t.Fatalf("calls %d alerted %v next %v err %v", calls, at, next, err)
	}
}

// An old pod queues a purchase in metadata after the migrator ran: the next run moves and grants it.
func TestRunPicksUpAPurchaseAnOldPodQueuedInMetadata(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.withTreasury(t)
	ctx, now := context.Background(), time.Now().UTC()
	meta := map[string]any{"keep": "me", "credit_purchase_reconcile": map[string]any{uuid.NewString(): map[string]any{
		"status": "retrying", "attempts": 0, "next_attempt_at": now.Add(-time.Minute).Format(time.RFC3339Nano),
		"first_seen_at": now.Add(-time.Hour).Format(time.RFC3339Nano)}}}
	if err := f.orm.TenantSubscription.UpdateOneID(f.subID).SetMetadata(meta).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := f.svc.RunPurchaseReconcile(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	sub, err := f.orm.TenantSubscription.Get(ctx, f.subID)
	if err != nil || len(sub.Metadata) != 1 || sub.Metadata["keep"] != "me" {
		t.Fatalf("metadata %v %v", sub, err)
	}
	if got := f.bal(t, "sms"); got != 100 || len(f.issues(t)) != 0 {
		t.Fatalf("balance %d issues %+v", got, f.issues(t))
	}
}
