package agreements

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/planagreement"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// Whether a company has to accept.
const (
	StatusWaiting   = "waiting"
	StatusAccepted  = "accepted"
	StatusNotNeeded = "not_needed" // no plan, or free of all subscription rules
)

// Why a company is asked to accept.
const (
	ReasonFirst = "first"
	ReasonTerms = "terms"
	ReasonPlan  = "plan"
	ReasonPrice = "price"
)

// samePrice is the largest difference between two equal prices.
const samePrice = 0.005

// State tells whether the company accepted the agreement of the plan and price it has now.
type State struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`

	TermsVersion string  `json:"terms_version"`
	PlanCode     string  `json:"plan_code,omitempty"`
	PlanName     string  `json:"plan_name,omitempty"`
	Price        float64 `json:"price"`
	Currency     string  `json:"currency,omitempty"`

	// AcceptedID is the accepted agreement in force; nil while waiting.
	AcceptedID *uuid.UUID `json:"accepted_id,omitempty"`
	// Last is the newest accepted agreement, which may be of an earlier plan, price or terms.
	Last *Summary `json:"last,omitempty"`
}

// Summary is an accepted agreement in a list, without its text.
type Summary struct {
	ID           uuid.UUID  `json:"id"`
	AcceptedAt   time.Time  `json:"accepted_at"`
	SignerName   string     `json:"signer_name"`
	SignerTitle  string     `json:"signer_title"`
	SignerEmail  string     `json:"signer_email"`
	TermsVersion string     `json:"terms_version"`
	PlanID       uuid.UUID  `json:"-"`
	PlanCode     string     `json:"plan_code"`
	PlanName     string     `json:"plan_name"`
	Price        float64    `json:"price"`
	Currency     string     `json:"currency"`
	BillingCycle string     `json:"billing_cycle"`
	Source       string     `json:"source"`
	SHA256       string     `json:"document_sha256"`
	MailedAt     *time.Time `json:"mailed_at,omitempty"`
}

// Company is a row of the platform owner's list.
type Company struct {
	TenantID           uuid.UUID `json:"tenant_id"`
	TenantName         string    `json:"tenant_name"`
	TenantSlug         string    `json:"tenant_slug"`
	SubscriptionStatus string    `json:"subscription_status"`
	State
	planID uuid.UUID
}

// Filter narrows the platform owner's list.
type Filter struct {
	Status string // waiting, accepted or empty for both
	Search string // company name or account
	Limit  int
	Offset int
}

// stateSQL is the one rule of what counts as accepted, for one company and for the list. The
// agreement that counts is the newest one accepted in the dashboard, or a newer one accepted at a
// checkout when it is for the plan the company has: an abandoned checkout for another plan changes
// nothing. It is still good while the terms version, the plan and the price are the same.
const stateSQL = `
WITH cur AS (
	SELECT t.id AS tenant_id, t.name AS tenant_name, t.slug AS tenant_slug, ts.status::text AS sub_status,
		p.id AS plan_id, p.plan_code, p.name AS plan_name, COALESCE(NULLIF(p.currency, ''), 'KES') AS currency,
		COALESCE(ts.custom_base_price, p.base_price) AS price
	FROM tenant_subscriptions ts
	JOIN tenants t ON t.id = ts.tenant_id
	JOIN subscription_plans p ON p.id = ts.plan_id
	WHERE ts.status <> 'CANCELLED' AND NOT t.subscription_exempt AND t.id <> $2
		AND t.slug <> ALL (string_to_array($3, ','))
		AND ($4::uuid IS NULL OR t.id = $4::uuid)
		AND ($5 = '' OR t.name ILIKE $5 OR t.slug ILIKE $5)
), st AS (
	SELECT cur.*, CASE WHEN a.terms_version = $1 AND a.plan_id = cur.plan_id AND abs(a.price - cur.price) < 0.005 THEN a.id END AS accepted_id
	FROM cur
	LEFT JOIN LATERAL (
		SELECT x.id, x.terms_version, x.plan_id, x.price FROM plan_agreements x
		WHERE x.tenant_id = cur.tenant_id AND (x.source = 'dashboard'
			OR (x.terms_version = $1 AND x.plan_id = cur.plan_id AND abs(x.price - cur.price) < 0.005))
		ORDER BY x.accepted_at DESC, x.id DESC LIMIT 1
	) a ON true
)
SELECT st.tenant_id, st.tenant_name, st.tenant_slug, st.sub_status, st.plan_id, st.plan_code, st.plan_name, st.currency, st.price, st.accepted_id,
	l.id, l.accepted_at, l.signer_name, l.signer_title, l.signer_email, l.terms_version, l.plan_id, l.plan_code, l.plan_name,
	l.price, l.currency, l.billing_cycle, l.source, l.document_sha256, l.mailed_at,
	count(*) OVER () AS total
FROM st
LEFT JOIN LATERAL (
	SELECT * FROM plan_agreements y WHERE y.tenant_id = st.tenant_id ORDER BY y.accepted_at DESC, y.id DESC LIMIT 1
) l ON true
WHERE $6 = '' OR ($6 = 'accepted') = (st.accepted_id IS NOT NULL)
ORDER BY (st.accepted_id IS NOT NULL), st.tenant_name, st.tenant_id
LIMIT $7 OFFSET $8`

// State returns the state of one company.
func (s *Service) State(ctx context.Context, tenantID uuid.UUID) (State, error) {
	rows, _, err := s.states(ctx, &tenantID, Filter{Limit: 1})
	if err != nil {
		return State{}, err
	}
	if len(rows) == 0 {
		return State{Status: StatusNotNeeded}, nil
	}
	return rows[0].State, nil
}

// Companies lists the companies that need an agreement, those that did not accept yet first.
func (s *Service) Companies(ctx context.Context, f Filter) ([]Company, int, error) {
	if f.Status != "" && f.Status != StatusWaiting && f.Status != StatusAccepted {
		return nil, 0, fmt.Errorf("%w: status must be waiting or accepted", ErrInvalid)
	}
	return s.states(ctx, nil, f)
}

func (s *Service) states(ctx context.Context, tenantID *uuid.UUID, f Filter) ([]Company, int, error) {
	terms, err := subscriptions.TermsInForce(ctx, s.orm)
	if err != nil {
		return nil, 0, err
	}
	var one any
	if tenantID != nil {
		one = tenantID.String()
	}
	rows, err := s.db.QueryContext(ctx, stateSQL, terms.Version, s.platformTenantID.String(),
		strings.Join(subscriptions.ExemptSlugs(), ","), one, likePattern(f.Search), f.Status, f.Limit, f.Offset)
	if err != nil {
		return nil, 0, fmt.Errorf("query agreement states: %w", err)
	}
	defer rows.Close()
	out, total := []Company{}, 0
	for rows.Next() {
		var c Company
		var accepted, id, planID uuid.NullUUID
		var at, mailed sql.NullTime
		var price sql.NullFloat64
		var name, title, email, version, planCode, planName, currency, cycle, source, sha sql.NullString
		if err := rows.Scan(&c.TenantID, &c.TenantName, &c.TenantSlug, &c.SubscriptionStatus, &c.planID, &c.PlanCode, &c.PlanName,
			&c.Currency, &c.Price, &accepted, &id, &at, &name, &title, &email, &version, &planID, &planCode, &planName,
			&price, &currency, &cycle, &source, &sha, &mailed, &total); err != nil {
			return nil, 0, fmt.Errorf("read agreement state: %w", err)
		}
		c.TermsVersion = terms.Version
		if id.Valid {
			c.Last = &Summary{
				ID: id.UUID, AcceptedAt: at.Time, SignerName: name.String, SignerTitle: title.String, SignerEmail: email.String,
				TermsVersion: version.String, PlanID: planID.UUID, PlanCode: planCode.String, PlanName: planName.String,
				Price: price.Float64, Currency: currency.String, BillingCycle: cycle.String, Source: source.String, SHA256: sha.String,
			}
			if mailed.Valid {
				c.Last.MailedAt = &mailed.Time
			}
		}
		if accepted.Valid {
			c.Status, c.AcceptedID = StatusAccepted, &accepted.UUID
		} else {
			c.Status, c.Reason = StatusWaiting, reason(c)
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}

// reason says what changed since the last accepted agreement.
func reason(c Company) string {
	switch {
	case c.Last == nil:
		return ReasonFirst
	case c.Last.PlanID != c.planID:
		return ReasonPlan
	case math.Abs(c.Last.Price-c.Price) >= samePrice:
		return ReasonPrice
	default:
		return ReasonTerms
	}
}

// likePattern matches text anywhere, with the characters LIKE treats specially taken literally.
func likePattern(q string) string {
	if q = strings.TrimSpace(q); q == "" {
		return ""
	}
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
}

// Accepted lists the accepted agreements of a company, newest first.
func (s *Service) Accepted(ctx context.Context, tenantID uuid.UUID, limit, offset int) ([]Summary, int, error) {
	q := s.orm.PlanAgreement.Query().Where(planagreement.TenantIDEQ(tenantID))
	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count agreements: %w", err)
	}
	// Without the document and the PDF, which are large.
	rows, err := q.Order(ent.Desc(planagreement.FieldAcceptedAt), ent.Desc(planagreement.FieldID)).
		Limit(limit).Offset(offset).
		Select(planagreement.FieldAcceptedAt, planagreement.FieldSignerName, planagreement.FieldSignerTitle, planagreement.FieldSignerEmail,
			planagreement.FieldTermsVersion, planagreement.FieldPlanID, planagreement.FieldPlanCode, planagreement.FieldPlanName,
			planagreement.FieldPrice, planagreement.FieldCurrency, planagreement.FieldBillingCycle, planagreement.FieldSource,
			planagreement.FieldDocumentSha256, planagreement.FieldMailedAt).
		All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list agreements: %w", err)
	}
	out := make([]Summary, 0, len(rows))
	for _, a := range rows {
		out = append(out, summaryOf(a))
	}
	return out, total, nil
}

func summaryOf(a *ent.PlanAgreement) Summary {
	return Summary{
		ID: a.ID, AcceptedAt: a.AcceptedAt, SignerName: a.SignerName, SignerTitle: a.SignerTitle, SignerEmail: a.SignerEmail,
		TermsVersion: a.TermsVersion, PlanID: a.PlanID, PlanCode: a.PlanCode, PlanName: a.PlanName, Price: a.Price,
		Currency: a.Currency, BillingCycle: a.BillingCycle, Source: string(a.Source), SHA256: a.DocumentSha256, MailedAt: a.MailedAt,
	}
}

// View is the agreement a company sees: the accepted one, else the draft to accept.
type View struct {
	State      State     `json:"state"`
	Document   Document  `json:"document"`
	SHA256     string    `json:"document_sha256"`
	Statement  string    `json:"statement"`
	Acceptance *Summary  `json:"acceptance,omitempty"` // nil while it waits
	id         uuid.UUID // of the accepted agreement
	draft      *Draft
}

// View returns the agreement of the plan the company is on, or of the plan it is about to buy.
func (s *Service) View(ctx context.Context, tenantID uuid.UUID, c Checkout) (*View, error) {
	st, err := s.State(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if c.PlanCode == "" && st.AcceptedID != nil {
		return s.acceptedView(ctx, tenantID, *st.AcceptedID, st)
	}
	d, err := s.Draft(ctx, tenantID, c)
	if err != nil {
		return nil, err
	}
	// Someone who comes back to a checkout they already accepted is not asked twice.
	if d.Source == planagreement.SourceCheckout && st.Last != nil && st.Last.SHA256 == d.SHA256 {
		return s.acceptedView(ctx, tenantID, st.Last.ID, st)
	}
	return &View{State: st, Document: d.Document, SHA256: d.SHA256, Statement: Statement(d.Document), draft: d}, nil
}

func (s *Service) acceptedView(ctx context.Context, tenantID, id uuid.UUID, st State) (*View, error) {
	a, err := s.AcceptedPDF(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	sum := summaryOf(a)
	v := &View{State: st, SHA256: a.DocumentSha256, Statement: a.Statement, Acceptance: &sum, id: id}
	if err := json.Unmarshal([]byte(a.Document), &v.Document); err != nil {
		return nil, fmt.Errorf("read the accepted agreement: %w", err)
	}
	return v, nil
}

// ViewPDF is the PDF of what View shows, with its file name.
func (s *Service) ViewPDF(ctx context.Context, tenantID uuid.UUID, c Checkout) ([]byte, string, error) {
	v, err := s.View(ctx, tenantID, c)
	if err != nil {
		return nil, "", err
	}
	if v.draft == nil {
		a, err := s.AcceptedPDF(ctx, tenantID, v.id)
		if err != nil {
			return nil, "", err
		}
		return a.Pdf, FileName(v.Document.Customer.Name, a.AcceptedAt), nil
	}
	b, err := s.PDF(ctx, v.draft)
	return b, "draft-" + FileName(v.Document.Customer.Name, s.now()), err
}

// AcceptedPDF returns the PDF of an accepted agreement exactly as it was made at acceptance.
// tenantID limits it to one company; uuid.Nil, for the platform owner only, does not.
func (s *Service) AcceptedPDF(ctx context.Context, tenantID, id uuid.UUID) (*ent.PlanAgreement, error) {
	q := s.orm.PlanAgreement.Query().Where(planagreement.IDEQ(id))
	if tenantID != uuid.Nil {
		q = q.Where(planagreement.TenantIDEQ(tenantID))
	}
	a, err := q.Only(ctx)
	if ent.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load agreement: %w", err)
	}
	if fingerprint(a.Pdf) != a.PdfSha256 {
		return nil, errors.New("the stored agreement does not match its fingerprint")
	}
	return a, nil
}
