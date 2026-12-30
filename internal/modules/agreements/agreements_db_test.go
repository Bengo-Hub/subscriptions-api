package agreements

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/config"
	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/migrate"
	"github.com/bengobox/subscription-service/internal/ent/outboxevent"
	"github.com/bengobox/subscription-service/internal/ent/planagreement"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// Postgres-backed, skipped unless TEST_DATABASE_URL is set (see the subscriptions package's
// support_agreements_db_test.go).
type fixture struct {
	t    *testing.T
	ctx  context.Context
	db   *sql.DB
	orm  *ent.Client
	subs *subscriptions.Service
	svc  *Service
	now  time.Time

	tenant  *ent.Tenant
	starter *ent.SubscriptionPlan
	higher  *ent.SubscriptionPlan
	sub     *ent.TenantSubscription
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	schemaName := "a_" + uuid.NewString()[:8]
	admin, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schemaName+" CASCADE")
		_ = admin.Close()
	})
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	db, err := sql.Open("pgx", url+sep+"search_path="+schemaName)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, ctx: ctx, db: db, orm: ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db))), now: time.Now().UTC().Truncate(time.Second)}
	t.Cleanup(func() { _ = f.orm.Close() })
	f.must(f.orm.Schema.Create(ctx))
	// Twice, as at every start of the service.
	f.must(migrate.KeepPlanAgreements(ctx, db))
	f.must(migrate.KeepPlanAgreements(ctx, db))

	f.subs = subscriptions.New(f.orm, zap.NewNop(), nil, "", uuid.Nil)
	f.svc = f.service(Options{})
	f.starter = f.plan("ACME_STARTER", 2500, 1)
	f.higher = f.plan("ACME_HIGHER", 4000, 2)
	f.tenant, f.sub = f.company("Acme Duka", "acme", f.starter)
	return f
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// service has no logo address, so no test goes out to the network.
func (f *fixture) service(o Options) *Service {
	o.Provider = config.ProviderConfig{Name: "Provider Ltd", Email: "hello@provider.test"}
	s := New(f.orm, f.db, f.subs, o, zap.NewNop())
	s.now = func() time.Time { return f.now }
	return s
}

func (f *fixture) plan(code string, price float64, order int) *ent.SubscriptionPlan {
	f.t.Helper()
	p, err := f.orm.SubscriptionPlan.Create().SetPlanCode(code).SetName(code).SetDescription("For a small shop").
		SetBillingCycle("MONTHLY").SetBasePrice(price).SetCurrency("KES").SetTierOrder(order).SetServiceTag("pos").
		SetIsPublic(true).SetIsActive(true).SetTierLimitsJSON(map[string]any{"max_users": 5}).Save(f.ctx)
	f.must(err)
	f.must(f.orm.PlanFeature.Create().SetPlanID(p.ID).SetFeatureCode("stock_take").SetIsIncluded(true).Exec(f.ctx))
	return p
}

func (f *fixture) company(name, slug string, p *ent.SubscriptionPlan) (*ent.Tenant, *ent.TenantSubscription) {
	f.t.Helper()
	tn, err := f.orm.Tenant.Create().SetID(uuid.New()).SetName(name).SetSlug(slug).Save(f.ctx)
	f.must(err)
	sub, err := f.orm.TenantSubscription.Create().SetTenantID(tn.ID).SetPlanID(p.ID).SetStatus("ACTIVE").
		SetCurrentPeriodStart(f.now.AddDate(0, 0, -10)).SetCurrentPeriodEnd(f.now.AddDate(0, 0, 20)).Save(f.ctx)
	f.must(err)
	return tn, sub
}

func (f *fixture) state(tenant uuid.UUID) State {
	f.t.Helper()
	st, err := f.svc.State(f.ctx, tenant)
	f.must(err)
	return st
}

func (f *fixture) input(tenant uuid.UUID, c Checkout) AcceptInput {
	f.t.Helper()
	d, err := f.svc.Draft(f.ctx, tenant, c)
	f.must(err)
	return AcceptInput{Checkout: c, SHA256: d.SHA256, Name: "Amina Otieno", Title: "Director", Authorised: true,
		UserID: uuid.New(), Email: "amina@example.test", IP: "192.0.2.7", UserAgent: "Browser 1"}
}

// accept reads the agreement as it is now and accepts it a minute later than the one before.
func (f *fixture) accept(tenant uuid.UUID, c Checkout) *ent.PlanAgreement {
	f.t.Helper()
	f.now = f.now.Add(time.Minute)
	row, err := f.svc.Accept(f.ctx, tenant, f.input(tenant, c))
	f.must(err)
	return row
}

func TestAcceptKeepsWhatWasShown(t *testing.T) {
	f := newFixture(t)
	if st := f.state(f.tenant.ID); st.Status != StatusWaiting || st.Reason != ReasonFirst || st.Last != nil || st.Price != 2500 {
		t.Fatalf("before: %+v", st)
	}
	in := f.input(f.tenant.ID, Checkout{})
	first, err := f.svc.Accept(f.ctx, f.tenant.ID, in)
	f.must(err)
	again, err := f.svc.Accept(f.ctx, f.tenant.ID, in)
	f.must(err)
	if again.ID != first.ID || f.orm.PlanAgreement.Query().CountX(f.ctx) != 1 {
		t.Fatal("a second click must not make a second record")
	}
	if first.DocumentSha256 != in.SHA256 || fingerprint([]byte(first.Document)) != in.SHA256 || first.Source != planagreement.SourceDashboard ||
		first.PlanID != f.starter.ID || first.Price != 2500 || first.AcceptedBy != in.UserID || first.IPAddress != "192.0.2.7" || first.UserAgent != "Browser 1" {
		t.Fatalf("record %+v", first)
	}
	st := f.state(f.tenant.ID)
	if st.Status != StatusAccepted || st.Reason != "" || st.AcceptedID == nil || *st.AcceptedID != first.ID {
		t.Fatalf("after: %+v", st)
	}

	// The subscription moves on; the accepted agreement does not.
	f.must(f.orm.TenantSubscription.UpdateOne(f.sub).SetCurrentPeriodEnd(f.now.AddDate(0, 2, 0)).Exec(f.ctx))
	v, err := f.svc.View(f.ctx, f.tenant.ID, Checkout{})
	f.must(err)
	if v.Acceptance == nil || v.SHA256 != in.SHA256 || v.Document.Customer.Name != "Acme Duka" || v.Statement != first.Statement {
		t.Fatalf("view %+v", v)
	}
	pdf, name, err := f.svc.ViewPDF(f.ctx, f.tenant.ID, Checkout{})
	f.must(err)
	if !bytes.Equal(pdf, first.Pdf) || strings.HasPrefix(name, "draft-") {
		t.Fatalf("another PDF was given out: %s", name)
	}
	sub := f.orm.TenantSubscription.GetX(f.ctx, f.sub.ID)
	if sub.TermsVersion == nil || *sub.TermsVersion != subscriptions.DefaultTermsVersion || sub.TermsAcceptedBy == nil || *sub.TermsAcceptedBy != in.UserID {
		t.Fatalf("terms on the subscription: %v %v", sub.TermsVersion, sub.TermsAcceptedBy)
	}
	if n := f.orm.OutboxEvent.Query().Where(outboxevent.EventTypeEQ("agreement_accepted"), outboxevent.AggregateIDEQ(first.ID)).CountX(f.ctx); n != 1 {
		t.Fatalf("%d events", n)
	}
}

func TestAcceptedAgreementCannotBeChanged(t *testing.T) {
	f := newFixture(t)
	row := f.accept(f.tenant.ID, Checkout{})
	for _, stmt := range []string{
		`UPDATE plan_agreements SET signer_name = 'Someone Else' WHERE id = $1`,
		`UPDATE plan_agreements SET document = '{}', mail_attempts = 1 WHERE id = $1`,
		`UPDATE plan_agreements SET accepted_at = now() WHERE id = $1`,
		`DELETE FROM plan_agreements WHERE id = $1`,
	} {
		if _, err := f.db.ExecContext(f.ctx, stmt, row.ID); err == nil || !strings.Contains(err.Error(), "accepted plan agreement cannot be") {
			t.Errorf("%s: %v", stmt, err)
		}
	}
	if _, err := f.db.ExecContext(f.ctx, `UPDATE plan_agreements SET mail_attempts = 2, mail_error = 'x' WHERE id = $1`, row.ID); err != nil {
		t.Fatalf("the state of the email must stay writable: %v", err)
	}
}

func TestWhatAsksForANewAcceptance(t *testing.T) {
	f := newFixture(t)
	waits := func(reason string) {
		t.Helper()
		st := f.state(f.tenant.ID)
		if st.Status != StatusWaiting || st.Reason != reason || st.Last == nil {
			t.Fatalf("want waiting for %s: %+v", reason, st)
		}
		f.accept(f.tenant.ID, Checkout{})
		if st := f.state(f.tenant.ID); st.Status != StatusAccepted {
			t.Fatalf("after accepting the new %s: %+v", reason, st)
		}
	}
	f.accept(f.tenant.ID, Checkout{})

	stale := f.input(f.tenant.ID, Checkout{})
	f.must(f.orm.TenantSubscription.UpdateOne(f.sub).SetCustomBasePrice(2000).Exec(f.ctx))
	if _, err := f.svc.Accept(f.ctx, f.tenant.ID, stale); !errors.Is(err, ErrChanged) {
		t.Fatalf("an agreement that changed while it was read: %v", err)
	}
	waits(ReasonPrice)

	f.must(f.orm.TenantSubscription.UpdateOne(f.sub).SetPlanID(f.higher.ID).ClearCustomBasePrice().Exec(f.ctx))
	waits(ReasonPlan)

	_, err := f.subs.PublishTerms(f.ctx, subscriptions.DefaultTerms+"\n\n## 17. Extra\n\n17.1 One more clause.", f.now)
	f.must(err)
	waits(ReasonTerms)

	rows, total, err := f.svc.Accepted(f.ctx, f.tenant.ID, 2, 0)
	f.must(err)
	if total != 4 || len(rows) != 2 || rows[0].PlanCode != "ACME_HIGHER" || !rows[0].AcceptedAt.After(rows[1].AcceptedAt) {
		t.Fatalf("%d accepted agreements: %+v", total, rows)
	}
}

// An agreement accepted at the checkout counts once the company is on that plan, and an abandoned
// checkout changes nothing.
func TestCheckoutAcceptance(t *testing.T) {
	f := newFixture(t)
	mine := f.accept(f.tenant.ID, Checkout{})
	bought := f.accept(f.tenant.ID, Checkout{PlanCode: "ACME_HIGHER", BillingCycle: "ANNUAL"})
	if bought.Source != planagreement.SourceCheckout || bought.PlanCode != "ACME_HIGHER" || bought.BillingCycle != "ANNUAL" {
		t.Fatalf("checkout record %+v", bought)
	}
	if st := f.state(f.tenant.ID); st.Status != StatusAccepted || *st.AcceptedID != mine.ID {
		t.Fatalf("an unpaid checkout changed the state: %+v", st)
	}
	v, err := f.svc.View(f.ctx, f.tenant.ID, Checkout{PlanCode: "ACME_HIGHER", BillingCycle: "ANNUAL"})
	f.must(err)
	if v.Acceptance == nil || v.Acceptance.ID != bought.ID {
		t.Fatal("a checkout that was accepted before asks again")
	}
	f.must(f.orm.TenantSubscription.UpdateOne(f.sub).SetPlanID(f.higher.ID).Exec(f.ctx))
	if st := f.state(f.tenant.ID); st.Status != StatusAccepted || *st.AcceptedID != bought.ID {
		t.Fatalf("after the purchase: %+v", st)
	}

	// A company without a subscription accepts before it buys.
	fresh, err := f.orm.Tenant.Create().SetID(uuid.New()).SetName("New Shop").SetSlug("new-shop").Save(f.ctx)
	f.must(err)
	if _, err := f.svc.View(f.ctx, fresh.ID, Checkout{}); !errors.Is(err, ErrNoPlan) {
		t.Fatalf("no plan yet: %v", err)
	}
	if st := f.state(fresh.ID); st.Status != StatusNotNeeded {
		t.Fatalf("no plan yet: %+v", st)
	}
	if row := f.accept(fresh.ID, Checkout{PlanCode: "ACME_STARTER"}); row.TenantSubscriptionID != nil || row.BillingCycle != "MONTHLY" {
		t.Fatalf("first purchase %+v", row)
	}
	f.must(f.orm.SubscriptionPlan.UpdateOne(f.higher).SetIsPublic(false).Exec(f.ctx))
	if _, err := f.svc.Draft(f.ctx, fresh.ID, Checkout{PlanCode: "ACME_HIGHER"}); !errors.Is(err, subscriptions.ErrPlanNotFound) {
		t.Fatalf("a private plan was shown: %v", err)
	}
}

func TestCompaniesSeeOnlyTheirOwn(t *testing.T) {
	f := newFixture(t)
	other, _ := f.company("Beta 100% Shop", "beta", f.higher)
	exempt, _ := f.company("Free Shop", "free", f.starter)
	f.must(f.orm.Tenant.UpdateOne(exempt).SetSubscriptionExempt(true).Exec(f.ctx))
	row := f.accept(f.tenant.ID, Checkout{})

	if _, err := f.svc.AcceptedPDF(f.ctx, other.ID, row.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another company's agreement: %v", err)
	}
	if _, err := f.svc.AcceptedPDF(f.ctx, uuid.Nil, row.ID); err != nil {
		t.Fatalf("the platform owner: %v", err)
	}
	if _, total, err := f.svc.Accepted(f.ctx, other.ID, 10, 0); err != nil || total != 0 {
		t.Fatalf("another company's list: %d %v", total, err)
	}
	if _, err := f.svc.Draft(f.ctx, exempt.ID, Checkout{}); !errors.Is(err, ErrNotNeeded) {
		t.Fatalf("a company free of the rules: %v", err)
	}

	list := func(flt Filter) string {
		t.Helper()
		flt.Limit = 10
		rows, total, err := f.svc.Companies(f.ctx, flt)
		f.must(err)
		names := []string{}
		for _, c := range rows {
			names = append(names, c.TenantSlug+":"+c.Status)
		}
		if total != len(rows) {
			t.Fatalf("total %d of %d", total, len(rows))
		}
		return strings.Join(names, " ")
	}
	for want, flt := range map[string]Filter{
		"beta:waiting acme:accepted": {},
		"beta:waiting":               {Status: StatusWaiting},
		"acme:accepted":              {Status: StatusAccepted},
		"beta:waiting ":              {Search: "100%"},
		"":                           {Search: "1_0"},
	} {
		if got := list(flt); got != strings.TrimSpace(want) {
			t.Errorf("%+v: %q", flt, got)
		}
	}
	if _, _, err := f.svc.Companies(f.ctx, Filter{Status: "maybe", Limit: 10}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown status: %v", err)
	}
}

// Both sides get a copy. A failed send is tried again a few times and then stops.
func TestCopiesByEmail(t *testing.T) {
	f := newFixture(t)
	type message struct {
		To          []string       `json:"to"`
		Data        map[string]any `json:"data"`
		Attachments []struct {
			Filename, ContentType, Content string
		} `json:"attachments"`
	}
	var got []message
	status := http.StatusBadRequest // refused, which the client does not repeat by itself
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/platform-alert-settings") {
			_, _ = w.Write([]byte(`{"alert_email_to":"ops@example.test"}`))
			return
		}
		if status == http.StatusAccepted {
			var m message
			if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
				t.Error(err)
			}
			got = append(got, m)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	client := func() *serviceclient.Client {
		return serviceclient.New(serviceclient.DefaultConfig(srv.URL, "fake", zap.NewNop()))
	}
	f.must(f.orm.TenantSubscription.UpdateOne(f.sub).SetMetadata(map[string]any{"billing_email": "accounts@example.test"}).Exec(f.ctx))
	row := f.accept(f.tenant.ID, Checkout{}) // f.svc cannot send, so the row waits
	mailing := f.service(Options{Auth: client(), Notifications: client(), InternalKey: "k", UIBaseURL: "https://dash.example.test/"})

	for try := 1; try <= maxMailTries+2; try++ {
		if n, err := mailing.SendDue(f.ctx); n != 0 || (err == nil) != (try > maxMailTries) {
			t.Fatalf("try %d: sent %d, %v", try, n, err)
		}
		f.now = f.now.Add(24 * time.Hour)
	}
	a := f.orm.PlanAgreement.GetX(f.ctx, row.ID)
	if a.MailAttempts != maxMailTries || a.MailNextAt != nil || a.MailedAt != nil || a.MailError == "" {
		t.Fatalf("after giving up: %d %v %v %q", a.MailAttempts, a.MailNextAt, a.MailedAt, a.MailError)
	}

	status = http.StatusAccepted
	f.must(mailing.SendAgain(f.ctx, row.ID))
	if len(got) != 2 || strings.Join(got[0].To, " ") != "amina@example.test accounts@example.test" || strings.Join(got[1].To, " ") != "ops@example.test" {
		t.Fatalf("messages %+v", got)
	}
	if got[0].Data["action_link"] != "https://dash.example.test/agreement" || len(got[0].Attachments) != 1 {
		t.Fatalf("customer message %+v", got[0].Data)
	}
	if file, err := base64.StdEncoding.DecodeString(got[0].Attachments[0].Content); err != nil || !bytes.Equal(file, row.Pdf) {
		t.Fatal("the attached file is not the accepted PDF")
	}
	if a := f.orm.PlanAgreement.GetX(f.ctx, row.ID); a.MailedAt == nil || a.MailError != "" {
		t.Fatalf("after sending: %v %q", a.MailedAt, a.MailError)
	}
}

func TestProviderDetails(t *testing.T) {
	f := newFixture(t)
	p, err := f.svc.SetProvider(f.ctx, Provider{Phone: " +254 700 000 000 "})
	f.must(err)
	if p.Phone != "+254 700 000 000" || p.Name != "Provider Ltd" {
		t.Fatalf("an empty field must use the default: %+v", p)
	}
	for _, bad := range []Provider{{Email: "nobody"}, {Website: "http://x.test"}, {LogoURL: "file:///etc/x"}, {BrandColor: "red"}, {Name: strings.Repeat("x", 301)}} {
		if _, err := f.svc.SetProvider(f.ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	p, err = f.svc.SetProvider(f.ctx, Provider{})
	f.must(err)
	if p != f.svc.provider {
		t.Fatalf("all fields empty must go back to the default: %+v", p)
	}
}
