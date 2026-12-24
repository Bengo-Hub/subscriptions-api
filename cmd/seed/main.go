package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/subscription-service/internal/config"
	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/planfeature"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
)

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	// Prefer the direct PostgreSQL URL to bypass PgBouncer for seed DDL/DML.
	dbURL := cfg.Postgres.URL
	if cfg.Postgres.MigrateURL != "" {
		dbURL = cfg.Postgres.MigrateURL
	}

	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer db.Close()

	db.SetMaxIdleConns(2)
	db.SetMaxOpenConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetConnMaxIdleTime(1 * time.Minute)

	driver := entsql.OpenDB(dialect.Postgres, db)
	client := ent.NewClient(ent.Driver(driver))
	defer client.Close()

	if err := runSeed(ctx, client, cfg); err != nil {
		log.Fatalf("seed data: %v", err)
	}

	// Safety net for pre-migration tenants: zero product rows read as "everything active"
	// downstream until a first add-on row flips that (hadia, 2026-11-12).
	backfillZeroProductRows(ctx, client)
	// Subscriptions that have rows but lack some of their plan's products (mccl had no library
	// row). A dry run that only logs unless the owner switches the insert on.
	backfillMissingPlanProducts(ctx, client)
	// Included AI credits left on plans that grant none (audit 2026-11-14). A dry run that only
	// logs unless the owner switches the write on (-apply-clear-included-ai).
	clearIncludedAIAllowances(ctx, client, db)

	log.Println("database seed completed successfully")
}

// runSeed runs every seed step in ONE transaction. The named return is load-bearing:
// the deferred closure below keys commit-vs-rollback on `err`, and only a NAMED return
// value is assigned by `return fmt.Errorf(...)` before defers run. With an unnamed
// return the inner errors never reached the closure and a FAILED seed (e.g.
// validateCatalogLinkage) still committed.
func runSeed(ctx context.Context, client *ent.Client, cfg *config.Config) (err error) {
	tx, err := client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
			return
		}
		err = tx.Commit()
	}()

	// 0. Seed the platform feature/limit catalog (single source of truth, per service).
	// Must run before plan seeds so plan features can be validated against the catalog.
	if err := seedFeatureCatalog(ctx, tx); err != nil {
		return fmt.Errorf("seed feature catalog: %w", err)
	}

	// 1. Seed products (microservices)
	if err := seedProducts(ctx, tx); err != nil {
		return fmt.Errorf("seed products: %w", err)
	}

	// 1.1 Seed the email-hosting product + Lite/Standard/Professional plans.
	// See .claude/plans/codevertex-email-hosting-service-plan.md Parts 3/4.
	if err := seedEmailHostingProduct(ctx, tx); err != nil {
		return fmt.Errorf("seed email-hosting product: %w", err)
	}
	if err := seedEmailPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed email plans: %w", err)
	}

	// 1.2 Seed the standalone eTIMS API product + Basic/Growth/Scale plans, for
	// external (non-tenant) API consumers -- see .claude/plans/etims-api-
	// monetization-and-security-2026-08-18.md.
	if err := seedEtimsAPIProduct(ctx, tx); err != nil {
		return fmt.Errorf("seed etims-api-access product: %w", err)
	}
	if err := seedEtimsAPIPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed etims api plans: %w", err)
	}

	// 2.1 Seed the use-case PowerSuite families (POWERSUITE_{HOSP,DUKA}_{LITE,BASIC,PRO,GOLD};
	// the DAWA family was deleted 2026-12-09, pharmacies use Afya Chemist)
	// — evolved in place from the POS product lines; supersede the generic POWERSUITE_* and
	// POS_SUITE_* bundles (hard-deleted by migrateUseCasePowerSuite below).
	if err := seedUseCasePowerSuitePlans(ctx, tx); err != nil {
		return fmt.Errorf("seed use-case powersuite plans: %w", err)
	}

	// 2.1b Per-family perpetual buy-outright licenses (…_ONE_TIME) + annual support plans.
	if err := seedUseCasePowerSuiteOneTimePlans(ctx, tx); err != nil {
		return fmt.Errorf("seed use-case powersuite one-time plans: %w", err)
	}
	if err := seedUseCasePowerSuiteSupportPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed use-case powersuite support plans: %w", err)
	}

	// 2.1c Codevertex Afya (hospital-service) plans: AFYA_{CLINIC,FACILITY,HOSPITAL}
	// (+ one-time licenses + annual support) — see plans_hospital.go.
	if err := seedHospitalPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed hospital plans: %w", err)
	}
	if err := seedHospitalOneTimePlans(ctx, tx); err != nil {
		return fmt.Errorf("seed hospital one-time plans: %w", err)
	}
	if err := seedHospitalSupportPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed hospital support plans: %w", err)
	}

	// 2.1d Maskani property platform: MASKANI_{STARTER,GROWTH,PROFESSIONAL,ENTERPRISE}
	// (maskani modules + ERP + treasury at the same tier) — see plans_maskani.go.
	if err := seedMaskaniPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed maskani plans: %w", err)
	}

	// 2.1e Standalone treasury: TREASURY_{LITE,STARTER,GROWTH,PROFESSIONAL} for tenants that take
	// treasury alone (a guest house website, a Maskani estate that bills only). See plans_treasury.go.
	if err := seedTreasuryPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed treasury plans: %w", err)
	}

	// 2.1e2 Private Dedicated Platform plans for single-client builds (Hadia). See plans_dedicated.go.
	if err := seedDedicatedPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed dedicated plans: %w", err)
	}

	// 2.1f Standalone MarketFlow: MARKETFLOW_{STARTER,LITE,GROWTH,PRO,BUSINESS} for businesses that
	// take MarketFlow alone (Forever Business Owners and other marketing-only tenants). See
	// plans_marketflow.go.
	if err := seedMarketflowPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed marketflow plans: %w", err)
	}

	// 2.5 Seed TruLoad org-level plans (Starter, Growth, Professional + License)
	if err := seedTruLoadOrgPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed truload org plans: %w", err)
	}

	// 2.6 Seed TruLoad transporter portal plans (Basic, Standard, Premium)
	if err := seedTruLoadTransporterPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed transporter plans: %w", err)
	}

	// 2.7 Logistics standalone plans retired 2026-09-11 — psLogisticsBlock already granted
	// every one of their features/limits inside PowerSuite (a pure pre-existing duplicate,
	// confirmed via direct comparison); hard-deleted by migrateUseCasePowerSuite below.

	// 2.9 Seed ERP standalone plans
	if err := seedERPPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed erp plans: %w", err)
	}

	// 2.11 MarketFlow CRM standalone plans retired 2026-09-11 — folded into every PowerSuite
	// tier's psCRMBlock (4 feature-code gaps closed: profile_pages, webhooks, deal_pipeline,
	// whatsapp_integration); hard-deleted by migrateUseCasePowerSuite below. Its 2 AI-credit
	// one-time top-up packs are now bundles in the credits catalog (billing/credit_services.go),
	// so the old plan rows are switched off rather than seeded.
	if err := retireAICreditsAddonPlans(ctx, tx); err != nil {
		return fmt.Errorf("retire ai-credits addon plans: %w", err)
	}

	// 2.13 Seed ISP Billing standalone plans (hotspot + PPPoE product lines)
	if err := seedISPBillingPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed isp_billing plans: %w", err)
	}

	// 2.14 Projects & Invoicing standalone plans retired 2026-09-11 — folded into ERP's remit
	// (psProjectsBlock, gated T2+ alongside the rest of ERP: project_management, task_tracking,
	// time_tracking, invoicing, client_portal, recurring_invoices, team_collaboration at T2,
	// +milestone_billing/gantt_chart/budget_tracking/white_label_portal at T3); also folded into
	// standalone ERP's own erpFeatures at the same T2+ gate. Hard-deleted by
	// migrateUseCasePowerSuite below.

	// 2.15 Seed Library Management standalone plans (monthly/annual/one-time, 3 tiers)
	if err := seedLibraryPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed library plans: %w", err)
	}

	// 2.15b Seed Library annual support plans (SUPPORT_LIBRARY_*), mirroring the PowerSuite
	// support-plan schedule (12k/18k/25k/yr) — same entitlement-only, is_public=false shape.
	if err := seedLibrarySupportPlans(ctx, tx); err != nil {
		return fmt.Errorf("seed library support plans: %w", err)
	}

	// 2.15c Seed the client website yearly fee (KES 7,000); the build itself is not a plan.
	if err := seedWebsitePlans(ctx, tx); err != nil {
		return fmt.Errorf("seed website plans: %w", err)
	}

	// 2.16 Retire the per-cycle ANNUAL plan rows (*_YEARLY duplicates). Billing period is
	// now a per-subscription choice (MONTHLY/SEMI_ANNUAL/ANNUAL on one monthly-priced plan;
	// 6+ months waives the setup fee). Must run after every plan seed above.
	if err := retireAnnualPlanRows(ctx, tx); err != nil {
		return fmt.Errorf("retire annual plan rows: %w", err)
	}

	// 3. Seed bundles (delivery, pos-suite, complete)
	if err := seedBundles(ctx, tx); err != nil {
		return fmt.Errorf("seed bundles: %w", err)
	}

	// 3.5 Seed service charge plans
	if err := seedServiceChargePlans(ctx, tx); err != nil {
		return fmt.Errorf("seed service charge plans: %w", err)
	}

	// 3.52 Apply one-time setup/onboarding fees to recurring plans by service.
	if err := seedSetupFees(ctx, tx); err != nil {
		return fmt.Errorf("seed setup fees: %w", err)
	}

	// 3.55 Reconcile every plan's tier_limits_json keys against the feature catalog:
	// canonicalize aliases and warn on any key that is not a catalog LIMIT (or, for
	// standalone-service plans, belongs to a different service). Keeps plan limits
	// linked to the catalog instead of drifting as free-form strings.
	if err := reconcilePlanTierLimits(ctx, tx); err != nil {
		return fmt.Errorf("reconcile plan tier limits: %w", err)
	}

	// 3.555 Inject BASIC cross-service integration features into every plan by service tag
	// (e.g. POS plans get basic_inventory_access + basic_treasury_access). Additive + idempotent.
	if err := injectIntegrationFeatures(ctx, tx); err != nil {
		return fmt.Errorf("inject integration features: %w", err)
	}

	// 3.56 STRICT validation (fail-closed): abort the seed if any plan feature code or
	// tier-limit key is not in the catalog. Keeps the catalog the single source of truth
	// so backends/UI never gate on a code the catalog never defined.
	if err := validateCatalogLinkage(ctx, tx); err != nil {
		return fmt.Errorf("validate catalog linkage: %w", err)
	}

	// 3.57 Migrate subscribers off the superseded plans (generic POWERSUITE_*, POS_SUITE_*,
	// POS_HOSP/DUKA/DAWA licenses, POS_DEVICE_*, retired *_YEARLY rows, legacy ERP_ONE_TIME)
	// to their successors, then HARD-DELETE those plan rows (+ features/pricing history).
	if err := migrateUseCasePowerSuite(ctx, tx); err != nil {
		return fmt.Errorf("migrate use-case powersuite plans: %w", err)
	}

	// 3.6 Seed subscription coupons (platform discount codes for tenant billing)
	if err := seedCoupons(ctx, tx); err != nil {
		return fmt.Errorf("seed coupons: %w", err)
	}

	// 4. Seed RBAC permissions
	if err := seedRBACPermissions(ctx, tx); err != nil {
		return fmt.Errorf("seed rbac permissions: %w", err)
	}

	// 6. Seed rate limit configs
	if err := seedRateLimitConfigs(ctx, tx); err != nil {
		return fmt.Errorf("seed rate limit configs: %w", err)
	}

	// 7. Seed service configs
	if err := seedServiceConfigs(ctx, tx); err != nil {
		return fmt.Errorf("seed service configs: %w", err)
	}

	return nil
}

// featureDef supports both boolean features and rate-limited features with limits.
type featureDef struct {
	code             string
	limitValue       int     // 0 = unlimited (boolean feature), >0 = rate limit
	overageUnitPrice float64 // price per unit above limit (0 = no overage)
}

// universalFeatures are added to every plan at every tier.
// custom_branding represents the tenant branding tab in auth-ui (logo, primary
// color, font) which syncs to all downstream services via Redis — available
// to all tenants regardless of plan level.
// The messaging behaviours (birthday greetings and WhatsApp credit auto-convert) are on every plan
// too (owner, 2026-12-15). whatsapp_inbox_archive (the backup to the business's Google Drive)
// joins them once a first backup has worked. The business's Year in Review is on every plan too
// (owner, 2026-12-24).
var universalFeatures = []string{"custom_branding", "birthday_greetings", "whatsapp_credit_auto_convert", "year_recap"}

// withContactsFeatures come with contact_management: sending customers their own year in review
// needs the contacts and their consent (owner, 2026-12-24).
var withContactsFeatures = []string{"customer_year_recap"}

// planFeatureCodes is a plan's own codes plus universalFeatures, and withContactsFeatures when the
// plan has contact_management, without duplicates.
func planFeatureCodes(featureCodes []string) []string {
	seen := make(map[string]bool, len(featureCodes)+len(universalFeatures)+len(withContactsFeatures))
	merged := make([]string, 0, len(featureCodes)+len(universalFeatures)+len(withContactsFeatures))
	add := func(codes []string) {
		for _, c := range codes {
			if !seen[c] {
				seen[c] = true
				merged = append(merged, c)
			}
		}
	}
	add(featureCodes)
	add(universalFeatures)
	if seen["contact_management"] {
		add(withContactsFeatures)
	}
	return merged
}

func seedPlanFeatures(ctx context.Context, tx *ent.Tx, planID uuid.UUID, featureCodes []string) error {
	merged := planFeatureCodes(featureCodes)
	defs := make([]featureDef, len(merged))
	for i, code := range merged {
		defs[i] = featureDef{code: code}
	}
	return seedPlanFeaturesWithLimits(ctx, tx, planID, defs)
}

func seedPlanFeaturesWithLimits(ctx context.Context, tx *ent.Tx, planID uuid.UUID, features []featureDef) error {
	// Delete existing features for this plan to allow re-seeding
	existingFeatures, err := tx.PlanFeature.Query().
		Where(planfeature.PlanIDEQ(planID)).
		All(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return fmt.Errorf("query existing features: %w", err)
	}

	for _, ef := range existingFeatures {
		if err := tx.PlanFeature.DeleteOne(ef).Exec(ctx); err != nil {
			return fmt.Errorf("delete existing feature: %w", err)
		}
	}

	// Normalize aliases to canonical catalog codes, dedupe, and warn on codes
	// that are not present in the feature catalog (keeps the catalog authoritative).
	seen := make(map[string]bool, len(features))
	for _, f := range features {
		code := canonicalFeatureCode(f.code)
		if seen[code] {
			continue // duplicate after alias normalization (e.g. paystack_gateway + paystack_integration)
		}
		seen[code] = true

		if !isInCatalog(code) {
			log.Printf("WARN seed: plan feature %q is not in the feature catalog — add it to featureCatalog in feature_catalog.go", code)
		}

		builder := tx.PlanFeature.Create().
			SetPlanID(planID).
			SetFeatureCode(code).
			SetIsIncluded(true).
			SetOverageUnitPrice(f.overageUnitPrice)
		if f.limitValue > 0 {
			builder.SetLimitValue(f.limitValue)
		}
		if _, err := builder.Save(ctx); err != nil {
			return fmt.Errorf("create feature %s: %w", code, err)
		}
	}

	return nil
}

// reconcilePlanTierLimits links every plan's tier_limits_json keys back to the
// feature catalog. For each plan it canonicalizes alias keys, warns on any key
// that is not a catalog LIMIT, and — for standalone-service plans only — warns on
// keys owned by a different service. It NEVER drops keys (that would corrupt the
// flat Limits map emitted by buildResult into JWT sub_limits and the per-service
// gates); unknown keys surface as warnings for manual follow-up. The row is only
// rewritten when canonicalization actually changed a key, so it is idempotent and
// a no-op on data that already uses canonical limit codes.
func reconcilePlanTierLimits(ctx context.Context, tx *ent.Tx) error {
	plans, err := tx.SubscriptionPlan.Query().All(ctx)
	if err != nil {
		return fmt.Errorf("query plans for tier-limit reconcile: %w", err)
	}
	for _, p := range plans {
		if len(p.TierLimitsJSON) == 0 {
			continue
		}
		planTag := ""
		if p.ServiceTag != nil {
			planTag = *p.ServiceTag
		}
		standalone := p.PlanType == subscriptionplan.PlanTypeSTANDALONE_SERVICE

		rewritten := make(map[string]any, len(p.TierLimitsJSON))
		changed := false
		for k, v := range p.TierLimitsJSON {
			canon := canonicalFeatureCode(k)
			if canon != k {
				changed = true
			}
			svc, ok := limitServiceTag(canon)
			switch {
			case !ok:
				log.Printf("WARN seed: plan %q tier_limit %q is not a LIMIT in the feature catalog — add it to featureCatalog in feature_catalog.go", p.PlanCode, k)
			case standalone && svc != "platform" && planTag != "" && svc != planTag:
				log.Printf("WARN seed: plan %q (service=%s) tier_limit %q belongs to service %q", p.PlanCode, planTag, k, svc)
			}
			rewritten[canon] = v // last-writer-wins if an alias collides with its canonical form
		}
		if !changed {
			continue
		}
		if _, err := tx.SubscriptionPlan.UpdateOneID(p.ID).SetTierLimitsJSON(rewritten).Save(ctx); err != nil {
			return fmt.Errorf("rewrite tier limits for plan %s: %w", p.PlanCode, err)
		}
		log.Printf("  reconciled tier_limits for plan %s", p.PlanCode)
	}
	return nil
}
