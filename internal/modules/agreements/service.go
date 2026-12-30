// Package agreements makes the plan agreement of a company: the general terms with a schedule of its
// own plan, price and dates. An admin of the company reads it, downloads it and accepts it; what
// was accepted is kept unchanged with who accepted it, when and from where (PlanAgreement).
package agreements

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/config"
	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/planagreement"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

var (
	// ErrNoPlan means the company has no plan, so there is nothing to agree on.
	ErrNoPlan = errors.New("this business has no plan yet")
	// ErrNotNeeded means the company is free of all subscription rules.
	ErrNotNeeded = errors.New("this business does not need a plan agreement")
	// ErrInvalid marks input a user can correct; the text after it says how.
	ErrInvalid = errors.New("invalid request")
	// ErrNotFound means there is no such accepted agreement for the company.
	ErrNotFound = errors.New("agreement not found")
	// ErrChanged means the plan, the price or the terms changed while the signer was reading.
	ErrChanged = errors.New("the agreement changed while you were reading it; read the new one and accept again")
)

// Service builds, records and sends plan agreements.
type Service struct {
	orm              *ent.Client
	db               *sql.DB
	subs             *subscriptions.Service
	provider         Provider
	platformTenantID uuid.UUID
	mail             mailer
	logos            logoCache
	log              *zap.Logger
	now              func() time.Time
}

// Options are the parts of the service's configuration the agreements need.
type Options struct {
	Provider         config.ProviderConfig
	PlatformTenantID uuid.UUID
	// Auth and Notifications send the copies by email; without them nothing is sent.
	Auth, Notifications *serviceclient.Client
	InternalKey         string
	// UIBaseURL is the dashboard's address, for the link in the email.
	UIBaseURL string
}

// New creates the service.
func New(orm *ent.Client, db *sql.DB, subs *subscriptions.Service, o Options, log *zap.Logger) *Service {
	return &Service{
		orm: orm, db: db, subs: subs, provider: Provider(o.Provider), platformTenantID: o.PlatformTenantID,
		mail: mailer{auth: o.Auth, notifications: o.Notifications, key: o.InternalKey, uiBase: strings.TrimRight(o.UIBaseURL, "/")},
		log:  log.Named("agreements"), now: time.Now,
	}
}

// AcceptInput is what a signer sends, with what the request says about them.
type AcceptInput struct {
	Checkout
	// SHA256 is the fingerprint of the agreement the signer read.
	SHA256     string
	Name       string
	Title      string
	Authorised bool // the box that says they read it and may sign for the business

	UserID    uuid.UUID
	Email     string
	IP        string
	UserAgent string
}

func (in *AcceptInput) check() error {
	in.Name, in.Title = strings.Join(strings.Fields(in.Name), " "), strings.Join(strings.Fields(in.Title), " ")
	if len(strings.Fields(in.Name)) < 2 || !hasLetters(in.Name) || len([]rune(in.Name)) > 120 {
		return fmt.Errorf("%w: enter your full name, first name and family name", ErrInvalid)
	}
	if len([]rune(in.Title)) < 2 || !hasLetters(in.Title) || len([]rune(in.Title)) > 120 {
		return fmt.Errorf("%w: enter your job title", ErrInvalid)
	}
	if !in.Authorised {
		return fmt.Errorf("%w: confirm that you read the agreement and may sign for the business", ErrInvalid)
	}
	if in.UserID == uuid.Nil {
		return fmt.Errorf("%w: sign in with your own account to accept", ErrInvalid)
	}
	if a, err := mail.ParseAddress(in.Email); err != nil || a.Address != in.Email {
		return fmt.Errorf("%w: your account has no email address; add one in your profile first", ErrInvalid)
	}
	if ua := []rune(in.UserAgent); len(ua) > 500 {
		in.UserAgent = string(ua[:500])
	}
	return nil
}

func hasLetters(s string) bool { return strings.IndexFunc(s, unicode.IsLetter) >= 0 }

// Accept records the acceptance of the agreement the signer read. The agreement is built again here
// and must have the same fingerprint, so what is kept is what was on the screen. Accepting the same
// text twice returns the first record.
func (s *Service) Accept(ctx context.Context, tenantID uuid.UUID, in AcceptInput) (*ent.PlanAgreement, error) {
	if err := in.check(); err != nil {
		return nil, err
	}
	d, err := s.Draft(ctx, tenantID, in.Checkout)
	if err != nil {
		return nil, err
	}
	if d.SHA256 != in.SHA256 {
		return nil, ErrChanged
	}
	a := Acceptance{
		Name: in.Name, Title: in.Title, Email: in.Email, Statement: Statement(d.Document),
		// Postgres keeps microseconds; the PDF and the row must show the same moment.
		At: s.now().UTC().Truncate(time.Microsecond), IP: in.IP, UserAgent: in.UserAgent, SHA256: d.SHA256,
	}
	pdf, err := s.render(ctx, d.Document, &a)
	if err != nil {
		return nil, err
	}

	tx, err := s.orm.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("start transaction: %w", err)
	}
	row, created, err := s.save(ctx, tx, tenantID, d, in, a, pdf)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("save the agreement: %w", err)
	}
	if created {
		s.log.Info("plan agreement accepted", zap.String("tenant_id", tenantID.String()), zap.String("agreement_id", row.ID.String()),
			zap.String("plan_code", row.PlanCode), zap.String("terms_version", row.TermsVersion))
		s.sendSoon(ctx, row.ID)
	}
	return row, nil
}

func (s *Service) save(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, d *Draft, in AcceptInput, a Acceptance, pdf []byte) (row *ent.PlanAgreement, created bool, err error) {
	// One acceptance at a time for a company, so a double click makes one record.
	if err := tx.Tenant.UpdateOneID(tenantID).SetUpdatedAt(a.At).Exec(ctx); err != nil {
		return nil, false, fmt.Errorf("lock company: %w", err)
	}
	doc := d.Document
	last, err := tx.PlanAgreement.Query().
		Where(planagreement.TenantIDEQ(tenantID)).
		Order(ent.Desc(planagreement.FieldAcceptedAt), ent.Desc(planagreement.FieldID)).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, false, fmt.Errorf("load the last agreement: %w", err)
	}
	if last != nil && last.DocumentSha256 == d.SHA256 && last.Source == d.Source {
		return last, false, nil
	}
	create := tx.PlanAgreement.Create().
		SetTenantID(tenantID).
		SetSource(d.Source).
		SetTermsVersion(doc.TermsVersion).
		SetPlanID(doc.PlanID).SetPlanCode(doc.PlanCode).SetPlanName(doc.PlanName).
		SetPrice(doc.Price).SetCurrency(doc.Currency).SetBillingCycle(doc.BillingCycle).
		SetDocument(string(d.raw)).SetDocumentSha256(d.SHA256).
		SetPdf(pdf).SetPdfSha256(fingerprint(pdf)).
		SetAcceptedBy(in.UserID).SetSignerName(a.Name).SetSignerTitle(a.Title).SetSignerEmail(a.Email).
		SetStatement(a.Statement).SetAcceptedAt(a.At).SetIPAddress(a.IP).SetUserAgent(a.UserAgent).
		SetMailNextAt(a.At)
	if d.sub != nil {
		create.SetTenantSubscriptionID(d.sub.ID)
		// The subscription carries its last acceptance too, as a first checkout already writes it.
		if d.sub.PlanID == doc.PlanID {
			if err := tx.TenantSubscription.UpdateOneID(d.sub.ID).
				SetTermsVersion(doc.TermsVersion).SetTermsAcceptedAt(a.At).SetTermsAcceptedBy(in.UserID).
				Exec(ctx); err != nil {
				return nil, false, fmt.Errorf("mark the subscription: %w", err)
			}
		}
	}
	if row, err = create.Save(ctx); err != nil {
		return nil, false, fmt.Errorf("save the agreement: %w", err)
	}
	if err := s.subs.WriteOutboxEventTx(ctx, tx, tenantID, "subscription", row.ID, "agreement_accepted", map[string]any{
		"tenant_id": tenantID.String(), "agreement_id": row.ID.String(), "terms_version": row.TermsVersion,
		"plan_code": row.PlanCode, "price": row.Price, "currency": row.Currency, "billing_cycle": row.BillingCycle,
		"accepted_at": row.AcceptedAt.Format(time.RFC3339), "accepted_by": row.AcceptedBy.String(), "document_sha256": row.DocumentSha256,
	}); err != nil {
		return nil, false, fmt.Errorf("write the event: %w", err)
	}
	return row, true, nil
}
