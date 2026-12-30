package agreements

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Bengo-Hub/reports"
	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/featuredefinition"
	"github.com/bengobox/subscription-service/internal/ent/planagreement"
	"github.com/bengobox/subscription-service/internal/ent/product"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
	"github.com/bengobox/subscription-service/internal/ent/supportagreement"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// documentFormat is the layout version of Document, so a stored one can still be read after the
// layout changes.
const documentFormat = 1

const cycleOneTime = "ONE_TIME"

// Document is the plan agreement as a company reads it: the schedule made from its own subscription
// and the general terms. The dashboard and the PDF print the same texts from it. Its JSON is what is
// fingerprinted and kept when the company accepts.
type Document struct {
	Format       int    `json:"format"`
	TermsVersion string `json:"terms_version"`
	Provider     Party  `json:"provider"`
	Customer     Party  `json:"customer"`

	PlanID       uuid.UUID `json:"plan_id"`
	PlanCode     string    `json:"plan_code"`
	PlanName     string    `json:"plan_name"`
	Price        float64   `json:"price"` // per month, or once for a licence
	Currency     string    `json:"currency"`
	BillingCycle string    `json:"billing_cycle"`

	Plan     []Row    `json:"plan"`
	Charges  []Charge `json:"charges"`
	Notes    []string `json:"notes"`
	Included []Group  `json:"included"`
	Limits   []Row    `json:"limits"`

	Terms string `json:"terms"`
}

// Party is one side of the agreement: its name and the lines under it.
type Party struct {
	Name  string   `json:"name"`
	Lines []string `json:"lines"`
}

// Row is a label and its value.
type Row struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// Charge is one thing the company pays, before VAT.
type Charge struct {
	Item   string `json:"item"`
	Amount string `json:"amount"`
	When   string `json:"when"`
}

// Group is the features of one app.
type Group struct {
	Name  string   `json:"name"`
	Items []string `json:"items"`
}

// Checkout names a plan the company is about to buy. The zero value means the plan it is on.
type Checkout struct {
	PlanCode     string
	BillingCycle string
}

// Draft is an agreement ready to read and accept.
type Draft struct {
	Document Document
	SHA256   string
	Source   planagreement.Source

	raw []byte
	sub *ent.TenantSubscription // nil before the first subscription
}

// Draft builds the agreement of a company from its subscription as it is now, or for the plan it is
// about to buy.
func (s *Service) Draft(ctx context.Context, tenantID uuid.UUID, c Checkout) (*Draft, error) {
	if s.subs.IsExemptTenant(ctx, tenantID) {
		return nil, ErrNotNeeded
	}
	tenant, err := s.orm.Tenant.Get(ctx, tenantID)
	if ent.IsNotFound(err) {
		return nil, ErrNoPlan
	}
	if err != nil {
		return nil, fmt.Errorf("load company: %w", err)
	}
	sub, err := s.orm.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(tenantID)).
		WithPlan().
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("load subscription: %w", err)
	}

	d := &Draft{Source: planagreement.SourceDashboard, sub: sub}
	b := builder{s: s, tenant: tenant, sub: sub}
	if c.PlanCode == "" {
		if sub == nil || sub.Status == tenantsubscription.StatusCANCELLED {
			return nil, ErrNoPlan
		}
		b.plan, b.view = sub.Edges.Plan, withoutScheduledChange(sub)
	} else {
		d.Source, b.checkout = planagreement.SourceCheckout, true
		if b.plan, b.view, err = s.checkoutView(ctx, tenantID, sub, c); err != nil {
			return nil, err
		}
	}
	doc, err := b.build(ctx)
	if err != nil {
		return nil, err
	}
	if d.raw, err = json.Marshal(doc); err != nil {
		return nil, fmt.Errorf("encode agreement: %w", err)
	}
	d.Document, d.SHA256 = doc, fingerprint(d.raw)
	return d, nil
}

func fingerprint(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// withoutScheduledChange is the subscription without a plan change that waits for the renewal: the
// agreement is about the plan in force, and the change is a note on it.
func withoutScheduledChange(sub *ent.TenantSubscription) *ent.TenantSubscription {
	view := *sub
	view.Metadata = maps.Clone(sub.Metadata)
	delete(view.Metadata, subscriptions.MetaScheduledPlanChange)
	return &view
}

// checkoutView is the subscription as it would be on the plan being bought, so the billing code
// prices it the way it will bill it. An agreed price belongs to the plan it was agreed for.
func (s *Service) checkoutView(ctx context.Context, tenantID uuid.UUID, sub *ent.TenantSubscription, c Checkout) (*ent.SubscriptionPlan, *ent.TenantSubscription, error) {
	plan, err := s.orm.SubscriptionPlan.Query().
		Where(subscriptionplan.PlanCodeEQ(c.PlanCode), subscriptionplan.IsActiveEQ(true)).
		Only(ctx)
	if ent.IsNotFound(err) || (err == nil && !plan.IsPublic && (sub == nil || sub.PlanID != plan.ID)) {
		return nil, nil, subscriptions.ErrPlanNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("load plan: %w", err)
	}
	view := &ent.TenantSubscription{TenantID: tenantID}
	if sub != nil {
		view = withoutScheduledChange(sub)
	}
	if view.PlanID != plan.ID {
		view.PlanID, view.CustomBasePrice = plan.ID, nil
	}
	for _, raw := range []string{c.BillingCycle, plan.BillingCycle} {
		cycle, err := subscriptions.NormalizeBillingCycle(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %s", ErrInvalid, err)
		}
		if cycle != "" {
			view.BillingCycle = cycle
			return plan, view, nil
		}
	}
	view.BillingCycle = tenantsubscription.BillingCycleMONTHLY
	return plan, view, nil
}

// builder collects one document. sub is the subscription as stored (nil before the first one) and
// view the same subscription as the agreement prices it.
type builder struct {
	s        *Service
	tenant   *ent.Tenant
	sub      *ent.TenantSubscription
	view     *ent.TenantSubscription
	plan     *ent.SubscriptionPlan
	checkout bool
}

func (b *builder) build(ctx context.Context) (Document, error) {
	terms, err := subscriptions.TermsInForce(ctx, b.s.orm)
	if err != nil {
		return Document{}, err
	}
	provider, err := b.s.Provider(ctx)
	if err != nil {
		return Document{}, err
	}
	doc := Document{
		Format: documentFormat, TermsVersion: terms.Version, Terms: terms.Content,
		Provider: provider.party(),
		Customer: Party{Name: b.tenant.Name, Lines: []string{"Account: " + b.tenant.Slug}},
		PlanID:   b.plan.ID, PlanCode: b.plan.PlanCode, PlanName: b.plan.Name,
		Price: subscriptions.EffectivePrice(b.view, b.plan), Currency: b.plan.Currency, BillingCycle: b.cycle(),
		Charges: []Charge{}, Notes: []string{},
	}
	if doc.Currency == "" {
		doc.Currency = "KES"
	}
	doc.Plan = b.planRows(doc)
	if err := b.charges(ctx, &doc); err != nil {
		return Document{}, err
	}
	b.notes(ctx, &doc)
	if err := b.included(ctx, &doc); err != nil {
		return Document{}, err
	}
	return doc, nil
}

// cycle is the billing cycle that counts. A one-time licence is one whatever the subscription row
// says (subscriptions.IsPerpetualLicense).
func (b *builder) cycle() string {
	if b.plan.BillingCycle == cycleOneTime {
		return cycleOneTime
	}
	return string(b.view.BillingCycle)
}

func (b *builder) planRows(doc Document) []Row {
	rows := []Row{{"Plan", b.plan.Name}}
	if b.plan.Description != "" {
		rows = append(rows, Row{"About the plan", b.plan.Description})
	}
	price := reports.Money(doc.Currency, doc.Price) + " a month"
	if doc.BillingCycle == cycleOneTime {
		price = reports.Money(doc.Currency, doc.Price) + ", paid once"
	}
	if b.view.CustomBasePrice != nil {
		price += " (price agreed for your business)"
	}
	rows = append(rows, Row{"Price", price}, Row{"Billing", cycleWords(doc.BillingCycle).billed})

	switch {
	case b.checkout && b.sub == nil:
		start := "The day your first payment reaches us"
		if b.plan.FreeTrialDays > 0 && doc.BillingCycle != cycleOneTime {
			start += fmt.Sprintf(", or the first day of your free trial of %d days when you start with a trial", b.plan.FreeTrialDays)
		}
		rows = append(rows, Row{"Start", start})
	case b.checkout:
		rows = append(rows, Row{"Start", "The day your payment reaches us. When your current period is already paid, a smaller plan starts at your next renewal on " + day(b.sub.CurrentPeriodEnd)})
	default:
		rows = append(rows, Row{"Subscription started", day(b.sub.CreatedAt)})
		if doc.BillingCycle == cycleOneTime {
			rows = append(rows, Row{"Runs until", "No end date (one-time licence)"})
			break
		}
		end, renews := day(b.sub.CurrentPeriodEnd), "Next renewal"
		switch b.sub.Status {
		case tenantsubscription.StatusTRIAL:
			rows, renews = append(rows, Row{"Free trial until", end}), "First paid period from"
		case tenantsubscription.StatusACTIVE:
			rows = append(rows, Row{"Current period", day(b.sub.CurrentPeriodStart) + " to " + end})
		default:
			rows = append(rows, Row{"Last period", day(b.sub.CurrentPeriodStart) + " to " + end})
			return append(rows, Row{"Next period", "From the day your payment reaches us"})
		}
		if off, _ := b.sub.Metadata["cancel_at_period_end"].(bool); off {
			rows = append(rows, Row{"Renewal", "Switched off. The plan ends on " + end})
		} else {
			rows = append(rows, Row{renews, end})
		}
	}
	return rows
}

// charges lists what the company pays, from the functions that make its invoices.
func (b *builder) charges(ctx context.Context, doc *Document) error {
	add := func(item, amount, when string) { doc.Charges = append(doc.Charges, Charge{item, amount, when}) }
	words := cycleWords(doc.BillingCycle)

	if doc.BillingCycle == cycleOneTime {
		add(b.plan.Name+", one-time licence", reports.Money(doc.Currency, doc.Price), words.when)
	} else {
		lines, err := billing.RecurringCharges(ctx, b.s.orm, b.view, b.plan)
		if err != nil {
			return fmt.Errorf("price the subscription: %w", err)
		}
		months, total := subscriptions.BillingCycleMonths(doc.BillingCycle), 0.0
		for i, l := range lines {
			item := l.Name
			switch {
			case i == 0 && l.Quantity < months:
				item = fmt.Sprintf("%s, %d months for the price of %d", l.Name, months, l.Quantity)
			case i > 0 && l.Plan != nil:
				item += " add-on"
				if l.Share != nil {
					item += " (reduced price, your plan already includes a part of it)"
				}
			case i > 0 && l.Quantity > 1:
				item = fmt.Sprintf("%s, %d x %s", l.Name, l.Quantity, reports.Money(l.Currency, l.UnitPrice))
			}
			add(item, reports.Money(l.Currency, l.Total), words.when)
			total += l.Total
		}
		if len(lines) > 1 {
			add("Total of each renewal invoice", reports.Money(doc.Currency, total), words.when)
		}
	}

	if fee, err := b.setupFee(ctx); err != nil {
		return err
	} else if fee > 0 {
		add("Set-up fee", reports.Money(doc.Currency, fee), "Once, on the first invoice")
	}
	if b.sub != nil {
		if ex := b.s.subs.OnboardingExtrasDue(ctx, b.sub); ex != nil {
			add("Onboarding: "+onboardingWords(ex.Profile), reports.Money(doc.Currency, ex.Total), "Once, on the next invoice")
		}
		seats, err := subscriptions.EmailSeatCharges(ctx, b.s.orm, b.sub.ID)
		if err != nil {
			return err
		}
		for _, g := range seats {
			when := "Every month"
			if g.Cycle == subscriptions.EmailBillingYearly {
				when = "Every year"
			}
			add(fmt.Sprintf("Email hosting, %s, %s", g.PlanName, count(g.Seats, "mailbox", "mailboxes")),
				reports.Money("KES", g.Price*float64(g.Seats)), when)
		}
		support, err := b.s.orm.SupportAgreement.Query().
			Where(supportagreement.TenantSubscriptionIDEQ(b.sub.ID), supportagreement.StatusNEQ(supportagreement.StatusENDED)).
			WithSupportPlan().
			Order(ent.Asc(supportagreement.FieldStartsAt), ent.Asc(supportagreement.FieldID)).
			All(ctx)
		if err != nil {
			return fmt.Errorf("load support agreements: %w", err)
		}
		for _, a := range support {
			when := intervalWords(subscriptions.AgreementInterval(a))
			if a.Status == supportagreement.StatusPAUSED {
				when += " (paused now)"
			} else if a.NextPeriodStart.After(b.s.now()) {
				when += ", next period from " + day(a.NextPeriodStart)
			}
			add(a.Name, reports.Money(a.Currency, subscriptions.AgreementPeriodAmount(a, a.Edges.SupportPlan)), when)
		}
	}
	return nil
}

func (b *builder) setupFee(ctx context.Context) (float64, error) {
	if !b.checkout {
		if b.s.subs.SetupFeeDue(ctx, b.sub) {
			return b.sub.SetupFeeAmount, nil
		}
		return 0, nil
	}
	if subscriptions.CycleWaivesSetupFee(b.cycle(), subscriptions.WaiverMonths(b.plan.Metadata)) {
		return 0, nil
	}
	q, err := b.s.subs.QuoteSetupFee(ctx, b.tenant.ID, b.plan.PlanCode)
	if err != nil {
		return 0, fmt.Errorf("set-up fee: %w", err)
	}
	return q.SetupFee, nil
}

func (b *builder) notes(ctx context.Context, doc *Document) {
	add := func(format string, a ...any) { doc.Notes = append(doc.Notes, fmt.Sprintf(format, a...)) }
	if !b.checkout {
		if inv, ok := billing.OpenRenewalInvoice(b.sub); ok {
			add("Your next bill is invoice %s for the period that starts on %s: %s in total.",
				inv.Number, day(b.sub.CurrentPeriodEnd), reports.Money(inv.Currency, inv.Total))
		}
		if c, ok := subscriptions.PendingPlanChange(b.sub); ok {
			if next, err := b.s.orm.SubscriptionPlan.Get(ctx, c.PlanID); err == nil {
				add("On %s the plan changes to %s at %s a month. You are then asked to accept an agreement for that plan.",
					day(c.EffectiveAt), next.Name, reports.Money(doc.Currency, subscriptions.EffectivePrice(b.sub, next)))
			}
		}
	}
	if billing.IsISPBillingPlan(b.plan) {
		add("This plan is billed by use: the limits below name the fee for each subscriber and the service charge.")
	}
	add("Prices do not include VAT. VAT is added where the law requires it, and the invoice shows it.")
}

// included lists the features by app and the limits, in the words of the feature catalogue.
func (b *builder) included(ctx context.Context, doc *Document) error {
	subID := uuid.Nil
	if b.sub != nil {
		subID = b.sub.ID
	}
	features, limits, err := b.s.subs.PlanEntitlements(ctx, b.tenant.ID, subID, b.plan.ID)
	if err != nil {
		return err
	}
	codes := append([]string{}, features...)
	for k := range limits {
		codes = append(codes, k)
	}
	defs, err := b.s.orm.FeatureDefinition.Query().
		Where(featuredefinition.FeatureCodeIn(codes...)).
		Order(ent.Asc(featuredefinition.FieldServiceTag), ent.Asc(featuredefinition.FieldSortOrder), ent.Asc(featuredefinition.FieldLabel)).
		All(ctx)
	if err != nil {
		return fmt.Errorf("load feature names: %w", err)
	}
	products, err := b.s.orm.Product.Query().Select(product.FieldCode, product.FieldName).All(ctx)
	if err != nil {
		return fmt.Errorf("load app names: %w", err)
	}
	names := make(map[string]string, len(products))
	for _, p := range products {
		names[p.Code] = p.Name
	}
	doc.Included, doc.Limits = describe(defs, features, limits, names)
	return nil
}

// serviceNames are the catalogue tags that are not a product.
var serviceNames = map[string]string{
	"platform": "In every app", "projects": "Projects", "isp_billing": "ISP Billing",
	"etims_api": "eTIMS API Access", "transporter_portal": "Transporter Portal", "hospital": "Hospital Management",
}

// describe words the features and limits. defs are in catalogue order; a code without a definition
// is worded from its own name, so nothing the company has is left out.
func describe(defs []*ent.FeatureDefinition, features []string, limits map[string]int, products map[string]string) ([]Group, []Row) {
	has := make(map[string]bool, len(features))
	for _, f := range features {
		has[f] = true
	}
	known := make(map[string]bool, len(defs))
	groups := []Group{}
	at := map[string]int{}
	put := func(tag, label string) {
		i, ok := at[tag]
		if !ok {
			name := products[tag]
			if name == "" {
				name = serviceNames[tag]
			}
			if name == "" {
				name = readable(tag)
			}
			i = len(groups)
			at[tag] = i
			groups = append(groups, Group{Name: name, Items: []string{}})
		}
		for _, item := range groups[i].Items {
			if item == label {
				return
			}
		}
		groups[i].Items = append(groups[i].Items, label)
	}

	rows, extra := []Row{}, []Row{}
	var unlimited []string
	limit := func(code, label, unit string, v int) {
		if strings.HasPrefix(code, "overage_") || strings.HasPrefix(unit, "KES") {
			if v > 0 {
				extra = append(extra, Row{"Extra use: " + strings.TrimSpace(strings.Replace(label, " Overage", "", 1)), priceWords(v, unit)})
			}
			return
		}
		if v < 0 {
			unlimited = append(unlimited, label)
			return
		}
		rows = append(rows, Row{label, limitWords(v, unit)})
	}
	for _, d := range defs {
		known[d.FeatureCode] = true
		if v, ok := limits[d.FeatureCode]; ok {
			limit(d.FeatureCode, d.Label, d.Unit, v)
		} else if has[d.FeatureCode] {
			put(d.ServiceTag, d.Label)
		}
	}
	missing := []string{}
	for f := range has {
		if _, isLimit := limits[f]; !known[f] && !isLimit {
			missing = append(missing, f)
		}
	}
	sort.Strings(missing)
	for _, f := range missing {
		put("other", readable(f))
	}
	missing = missing[:0]
	for k := range limits {
		if !known[k] {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	for _, k := range missing {
		limit(k, readable(k), "", limits[k])
	}

	if len(unlimited) > 0 {
		rows = append(rows, Row{"No limit", strings.Join(unlimited, ", ")})
	}
	return groups, append(rows, extra...)
}

// limitWords words a limit: 300 "/ day" is "300 per day", 51200 "MB" is "50 GB".
func limitWords(v int, unit string) string {
	if unit == "MB" && v >= 1024 && v%1024 == 0 {
		return thousands(v/1024) + " GB"
	}
	return strings.TrimSpace(thousands(v) + " " + perWords(unit))
}

// priceWords words an extra-use price: 250 "KES / rider / month" is "KES 250 per rider per month".
func priceWords(v int, unit string) string {
	cur, rest, _ := strings.Cut(unit, " ")
	if cur == "" {
		cur = "KES"
	}
	return strings.TrimSpace(cur + " " + thousands(v) + " " + perWords(rest))
}

func perWords(unit string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(unit, "/", " per ")), " ")
}

func thousands(v int) string { return strings.TrimSuffix(reports.Amount(float64(v)), ".00") }

// readable turns a code into words: max_kitchen_screens is "Max kitchen screens".
func readable(code string) string {
	s := strings.TrimSpace(strings.NewReplacer("_", " ", "-", " ").Replace(code))
	if s == "" {
		return code
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

type cycleText struct{ billed, when string }

func cycleWords(cycle string) cycleText {
	if cycle == cycleOneTime {
		return cycleText{"Paid once", "Once"}
	}
	switch m := subscriptions.BillingCycleMonths(cycle); {
	case m <= 1:
		return cycleText{"Every month, in advance", "Every month"}
	case m == 12:
		return cycleText{"Every year, in advance", "Every year"}
	default:
		return cycleText{fmt.Sprintf("Every %d months, in advance", m), fmt.Sprintf("Every %d months", m)}
	}
}

func intervalWords(iv subscriptions.SupportInterval) string {
	unit := strings.ToLower(string(iv.Unit))
	switch {
	case unit == "month" && iv.Count == 12:
		return "Every year"
	case iv.Count == 1:
		return "Every " + unit
	default:
		return fmt.Sprintf("Every %d %ss", iv.Count, unit)
	}
}

func onboardingWords(p subscriptions.OnboardingProfile) string {
	parts := []string{}
	if p.Sites > 1 {
		parts = append(parts, count(p.Sites, "site", "sites"))
	}
	switch p.Training {
	case subscriptions.TrainingOnSite:
		parts = append(parts, "training at your place")
	case subscriptions.TrainingOnline:
		parts = append(parts, "online training")
	}
	if len(parts) == 0 {
		return "set-up"
	}
	return strings.Join(parts, " and ")
}

// nairobi is East Africa Time; Kenya has no summer time.
var nairobi = time.FixedZone("EAT", 3*60*60)

func day(t time.Time) string { return t.In(nairobi).Format("2 January 2006") }
