package agreements

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/planagreement"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/platform/backoff"
	"github.com/bengobox/subscription-service/internal/platform/notify"
)

// The accepted agreement goes by email to both sides, right after the acceptance. The row counts
// the tries: a failed send is tried again by a job (jobs/agreement_mail.go), and after maxMailTries it stops and
// the platform owner can send it again by hand. Each side has its own idempotency key, so a retry
// for one side does not send the other a second copy.
const (
	maxMailTries  = 5
	mailLease     = 5 * time.Minute
	mailRetryBase = 15 * time.Minute
	mailRetryCap  = 12 * time.Hour
	mailBatch     = 20
	// maxAttachment keeps the message under the 1 MB limit of the message queue behind
	// notifications-api, where the file travels as base64. A larger one is only linked.
	maxAttachment = 450 << 10
)

// ErrNoMail means the service has no connection to notifications-api.
var ErrNoMail = errors.New("sending email is not set up")

type mailer struct {
	auth, notifications *serviceclient.Client
	key, uiBase         string
}

// sendSoon sends the copies of a new agreement without holding the signer's request.
func (s *Service) sendSoon(ctx context.Context, id uuid.UUID) {
	if s.mail.notifications == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if err := s.trySend(ctx, id); err != nil {
			s.log.Warn("agreement copy not sent", zap.String("agreement_id", id.String()), zap.Error(err))
		}
	}()
}

// SendDue sends the copies that are due, at most one batch, and returns how many went out.
func (s *Service) SendDue(ctx context.Context) (int, error) {
	if s.mail.notifications == nil {
		return 0, nil
	}
	ids, err := s.orm.PlanAgreement.Query().
		Where(planagreement.MailNextAtLTE(s.now()), planagreement.MailAttemptsLT(maxMailTries)).
		Order(ent.Asc(planagreement.FieldMailNextAt)).
		Limit(mailBatch).
		IDs(ctx)
	if err != nil {
		return 0, fmt.Errorf("query agreement copies to send: %w", err)
	}
	sent := 0
	var errs []error
	for _, id := range ids {
		if err := s.trySend(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("agreement %s: %w", id, err))
			continue
		}
		sent++
	}
	return sent, errors.Join(errs...)
}

// trySend claims one agreement and sends its copies. Another replica that got there first makes it
// do nothing.
func (s *Service) trySend(ctx context.Context, id uuid.UUID) error {
	now := s.now()
	n, err := s.orm.PlanAgreement.Update().
		Where(planagreement.IDEQ(id), planagreement.MailNextAtLTE(now), planagreement.MailAttemptsLT(maxMailTries)).
		AddMailAttempts(1).
		SetMailNextAt(now.Add(mailLease)).
		Save(ctx)
	if err != nil || n == 0 {
		return err
	}
	a, err := s.AcceptedPDF(ctx, uuid.Nil, id)
	if err == nil {
		err = s.send(ctx, a, "")
	}
	attempts := maxMailTries
	if a != nil {
		attempts = a.MailAttempts
	}
	return errors.Join(err, s.recordSend(ctx, id, attempts, err))
}

func (s *Service) recordSend(ctx context.Context, id uuid.UUID, attempts int, sendErr error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	up := s.orm.PlanAgreement.UpdateOneID(id)
	switch {
	case sendErr == nil:
		up.SetMailedAt(s.now()).ClearMailNextAt().SetMailError("")
	case attempts >= maxMailTries:
		up.ClearMailNextAt().SetMailError(short(sendErr.Error()))
	default:
		up.SetMailNextAt(s.now().Add(backoff.Delay(attempts, mailRetryBase, mailRetryCap))).SetMailError(short(sendErr.Error()))
	}
	if err := up.Exec(ctx); err != nil {
		return fmt.Errorf("record the email: %w", err)
	}
	return nil
}

func short(s string) string {
	if r := []rune(s); len(r) > 300 {
		return string(r[:300])
	}
	return s
}

// SendAgain sends both copies once more, asked for by the platform owner.
func (s *Service) SendAgain(ctx context.Context, id uuid.UUID) error {
	if s.mail.notifications == nil {
		return ErrNoMail
	}
	a, err := s.AcceptedPDF(ctx, uuid.Nil, id)
	if err != nil {
		return err
	}
	if err := s.send(ctx, a, fmt.Sprintf("-%d", s.now().Unix())); err != nil {
		return err
	}
	return s.recordSend(ctx, id, a.MailAttempts, nil)
}

// send emails the customer and the platform. keySuffix makes a repeated send a new message.
func (s *Service) send(ctx context.Context, a *ent.PlanAgreement, keySuffix string) error {
	company := "the business"
	if t, err := s.orm.Tenant.Get(ctx, a.TenantID); err == nil {
		company = t.Name
	} else if !ent.IsNotFound(err) {
		return fmt.Errorf("load company: %w", err)
	}
	when := a.AcceptedAt.In(nairobi).Format("2 January 2006 at 15:04")
	var files []notify.Attachment
	copyText := "You can download the accepted agreement with the button below."
	if len(a.Pdf) <= maxAttachment {
		files = []notify.Attachment{{Filename: FileName(company, a.AcceptedAt), ContentType: "application/pdf", Content: a.Pdf}}
		copyText = "The accepted agreement is attached. You can download it again at any time with the button below."
	}

	customer, err := s.customerAddresses(ctx, a)
	if err != nil {
		return err
	}
	var errs []error
	if err := notify.SendEmail(ctx, s.mail.notifications, s.mail.key, notify.Email{
		To: customer, Subject: "Your plan agreement for " + a.PlanName,
		Name: a.SignerName, Title: "Your plan agreement is accepted",
		Message:    fmt.Sprintf("On %s you accepted the plan agreement of %s for %s. %s", when, company, a.PlanName, copyText),
		ActionLink: s.mail.uiBase + "/agreement", ActionText: "Open the agreement",
		Attachments: files, Key: "plan-agreement-customer-" + a.ID.String() + keySuffix,
	}); err != nil {
		errs = append(errs, fmt.Errorf("email to the customer: %w", err))
	}

	platform, err := s.platformAddresses(ctx)
	if err != nil {
		errs = append(errs, err)
	} else if err := notify.SendEmail(ctx, s.mail.notifications, s.mail.key, notify.Email{
		To: platform, Subject: "Plan agreement accepted: " + company,
		Name: "team", Title: "A plan agreement was accepted",
		Message:    fmt.Sprintf("%s (%s) accepted the plan agreement of %s for %s on %s.", a.SignerName, a.SignerTitle, company, a.PlanName, when),
		ActionLink: s.mail.uiBase + "/platform/agreements", ActionText: "Open the agreements",
		Attachments: files, Key: "plan-agreement-platform-" + a.ID.String() + keySuffix,
	}); err != nil {
		errs = append(errs, fmt.Errorf("email to the platform: %w", err))
	}
	return errors.Join(errs...)
}

// customerAddresses is the signer and the company's billing email, each once.
func (s *Service) customerAddresses(ctx context.Context, a *ent.PlanAgreement) ([]string, error) {
	to := []string{a.SignerEmail}
	sub, err := s.orm.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(a.TenantID)).Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("load billing email: %w", err)
	}
	if sub != nil {
		if b, _ := sub.Metadata["billing_email"].(string); b != "" && !strings.EqualFold(b, a.SignerEmail) {
			to = append(to, b)
		}
	}
	return to, nil
}

// platformAddresses are the platform's alert addresses, else the provider's own email.
func (s *Service) platformAddresses(ctx context.Context) ([]string, error) {
	if s.mail.auth != nil {
		ch, err := notify.LoadAlertChannels(ctx, s.mail.auth, s.mail.key)
		if err != nil {
			s.log.Warn("agreement copy goes to the provider's own address", zap.Error(err))
		} else if len(ch.Emails) > 0 {
			return ch.Emails, nil
		}
	}
	p, err := s.Provider(ctx)
	if err != nil {
		return nil, err
	}
	if p.Email == "" {
		return nil, errors.New("the platform has no email address for agreements")
	}
	return []string{p.Email}, nil
}

// FileName names the PDF of an agreement: plan-agreement-acme-2026-12-30.pdf.
func FileName(company string, at time.Time) string {
	var b strings.Builder
	for _, r := range strings.ToLower(company) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "customer"
	}
	return "plan-agreement-" + name + "-" + at.In(nairobi).Format("2006-01-02") + ".pdf"
}
