package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/money"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	authclient "github.com/Bengo-Hub/shared-auth-client"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/predicate"
	"github.com/bengobox/subscription-service/internal/ent/serviceconfig"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
	"github.com/bengobox/subscription-service/internal/ent/supportagreement"
	"github.com/bengobox/subscription-service/internal/ent/supportfeecycle"
	enttenant "github.com/bengobox/subscription-service/internal/ent/tenant"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
	"github.com/bengobox/subscription-service/internal/modules/tenant"
)

// PlatformHandler handles platform admin endpoints.
type PlatformHandler struct {
	log            *zap.Logger
	client         *ent.Client
	featureHandler *FeatureHandler
	invoiceSvc     *billing.InvoiceService
	subSvc         *subscriptions.Service
	tenantSyncer   *tenant.Syncer
}

// NewPlatformHandler creates a new platform handler.
func NewPlatformHandler(log *zap.Logger, client *ent.Client, featureHandler *FeatureHandler) *PlatformHandler {
	return &PlatformHandler{
		log:            log.Named("platform.handler"),
		client:         client,
		featureHandler: featureHandler,
	}
}

// WithInvoiceService wires the subscription invoice service for manual generation/resend.
func (h *PlatformHandler) WithInvoiceService(svc *billing.InvoiceService) {
	h.invoiceSvc = svc
}

// WithSubscriptionService wires the subscription service so admin assignment can honor
// the demo/platform tenant exemption (those tenants must never own a subscription).
func (h *PlatformHandler) WithSubscriptionService(svc *subscriptions.Service) {
	h.subSvc = svc
}

// WithTenantSyncer wires the auth-api tenant sync so a plan can be assigned to a tenant that
// has never used this service.
func (h *PlatformHandler) WithTenantSyncer(s *tenant.Syncer) {
	h.tenantSyncer = s
}

// GetPlatformStats godoc
// @Summary Get platform statistics (admin)
// @Description Subscription counts by status, recurring MRR (one-time licenses excluded, custom
// @Description prices honoured), one-time license count, support-agreement MRR and the
// @Description outstanding / overdue / blocking support receivables. Computed with SQL aggregates
// @Description so the cost does not grow with the number of tenants. Requires platform owner.
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Success 200 {object} map[string]interface{}
// @Failure 403 {object} map[string]string
// @Router /platform/stats [get]
func (h *PlatformHandler) GetPlatformStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	fail := func(op string, err error) {
		h.log.Error("platform stats: "+op, zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}

	var planCounts []struct {
		Active bool `json:"is_active"`
		N      int  `json:"n"`
	}
	if err := h.client.SubscriptionPlan.Query().
		GroupBy(subscriptionplan.FieldIsActive).
		Aggregate(countAs("n")).
		Scan(ctx, &planCounts); err != nil {
		fail("plan counts", err)
		return
	}
	totalPlans, activePlans := 0, 0
	for _, c := range planCounts {
		totalPlans += c.N
		if c.Active {
			activePlans = c.N
		}
	}

	var statusCounts []struct {
		Status string `json:"status"`
		N      int    `json:"n"`
	}
	if err := h.client.TenantSubscription.Query().
		GroupBy(tenantsubscription.FieldStatus).
		Aggregate(countAs("n")).
		Scan(ctx, &statusCounts); err != nil {
		fail("subscription counts", err)
		return
	}
	byStatus := map[string]int{}
	total := 0
	for _, c := range statusCounts {
		byStatus[c.Status] = c.N
		total += c.N
	}

	// Recurring MRR. Plans are priced per month, so MRR is the per-month effective price of every
	// ACTIVE recurring subscription. Custom-priced rows are summed directly; the rest are counted
	// per plan and multiplied by that plan's price, so only the distinct plans are loaded.
	active := []predicate.TenantSubscription{
		tenantsubscription.StatusEQ(tenantsubscription.StatusACTIVE),
		tenantsubscription.HasPlanWith(subscriptionplan.BillingCycleNEQ("ONE_TIME")),
	}
	var custom []struct {
		Sum float64 `json:"custom_sum"`
	}
	if err := h.client.TenantSubscription.Query().
		Where(append(active, tenantsubscription.CustomBasePriceNotNil())...).
		Aggregate(sumAs(tenantsubscription.FieldCustomBasePrice, "custom_sum")).
		Scan(ctx, &custom); err != nil {
		fail("custom mrr", err)
		return
	}
	var perPlan []struct {
		PlanID uuid.UUID `json:"plan_id"`
		N      int       `json:"n"`
	}
	if err := h.client.TenantSubscription.Query().
		Where(append(active, tenantsubscription.CustomBasePriceIsNil())...).
		GroupBy(tenantsubscription.FieldPlanID).
		Aggregate(countAs("n")).
		Scan(ctx, &perPlan); err != nil {
		fail("plan mrr", err)
		return
	}
	mrr := 0.0
	if len(custom) > 0 {
		mrr = custom[0].Sum
	}
	if len(perPlan) > 0 {
		ids := make([]uuid.UUID, 0, len(perPlan))
		for _, p := range perPlan {
			ids = append(ids, p.PlanID)
		}
		plans, err := h.client.SubscriptionPlan.Query().
			Where(subscriptionplan.IDIn(ids...)).
			Select(subscriptionplan.FieldID, subscriptionplan.FieldBasePrice).
			All(ctx)
		if err != nil {
			fail("plan prices", err)
			return
		}
		price := make(map[uuid.UUID]float64, len(plans))
		for _, p := range plans {
			price[p.ID] = p.BasePrice
		}
		for _, p := range perPlan {
			mrr += price[p.PlanID] * float64(p.N)
		}
	}

	oneTime, err := h.client.TenantSubscription.Query().
		Where(
			tenantsubscription.StatusEQ(tenantsubscription.StatusACTIVE),
			tenantsubscription.HasPlanWith(subscriptionplan.BillingCycleEQ("ONE_TIME")),
		).Count(ctx)
	if err != nil {
		fail("one-time count", err)
		return
	}

	// Support MRR: active agreements normalized to a monthly figure. One row per agreement (a
	// handful per one-time tenant) plus the plan price used to prorate standard agreements.
	agreements, err := h.client.SupportAgreement.Query().
		Where(supportagreement.StatusEQ(supportagreement.StatusACTIVE)).
		WithSupportPlan(func(q *ent.SubscriptionPlanQuery) {
			q.Select(subscriptionplan.FieldID, subscriptionplan.FieldBasePrice)
		}).
		All(ctx)
	if err != nil {
		fail("support agreements", err)
		return
	}
	// Personal agreements (the owner's own engagements, off the company's books) never count in
	// the company's MRR, ARR or receivables; they are reported apart.
	supportMRR, specialMRR, specialCount, personalMRR := 0.0, 0.0, 0, 0.0
	for _, a := range agreements {
		m := subscriptions.MonthlyEquivalent(subscriptions.AgreementPeriodAmount(a, a.Edges.SupportPlan), subscriptions.AgreementInterval(a))
		if subscriptions.IsPersonalAgreement(a.Metadata) {
			personalMRR += m
			continue
		}
		supportMRR += m
		if a.Kind == supportagreement.KindSPECIAL {
			specialMRR += m
			specialCount++
		}
	}
	personalIDs, err := h.personalAgreementIDs(ctx)
	if err != nil {
		fail("personal agreements", err)
		return
	}
	receivables, err := h.supportOutstanding(r, notPersonalCycle(personalIDs))
	if err != nil {
		fail("support receivables", err)
		return
	}
	personalReceivables := supportTotals{}
	if len(personalIDs) > 0 {
		if personalReceivables, err = h.supportOutstanding(r, supportfeecycle.AgreementIDIn(personalIDs...)); err != nil {
			fail("personal support receivables", err)
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"totalPlans":          totalPlans,
		"activePlans":         activePlans,
		"totalSubscriptions":  total,
		"activeSubscriptions": byStatus[string(tenantsubscription.StatusACTIVE)],
		"trialingCount":       byStatus[string(tenantsubscription.StatusTRIAL)],
		"churnedCount":        byStatus[string(tenantsubscription.StatusCANCELLED)] + byStatus[string(tenantsubscription.StatusEXPIRED)],
		"statusCounts":        byStatus,
		"mrr":                 money.Round2(mrr),
		"oneTimeLicenses":     oneTime,
		"supportMrr":          money.Round2(supportMRR),
		"specialSupportMrr":   money.Round2(specialMRR),
		"specialAgreements":   specialCount,
		"totalMrr":            money.Round2(mrr + supportMRR),
		"arr":                 money.Round2((mrr + supportMRR) * 12),
		"supportReceivables":  receivables,
		// The owner's personal engagements, outside every company figure above.
		"personalSupportMrr":         money.Round2(personalMRR),
		"personalSupportReceivables": personalReceivables,
		"currency":                   "KES",
	})
}

func sumAs(field, alias string) ent.AggregateFunc {
	return func(s *entsql.Selector) string {
		return entsql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(field)), alias)
	}
}

// ListAllSubscriptions godoc
// @Summary List all subscriptions (admin)
// @Description Returns paginated list of all tenant subscriptions. Requires platform owner.
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Param page query int false "Page number (default 1)"
// @Param pageSize query int false "Page size (default 20)"
// @Param status query string false "Filter by status (ACTIVE, TRIAL, EXPIRED, etc.)"
// @Success 200 {object} map[string]interface{}
// @Failure 403 {object} map[string]string
// @Router /admin/subscriptions [get]
func (h *PlatformHandler) ListAllSubscriptions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	query := h.client.TenantSubscription.Query().
		WithPlan().
		WithTenant()

	if status := r.URL.Query().Get("status"); status != "" {
		// Accept both uppercase (ACTIVE) and lowercase (active) from the frontend
		query = query.Where(tenantsubscription.StatusEQ(tenantsubscription.Status(strings.ToUpper(status))))
	}
	// Search runs in SQL so pagination and totals reflect the filtered set.
	if term := strings.TrimSpace(r.URL.Query().Get("search")); term != "" {
		query = query.Where(tenantsubscription.HasTenantWith(tenantSearch(term)))
	}
	if r.URL.Query().Get("billing") == "one_time" {
		query = query.Where(tenantsubscription.HasPlanWith(subscriptionplan.BillingCycleEQ("ONE_TIME")))
	}

	total, err := query.Clone().Count(ctx)
	if err != nil {
		h.log.Error("failed to count subscriptions", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	subs, err := query.
		Offset(offset).
		Limit(pageSize).
		Order(ent.Desc(tenantsubscription.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		h.log.Error("failed to list subscriptions", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	type subRow struct {
		ID               string  `json:"id"`
		TenantID         string  `json:"tenantId"`
		TenantName       string  `json:"tenantName"`
		TenantSlug       string  `json:"tenantSlug"`
		PlanCode         string  `json:"planCode"`
		PlanName         string  `json:"planName"`
		PlanTier         string  `json:"planTier"`
		Status           string  `json:"status"`
		StartDate        string  `json:"startDate"`
		CurrentPeriodEnd string  `json:"currentPeriodEnd"`
		MonthlyRevenue   float64 `json:"monthlyRevenue"`
		Currency         string  `json:"currency"`
		HasCustomPrice   bool    `json:"hasCustomPrice"`
		BillingCycle     string  `json:"billingCycle"`
		IsPerpetual      bool    `json:"isPerpetual"`
	}

	data := make([]subRow, 0, len(subs))
	for _, s := range subs {
		tenantName := ""
		tenantSlug := ""
		if s.Edges.Tenant != nil {
			tenantName = s.Edges.Tenant.Name
			tenantSlug = s.Edges.Tenant.Slug
		}

		planCode := ""
		planName := ""
		planTier := ""
		monthlyRevenue := 0.0
		currency := "KES"
		isPerpetual := false
		if s.Edges.Plan != nil {
			planCode = s.Edges.Plan.PlanCode
			planName = s.Edges.Plan.Name
			currency = s.Edges.Plan.Currency
			isPerpetual = s.Edges.Plan.BillingCycle == "ONE_TIME"
			if !isPerpetual {
				// A one-time license price is not monthly revenue; its recurring income is
				// the support agreements, reported by /platform/stats.
				monthlyRevenue = subscriptions.EffectivePrice(s, s.Edges.Plan)
			}
			planTier = derivePlanTier(s.Edges.Plan.PlanCode, s.Edges.Plan.TierOrder)
		}

		data = append(data, subRow{
			ID:               s.ID.String(),
			TenantID:         s.TenantID.String(),
			TenantName:       tenantName,
			TenantSlug:       tenantSlug,
			PlanCode:         planCode,
			PlanName:         planName,
			PlanTier:         planTier,
			Status:           strings.ToUpper(string(s.Status)),
			StartDate:        s.CurrentPeriodStart.Format("2006-01-02T15:04:05Z"),
			CurrentPeriodEnd: s.CurrentPeriodEnd.Format("2006-01-02T15:04:05Z"),
			MonthlyRevenue:   monthlyRevenue,
			Currency:         currency,
			HasCustomPrice:   s.CustomBasePrice != nil,
			BillingCycle:     string(s.BillingCycle),
			IsPerpetual:      isPerpetual,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"data":     data,
		"total":    total,
		"page":     page,
		"pageSize": pageSize,
	})
}

// AssignPlanToTenant godoc
// @Summary Assign subscription plan to a tenant (admin)
// @Description Creates or updates a tenant's subscription to the given plan. Requires platform owner.
// @Tags Platform
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /admin/tenants/{tenant_id}/subscription [post]
func (h *PlatformHandler) AssignPlanToTenant(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	tenantIDStr := chi.URLParam(r, "tenant_id")
	tenantID, err := uuid.Parse(tenantIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}

	var body struct {
		PlanCode     string `json:"planCode"`
		StartTrial   bool   `json:"startTrial"`
		BillingCycle string `json:"billingCycle"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if body.PlanCode == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "planCode is required"})
		return
	}
	// Validate an explicitly-supplied cycle up front (ResolveAssignedCycle re-normalizes below).
	if _, err := subscriptions.NormalizeBillingCycle(body.BillingCycle); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// Demo + platform-owner tenants stay exempt from billing/feature-gating no matter what
	// happens below (GetSubscriptionResult/exemptResult always return the full-access exempt
	// values for them, unconditionally). 2026-09-02: this endpoint no longer no-ops for an
	// exempt tenant — a platform admin can now deliberately assign a plan to one purely for
	// CLASSIFICATION (facility_type -> hospital-ui's adaptive nav, plan name for display; see
	// exemptResult's own doc comment). This is safe specifically because this handler is the
	// admin-direct data-assignment path (a plain TenantSubscription row write below, no payment/
	// billing call anywhere in this function) — the self-serve CreateSubscription/
	// InitiateSubscription paths (which DO touch real payment flows) remain fully blocked by
	// guardExempt for exempt tenants, untouched by this change.
	isExempt := h.subSvc != nil && h.subSvc.IsExemptTenant(ctx, tenantID)

	plan, err := h.client.SubscriptionPlan.Query().
		Where(subscriptionplan.PlanCode(body.PlanCode)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "plan not found"})
			return
		}
		h.log.Error("failed to find plan", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	status := tenantsubscription.StatusACTIVE
	if body.StartTrial {
		status = tenantsubscription.StatusTRIAL
	}

	now := time.Now()

	// When starting a trial, set trial_ends_at from the plan's free_trial_days so
	// the trial actually expires (otherwise it never ends — a free-forever leak).
	var trialEndsPtr *time.Time
	if body.StartTrial && plan.FreeTrialDays > 0 {
		te := now.AddDate(0, 0, plan.FreeTrialDays)
		trialEndsPtr = &te
	}

	// Check if subscription already exists for tenant
	existing, err := h.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantID(tenantID)).
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		h.log.Error("failed to query existing subscription", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	// Resolve the cycle to STORE: admin's explicit request wins, else inherit the plan's own
	// cycle. This is the fix for a ONE_TIME (perpetual) plan being silently stored as MONTHLY
	// with a finite ~1-month current_period_end — it must inherit ONE_TIME and be perpetual.
	cycle := subscriptions.ResolveAssignedCycle(body.BillingCycle, plan.BillingCycle)
	periodEnd := subscriptions.ResolvePeriodEnd(now, string(cycle))
	// A trial's period ends with the trial, like every other trial path (CreateSubscription,
	// ExtendTrial): the trial invoice falls due and the expiry job lapses it on that date.
	if trialEndsPtr != nil {
		periodEnd = *trialEndsPtr
	}

	var sub interface{}
	if existing != nil {
		// Update existing subscription. Always (re)set billing_cycle to the resolved cycle so
		// switching a tenant onto a ONE_TIME plan corrects a previously-stored recurring cycle.
		upd := h.client.TenantSubscription.UpdateOneID(existing.ID).
			SetPlanID(plan.ID).
			SetStatus(status).
			SetBillingCycle(cycle).
			SetCurrentPeriodStart(now).
			SetCurrentPeriodEnd(periodEnd).
			SetNillableTrialEndsAt(trialEndsPtr)
		if existing.PlanID != plan.ID {
			upd.ClearCustomBasePrice().ClearCustomPriceReason()
		}
		// The assigned plan's setup-fee waiver threshold travels with the subscription.
		meta := make(map[string]any, len(existing.Metadata)+1)
		for k, v := range existing.Metadata {
			meta[k] = v
		}
		meta[subscriptions.MetaSetupFeeWaiverMinMonths] = subscriptions.WaiverMonths(plan.Metadata)
		upd.SetMetadata(meta)
		updated, err := upd.Save(ctx)
		if err != nil {
			h.log.Error("failed to update tenant subscription", zap.Error(err))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update subscription"})
			return
		}
		sub = updated
	} else {
		// The subscription needs the tenant's local row, which a tenant that has never used this
		// service does not have yet.
		if h.tenantSyncer != nil {
			if err := h.tenantSyncer.EnsureTenantByID(ctx, tenantID); err != nil {
				if errors.Is(err, tenant.ErrTenantUnknown) {
					writeJSON(w, http.StatusNotFound, map[string]string{"error": "tenant not found"})
					return
				}
				h.log.Error("assign plan: tenant not synced from auth", zap.String("tenant_id", tenantID.String()), zap.Error(err))
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "could not load the tenant from auth, try again"})
				return
			}
		}
		// Create new subscription
		created, err := h.client.TenantSubscription.Create().
			SetTenantID(tenantID).
			SetPlanID(plan.ID).
			SetStatus(status).
			SetBillingCycle(cycle).
			SetCurrentPeriodStart(now).
			SetCurrentPeriodEnd(periodEnd).
			SetNillableTrialEndsAt(trialEndsPtr).
			SetMetadata(map[string]any{subscriptions.MetaSetupFeeWaiverMinMonths: subscriptions.WaiverMonths(plan.Metadata)}).
			Save(ctx)
		if err != nil {
			h.log.Error("failed to create tenant subscription", zap.Error(err))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create subscription"})
			return
		}
		sub = created
	}

	// A subscription with no product rows (new here, or a pre-migration one) gets its plan
	// defaults. Exempt tenants are left alone: their plan only classifies them.
	if ts, ok := sub.(*ent.TenantSubscription); ok && !isExempt {
		if _, err := subscriptions.EnsurePlanDefaultProducts(ctx, h.client, ts.ID); err != nil {
			h.log.Warn("assign plan: failed to activate plan default products",
				zap.String("tenant_id", tenantID.String()), zap.Error(err))
		}
		// A move onto another plan syncs the product rows: the new plan's products are added and
		// the old plan's products it does not include are switched off (overlays and add-ons kept).
		if existing != nil && existing.PlanID != plan.ID {
			if _, _, err := subscriptions.SyncPlanProducts(ctx, h.client, ts.ID, existing.PlanID); err != nil {
				h.log.Warn("assign plan: plan products not synced",
					zap.String("tenant_id", tenantID.String()), zap.Error(err))
			}
			if h.subSvc != nil {
				h.subSvc.NotifyPlanApplied(ctx, ts, existing.PlanID)
			}
		}
	}

	if h.featureHandler != nil {
		h.featureHandler.InvalidateCache(ctx, tenantID)
	}

	if isExempt {
		h.log.Info("assigned plan to an exempt tenant for classification only — billing/feature-gating unaffected",
			zap.String("tenant_id", tenantID.String()), zap.String("plan_code", body.PlanCode))
		writeJSON(w, http.StatusOK, map[string]any{
			"subscription":        sub,
			"exempt":              true,
			"classification_only": true,
			"message":             "tenant remains exempt from billing/feature-gating; this plan only classifies its facility_type/presentation",
		})
		return
	}

	writeJSON(w, http.StatusOK, sub)
}

// ConfirmDormancyPurge godoc
// @Summary Confirm deletion of a dormant tenant's data (platform owner)
// @Description Platform-owner-confirmed, irreversible purge of a suspended/dormant tenant. Emits
// @Description tenant.purge for every service to delete that tenant's data. Guarded by the
// @Description /admin platform-owner middleware; only acts on accounts already queued (pending_purge).
// @Tags Platform
// @Produce json
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/purge-confirm [post]
func (h *PlatformHandler) ConfirmDormancyPurge(w http.ResponseWriter, r *http.Request) {
	if h.subSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "subscription service unavailable"})
		return
	}
	ctx := r.Context()
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}

	sub, err := h.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no subscription for tenant"})
			return
		}
		h.log.Error("purge-confirm: query subscription", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	// Safety: only purge accounts the dormancy job actually suspended + queued. Prevents an
	// accidental purge of a live tenant.
	if !sub.PendingPurge {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "not_pending_purge",
			"message": "tenant is not suspended/queued for purge; only dormancy-suspended accounts can be purged",
		})
		return
	}

	tx, err := h.client.Tx(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	now := time.Now().UTC()
	if _, err := tx.TenantSubscription.UpdateOneID(sub.ID).
		SetStatus(tenantsubscription.StatusCANCELLED).
		SetPendingPurge(false).
		SetCancelledAt(now).
		SetCancelReason("dormancy_purge_confirmed").
		Save(ctx); err != nil {
		_ = tx.Rollback()
		h.log.Error("purge-confirm: update subscription", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	// Emit tenant.purge on the "tenant" aggregate. Every service runs a consumer that deletes
	// that tenant's rows on receipt. Irreversible — gated by the platform-owner /admin middleware
	// and the pending_purge precondition above.
	h.subSvc.WriteOutboxEventPublic(ctx, tx, tenantID, "tenant", tenantID, "purge", map[string]any{
		"tenant_id":    tenantID.String(),
		"reason":       "dormancy",
		"confirmed":    true,
		"confirmed_at": now.Format(time.RFC3339),
		"scope":        "all_services",
	})

	if err := tx.Commit(); err != nil {
		h.log.Error("purge-confirm: commit", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	if h.featureHandler != nil {
		h.featureHandler.InvalidateCache(ctx, tenantID)
	}
	h.log.Warn("dormancy purge confirmed — tenant.purge emitted", zap.String("tenant_id", tenantID.String()))
	writeJSON(w, http.StatusOK, map[string]any{
		"tenant_id": tenantID.String(),
		"status":    "purge_initiated",
		"message":   "tenant.purge emitted to all services; tenant data deletion is in progress",
	})
}

// ListTenantProducts godoc
// @Summary List a tenant's per-product subscription lines (admin)
// @Description Returns the product subscriptions attached to the tenant's main subscription.
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/products [get]
func (h *PlatformHandler) ListTenantProducts(w http.ResponseWriter, r *http.Request) {
	if h.subSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "subscription service unavailable"})
		return
	}
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}
	prods, err := h.subSvc.ListProducts(r.Context(), tenantID)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"products": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"products": prods})
}

// AssignProductToTenant godoc
// @Summary Assign a per-product subscription line to a tenant (admin)
// @Description Adds/activates a product line for a multi-use-case tenant. When planCode is
// supplied the line's features/limits are merged into the tenant's composite entitlements.
// @Tags Platform
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/products [post]
func (h *PlatformHandler) AssignProductToTenant(w http.ResponseWriter, r *http.Request) {
	if h.subSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "subscription service unavailable"})
		return
	}
	ctx := r.Context()
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}
	var body struct {
		ProductCode string `json:"productCode"`
		PlanCode    string `json:"planCode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ProductCode == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "productCode is required"})
		return
	}
	if err := h.subSvc.AssignProductPlan(ctx, tenantID, body.ProductCode, body.PlanCode); err != nil {
		if subscriptions.IsExemptErr(err) {
			writeJSON(w, http.StatusOK, map[string]any{"is_bypass": true, "message": "tenant is exempt from subscriptions"})
			return
		}
		h.log.Error("failed to assign product plan", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if h.featureHandler != nil {
		h.featureHandler.InvalidateCache(ctx, tenantID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// RemoveProductFromTenant godoc
// @Summary Remove a per-product subscription line from a tenant (admin)
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Param product_code path string true "Product code"
// @Success 200 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/products/{product_code} [delete]
func (h *PlatformHandler) RemoveProductFromTenant(w http.ResponseWriter, r *http.Request) {
	if h.subSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "subscription service unavailable"})
		return
	}
	ctx := r.Context()
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}
	productCode := chi.URLParam(r, "product_code")
	if productCode == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "product_code is required"})
		return
	}
	if err := h.subSvc.DeactivateProduct(ctx, tenantID, productCode); err != nil {
		h.log.Error("failed to remove product", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if h.featureHandler != nil {
		h.featureHandler.InvalidateCache(ctx, tenantID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// ListTenantFeatureGrants godoc
// @Summary List a tenant's platform-admin add-on feature grants
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/feature-grants [get]
func (h *PlatformHandler) ListTenantFeatureGrants(w http.ResponseWriter, r *http.Request) {
	if h.subSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "subscription service unavailable"})
		return
	}
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}
	grants, err := h.subSvc.ListTenantFeatureGrants(r.Context(), tenantID)
	if err != nil {
		h.log.Error("failed to list feature grants", zap.Error(err))
		writeJSON(w, http.StatusOK, map[string]any{"grants": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": grants})
}

// GrantTenantFeature godoc
// @Summary Grant a single named add-on feature to a tenant (platform admin)
// @Description Unlocks one feature_definitions code for a tenant independent of its
// @Description subscription plan (e.g. multi_branch_pricing, batch_period_pricing, flash_sale).
// @Description The tenant's own settings page still gates the actual on/off switch.
// @Tags Platform
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/feature-grants [post]
func (h *PlatformHandler) GrantTenantFeature(w http.ResponseWriter, r *http.Request) {
	if h.subSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "subscription service unavailable"})
		return
	}
	ctx := r.Context()
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}
	var body struct {
		FeatureCode string `json:"featureCode"`
		Notes       string `json:"notes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.FeatureCode == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "featureCode is required"})
		return
	}
	var grantedBy uuid.UUID
	if claims, ok := authclient.ClaimsFromContext(ctx); ok && claims != nil {
		grantedBy, _ = claims.UserID()
	}
	if err := h.subSvc.GrantTenantFeature(ctx, tenantID, body.FeatureCode, grantedBy, body.Notes); err != nil {
		h.log.Error("failed to grant tenant feature", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if h.featureHandler != nil {
		h.featureHandler.InvalidateCache(ctx, tenantID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// RevokeTenantFeature godoc
// @Summary Revoke a tenant's add-on feature grant (platform admin)
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Param feature_code path string true "Feature code"
// @Success 200 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/feature-grants/{feature_code} [delete]
func (h *PlatformHandler) RevokeTenantFeature(w http.ResponseWriter, r *http.Request) {
	if h.subSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "subscription service unavailable"})
		return
	}
	ctx := r.Context()
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}
	featureCode := chi.URLParam(r, "feature_code")
	if featureCode == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "feature_code is required"})
		return
	}
	var revokedBy uuid.UUID
	if claims, ok := authclient.ClaimsFromContext(ctx); ok && claims != nil {
		revokedBy, _ = claims.UserID()
	}
	if err := h.subSvc.RevokeTenantFeature(ctx, tenantID, featureCode, revokedBy); err != nil {
		h.log.Error("failed to revoke tenant feature", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if h.featureHandler != nil {
		h.featureHandler.InvalidateCache(ctx, tenantID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// UpdateSubscriptionStatus godoc
// @Summary Update subscription status (admin)
// @Description Updates the status of a tenant subscription. Requires platform owner.
// @Tags Platform
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Subscription UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /admin/subscriptions/{id}/status [put]
func (h *PlatformHandler) UpdateSubscriptionStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if body.Status == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status is required"})
		return
	}

	sub, err := h.client.TenantSubscription.UpdateOneID(id).
		SetStatus(tenantsubscription.Status(body.Status)).
		Save(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "subscription not found"})
			return
		}
		h.log.Error("failed to update subscription status", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update subscription"})
		return
	}
	// Add-ons follow the main status the admin set.
	if h.subSvc != nil {
		if serr := h.subSvc.SyncAddOnsWithMainNow(ctx, sub); serr != nil {
			h.log.Warn("subscription status: add-ons not synced", zap.String("tenant_id", sub.TenantID.String()), zap.Error(serr))
		}
	}

	if h.featureHandler != nil {
		h.featureHandler.InvalidateCache(ctx, sub.TenantID)
	}

	writeJSON(w, http.StatusOK, sub)
}

// ListTenants godoc
// @Summary List all tenants (admin)
// @Description Returns paginated tenants with their current subscription status. Supports search and status filter.
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Param page query int false "Page number (default 1)"
// @Param pageSize query int false "Page size (default 20, max 100)"
// @Param search query string false "Search by tenant name or slug"
// @Param status query string false "Filter by subscription status (ACTIVE, TRIAL, SUSPENDED, etc.)"
// @Success 200 {object} map[string]interface{}
// @Failure 500 {object} map[string]string
// @Router /admin/tenants [get]
func (h *PlatformHandler) ListTenants(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	statusFilter := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("status")))

	query := h.client.Tenant.Query()
	if search != "" {
		query = query.Where(
			enttenant.Or(
				enttenant.NameContainsFold(search),
				enttenant.SlugContainsFold(search),
			),
		)
	}

	total, err := query.Clone().Count(ctx)
	if err != nil {
		h.log.Error("failed to count tenants", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	offset := (page - 1) * pageSize
	tenants, err := query.
		WithSubscriptions(func(q *ent.TenantSubscriptionQuery) {
			q.WithPlan()
		}).
		Offset(offset).
		Limit(pageSize).
		All(ctx)
	if err != nil {
		h.log.Error("failed to list tenants", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	type tenantRow struct {
		ID                 string `json:"id"`
		Name               string `json:"name"`
		Slug               string `json:"slug"`
		SubscriptionStatus string `json:"subscriptionStatus,omitempty"`
		SubscriptionID     string `json:"subscriptionId,omitempty"`
		PlanName           string `json:"planName,omitempty"`
		PlanCode           string `json:"planCode,omitempty"`
		CurrentPeriodEnd   string `json:"currentPeriodEnd,omitempty"`
		SubscriptionExempt bool   `json:"subscriptionExempt"`
	}

	data := make([]tenantRow, 0, len(tenants))
	for _, t := range tenants {
		exempt := t.SubscriptionExempt
		if !exempt && h.subSvc != nil {
			exempt = h.subSvc.IsExemptTenant(ctx, t.ID)
		}
		row := tenantRow{
			ID:                 t.ID.String(),
			Name:               t.Name,
			Slug:               t.Slug,
			SubscriptionExempt: exempt,
		}
		if len(t.Edges.Subscriptions) > 0 {
			sub := t.Edges.Subscriptions[0]
			subStatus := strings.ToUpper(string(sub.Status))
			// Apply status filter if provided
			if statusFilter != "" && subStatus != statusFilter {
				continue
			}
			row.SubscriptionStatus = subStatus
			row.SubscriptionID = sub.ID.String()
			if !sub.CurrentPeriodEnd.IsZero() {
				row.CurrentPeriodEnd = sub.CurrentPeriodEnd.Format("2006-01-02T15:04:05Z")
			}
			if sub.Edges.Plan != nil {
				row.PlanName = sub.Edges.Plan.Name
				row.PlanCode = sub.Edges.Plan.PlanCode
			}
		} else if statusFilter != "" {
			// Tenant has no subscription — skip if filtering by status
			continue
		}
		data = append(data, row)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"data":     data,
		"total":    total,
		"page":     page,
		"pageSize": pageSize,
	})
}

// SetTenantExemption godoc
// @Summary Grant or revoke a tenant's subscription exemption (platform admin)
// @Description Flips TenantSubscriptionExempt. An exempt tenant bypasses ALL subscription
// @Description gating platform-wide (every feature unlocked, no limits) without needing a real
// @Description subscription record — for platform-owner-approved cases outside the built-in
// @Description demo/platform-owner slugs (e.g. a sponsored/service-charge pilot tenant).
// @Tags Platform
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant ID"
// @Param body body object{exempt=bool} true "Exemption flag"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /admin/tenants/{tenant_id}/exemption [patch]
func (h *PlatformHandler) SetTenantExemption(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	tenantID, ok := h.parseTenantParam(w, r)
	if !ok {
		return
	}

	var body struct {
		Exempt bool `json:"exempt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	if h.subSvc == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "subscription service unavailable"})
		return
	}
	if err := h.subSvc.SetTenantExemption(ctx, tenantID, body.Exempt); err != nil {
		h.log.Error("failed to set tenant exemption", zap.Error(err), zap.String("tenant_id", tenantID.String()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"tenantId": tenantID.String(),
		"exempt":   body.Exempt,
	})
}

// ListServiceConfigs returns all platform-level (tenant_id = nil) service configs.
func (h *PlatformHandler) ListServiceConfigs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	configs, err := h.client.ServiceConfig.Query().
		Where(serviceconfig.TenantIDIsNil()).
		Order(ent.Asc(serviceconfig.FieldConfigKey)).
		All(ctx)
	if err != nil {
		h.log.Error("failed to list service configs", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	type configRow struct {
		ID          string `json:"id"`
		ConfigKey   string `json:"configKey"`
		ConfigValue string `json:"configValue"`
		ConfigType  string `json:"configType"`
		Description string `json:"description"`
		IsSecret    bool   `json:"isSecret"`
		UpdatedAt   string `json:"updatedAt"`
	}

	data := make([]configRow, 0, len(configs))
	for _, c := range configs {
		val := c.ConfigValue
		if c.IsSecret {
			val = "••••••••"
		}
		data = append(data, configRow{
			ID:          c.ID.String(),
			ConfigKey:   c.ConfigKey,
			ConfigValue: val,
			ConfigType:  c.ConfigType,
			Description: c.Description,
			IsSecret:    c.IsSecret,
			UpdatedAt:   c.UpdatedAt.Format("2006-01-02T15:04:05Z"),
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{"data": data, "total": len(data)})
}

// CreateServiceConfig creates a new platform-level service config.
func (h *PlatformHandler) CreateServiceConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var body struct {
		ConfigKey   string `json:"configKey"`
		ConfigValue string `json:"configValue"`
		ConfigType  string `json:"configType"`
		Description string `json:"description"`
		IsSecret    bool   `json:"isSecret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if body.ConfigKey == "" || body.ConfigValue == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "configKey and configValue are required"})
		return
	}
	if body.ConfigType == "" {
		body.ConfigType = "string"
	}

	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("sc::"+body.ConfigKey))
	cfg, err := h.client.ServiceConfig.Create().
		SetID(id).
		SetConfigKey(body.ConfigKey).
		SetConfigValue(body.ConfigValue).
		SetConfigType(body.ConfigType).
		SetDescription(body.Description).
		SetIsSecret(body.IsSecret).
		Save(ctx)
	if err != nil {
		h.log.Error("failed to create service config", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create config"})
		return
	}

	writeJSON(w, http.StatusCreated, cfg)
}

// UpdateServiceConfig updates an existing service config's value and metadata.
func (h *PlatformHandler) UpdateServiceConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var body struct {
		ConfigValue string `json:"configValue"`
		ConfigType  string `json:"configType"`
		Description string `json:"description"`
		IsSecret    bool   `json:"isSecret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if body.ConfigValue == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "configValue is required"})
		return
	}

	upd := h.client.ServiceConfig.UpdateOneID(id).
		SetConfigValue(body.ConfigValue).
		SetDescription(body.Description).
		SetIsSecret(body.IsSecret)
	if body.ConfigType != "" {
		upd = upd.SetConfigType(body.ConfigType)
	}

	cfg, err := upd.Save(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "config not found"})
			return
		}
		h.log.Error("failed to update service config", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update config"})
		return
	}

	writeJSON(w, http.StatusOK, cfg)
}

// UpdateSubscription godoc
// @Summary Update subscription dates / plan / status (admin)
// @Description Allows platform admin to set trial_ends_at, current_period_end, status, or plan_code
// on any tenant subscription regardless of its current state. At least one field must be supplied.
// Invalidates the tenant's feature cache on success.
// @Tags Platform
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Subscription UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /admin/subscriptions/{id} [put]
func (h *PlatformHandler) UpdateSubscription(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid subscription id"})
		return
	}

	var body struct {
		TrialEndsAt       *string  `json:"trial_ends_at"`      // RFC3339 or null to clear
		CurrentPeriodEnd  *string  `json:"current_period_end"` // RFC3339
		Status            *string  `json:"status"`             // ACTIVE | TRIAL | EXPIRED | CANCELLED | SUSPENDED
		PlanCode          *string  `json:"plan_code"`          // switch plan
		CustomBasePrice   *float64 `json:"custom_base_price"`  // sales-agreed recurring price override for THIS subscription only
		CustomPriceReason *string  `json:"custom_price_reason"`
		// ClearCustomPrice reverts this subscription to the plan's normal list price. Distinct
		// from omitting custom_base_price (which leaves any existing override untouched) —
		// JSON null and "field absent" are indistinguishable on a bare pointer, so this needs its
		// own explicit flag.
		ClearCustomPrice bool `json:"clear_custom_price"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if body.TrialEndsAt == nil && body.CurrentPeriodEnd == nil && body.Status == nil && body.PlanCode == nil &&
		body.CustomBasePrice == nil && !body.ClearCustomPrice {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "at least one of trial_ends_at, current_period_end, status, plan_code, custom_base_price, clear_custom_price is required"})
		return
	}
	if body.CustomBasePrice != nil && *body.CustomBasePrice < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custom_base_price must not be negative"})
		return
	}
	if body.CustomBasePrice != nil && body.ClearCustomPrice {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custom_base_price and clear_custom_price are mutually exclusive"})
		return
	}

	sub, err := h.client.TenantSubscription.Get(ctx, id)
	if err != nil {
		if ent.IsNotFound(err) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "subscription not found"})
			return
		}
		h.log.Error("failed to get subscription", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	upd := h.client.TenantSubscription.UpdateOneID(id)

	if body.TrialEndsAt != nil {
		if *body.TrialEndsAt == "" {
			upd = upd.ClearTrialEndsAt()
		} else {
			t, parseErr := time.Parse(time.RFC3339, *body.TrialEndsAt)
			if parseErr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trial_ends_at must be RFC3339 (e.g. 2026-09-01T00:00:00Z) or empty string to clear"})
				return
			}
			upd = upd.SetTrialEndsAt(t)
		}
	}

	if body.CurrentPeriodEnd != nil {
		t, parseErr := time.Parse(time.RFC3339, *body.CurrentPeriodEnd)
		if parseErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "current_period_end must be RFC3339 (e.g. 2026-09-01T00:00:00Z)"})
			return
		}
		upd = upd.SetCurrentPeriodEnd(t)
		// A plan change waiting for the old renewal date moves with it.
		if meta, moved := subscriptions.WithScheduledChangeMoved(sub, t); moved {
			upd = upd.SetMetadata(meta)
		}
	}

	if body.Status != nil {
		upd = upd.SetStatus(tenantsubscription.Status(*body.Status))
	}

	planChanged := false
	if body.PlanCode != nil {
		plan, planErr := h.client.SubscriptionPlan.Query().
			Where(subscriptionplan.PlanCode(*body.PlanCode)).
			Only(ctx)
		if planErr != nil {
			if ent.IsNotFound(planErr) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "plan not found: " + *body.PlanCode})
				return
			}
			h.log.Error("failed to find plan", zap.Error(planErr))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		upd = upd.SetPlanID(plan.ID)
		// An agreed price belongs to the plan it was set on; this request can set a new one below.
		// Only clear when it does not: a clear and a set of the same column in one UPDATE is
		// refused by Postgres ("multiple assignments", Hadia's move on 2026-12-19).
		planChanged = plan.ID != sub.PlanID
		if planChanged && body.CustomBasePrice == nil && !body.ClearCustomPrice {
			upd = upd.ClearCustomBasePrice().ClearCustomPriceReason()
		}
	}

	if body.CustomBasePrice != nil || body.ClearCustomPrice {
		var setBy uuid.UUID
		if claims, ok := authclient.ClaimsFromContext(ctx); ok && claims != nil {
			setBy, _ = claims.UserID()
		}
		if body.ClearCustomPrice {
			upd = upd.ClearCustomBasePrice().ClearCustomPriceReason().SetCustomPriceSetAt(time.Now())
			if setBy != uuid.Nil {
				upd = upd.SetCustomPriceSetBy(setBy)
			}
		} else {
			upd = upd.SetCustomBasePrice(*body.CustomBasePrice).SetCustomPriceSetAt(time.Now())
			if body.CustomPriceReason != nil {
				upd = upd.SetCustomPriceReason(*body.CustomPriceReason)
			} else if planChanged {
				// The old plan's reason does not describe a price agreed for the new plan.
				upd = upd.ClearCustomPriceReason()
			}
			if setBy != uuid.Nil {
				upd = upd.SetCustomPriceSetBy(setBy)
			}
		}
	}

	updated, err := upd.Save(ctx)
	if err != nil {
		h.log.Error("failed to update subscription", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update subscription"})
		return
	}
	// Add-ons follow a status (or trial end) the admin set.
	if h.subSvc != nil && (body.Status != nil || body.TrialEndsAt != nil) {
		if serr := h.subSvc.SyncAddOnsWithMainNow(ctx, updated); serr != nil {
			h.log.Warn("subscription edit: add-ons not synced", zap.String("tenant_id", updated.TenantID.String()), zap.Error(serr))
		}
	}

	// A plan moved by the platform admin syncs the product rows and the included allowance.
	if updated.PlanID != sub.PlanID {
		if _, _, perr := subscriptions.SyncPlanProducts(ctx, h.client, updated.ID, sub.PlanID); perr != nil {
			h.log.Warn("admin subscription edit: plan products not synced", zap.String("subscription_id", id.String()), zap.Error(perr))
		}
		if h.subSvc != nil {
			h.subSvc.NotifyPlanApplied(ctx, updated, sub.PlanID)
		}
	}

	if h.featureHandler != nil {
		h.featureHandler.InvalidateCache(ctx, sub.TenantID)
	}

	// More time for the same cycle: the open renewal invoice's due date follows the new period
	// end, so the renewal job does not raise a second invoice for it.
	if body.CurrentPeriodEnd != nil && h.invoiceSvc != nil && !updated.CurrentPeriodEnd.Equal(sub.CurrentPeriodEnd) {
		if err := h.invoiceSvc.MoveOpenInvoiceDueDate(ctx, updated, "period end moved by platform admin"); err != nil {
			h.log.Warn("admin subscription edit: open invoice due date not moved", zap.String("subscription_id", id.String()), zap.Error(err))
		}
	}

	h.log.Info("subscription updated by admin",
		zap.String("subscription_id", id.String()),
		zap.String("tenant_id", sub.TenantID.String()),
	)
	writeJSON(w, http.StatusOK, updated)
}

// derivePlanTier returns a human-readable tier label from the plan code or tier order.
func derivePlanTier(planCode string, tierOrder int) string {
	code := strings.ToLower(planCode)
	switch {
	case strings.Contains(code, "starter") || tierOrder == 1:
		return "starter"
	case strings.Contains(code, "growth") || tierOrder == 2:
		return "growth"
	case strings.Contains(code, "professional") || strings.Contains(code, "pro") || tierOrder == 3:
		return "professional"
	case strings.Contains(code, "enterprise") || tierOrder >= 4:
		return "enterprise"
	case strings.Contains(code, "custom"):
		return "custom"
	case strings.Contains(code, "free"):
		return "free"
	default:
		if tierOrder > 0 {
			return strconv.Itoa(tierOrder)
		}
		return strings.ToLower(planCode)
	}
}

// DeleteServiceConfig removes a platform-level service config.
func (h *PlatformHandler) DeleteServiceConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	if err := h.client.ServiceConfig.DeleteOneID(id).Exec(ctx); err != nil {
		if ent.IsNotFound(err) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "config not found"})
			return
		}
		h.log.Error("failed to delete service config", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete config"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// --- Subscription invoices (platform owner) ---

func (h *PlatformHandler) parseTenantParam(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	if h.invoiceSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "invoice service not configured"})
		return uuid.Nil, false
	}
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return uuid.Nil, false
	}
	return tenantID, true
}

// GenerateSubscriptionInvoice godoc
// @Summary Generate a subscription invoice for a tenant (platform owner)
// @Description Creates + emails a subscription invoice with a durable pay link. Use ?force=true to regenerate for the current period.
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Param force query bool false "Bypass idempotency and regenerate"
// @Success 201 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/subscription/generate-invoice [post]
func (h *PlatformHandler) GenerateSubscriptionInvoice(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.parseTenantParam(w, r)
	if !ok {
		return
	}
	force := r.URL.Query().Get("force") == "true"
	res, err := h.invoiceSvc.GenerateForTenant(r.Context(), tenantID, force)
	if err != nil {
		h.log.Error("manual invoice generation failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

// ResendSubscriptionInvoice godoc
// @Summary Resend the latest subscription invoice email (platform owner)
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/subscription/invoice/resend [post]
func (h *PlatformHandler) ResendSubscriptionInvoice(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.parseTenantParam(w, r)
	if !ok {
		return
	}
	res, err := h.invoiceSvc.ResendLast(r.Context(), tenantID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// GetSubscriptionInvoice godoc
// @Summary Get the latest subscription invoice summary for a tenant (platform owner)
// @Tags Platform
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Router /admin/tenants/{tenant_id}/subscription/invoice [get]
func (h *PlatformHandler) GetSubscriptionInvoice(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.parseTenantParam(w, r)
	if !ok {
		return
	}
	res, err := h.invoiceSvc.LastInvoiceFor(r.Context(), tenantID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if res == nil {
		writeJSON(w, http.StatusOK, map[string]any{"invoice": nil})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// DownloadSubscriptionInvoicePDF godoc
// @Summary Download the latest subscription invoice PDF (platform owner)
// @Description Proxies the treasury invoice PDF so the UI needs no treasury auth.
// @Tags Platform
// @Produce application/pdf
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {file} binary
// @Router /admin/tenants/{tenant_id}/subscription/invoice/pdf [get]
func (h *PlatformHandler) DownloadSubscriptionInvoicePDF(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.parseTenantParam(w, r)
	if !ok {
		return
	}
	res, err := h.invoiceSvc.LastInvoiceFor(r.Context(), tenantID)
	if err != nil || res == nil || res.InvoiceID == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no invoice found for tenant"})
		return
	}
	data, err := h.invoiceSvc.FetchInvoicePDF(r.Context(), res.InvoiceID)
	if err != nil {
		h.log.Error("invoice pdf proxy failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to fetch invoice pdf"})
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	disposition := "inline"
	if r.URL.Query().Get("download") == "true" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition", disposition+`; filename="`+res.InvoiceNumber+`.pdf"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// personalAgreementIDs lists every personal agreement (any status: an ended one can still have
// open charges). The table holds a few rows per one-time tenant.
func (h *PlatformHandler) personalAgreementIDs(ctx context.Context) ([]uuid.UUID, error) {
	return h.client.SupportAgreement.Query().
		Where(func(s *entsql.Selector) {
			s.Where(sqljson.ValueEQ(supportagreement.FieldMetadata, subscriptions.CollectionPersonal, sqljson.Path(subscriptions.MetaCollection)))
		}).
		IDs(ctx)
}

// notPersonalCycle keeps the company's support charges (legacy cycles have no agreement).
func notPersonalCycle(personalIDs []uuid.UUID) predicate.SupportFeeCycle {
	if len(personalIDs) == 0 {
		return func(*entsql.Selector) {} // nothing personal to leave out
	}
	return supportfeecycle.Or(supportfeecycle.AgreementIDIsNil(), supportfeecycle.AgreementIDNotIn(personalIDs...))
}
