package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	entfeaturedefinition "github.com/bengobox/subscription-service/internal/ent/featuredefinition"
	enttenant "github.com/bengobox/subscription-service/internal/ent/tenant"
	"github.com/google/uuid"
)

// ErrExemptTenant is returned by lifecycle mutations when the target tenant is exempt
// from subscriptions (demo + platform-owner tenants). Handlers map it to a friendly
// no-op success so the demo/platform tenants never get a real subscription record.
var ErrExemptTenant = errors.New("tenant is exempt from subscriptions")

// exemptSlugs are tenants that bypass ALL subscription gating and must never own a
// subscription record: the demo sandbox and the platform owner. Kept in sync with the
// JWT-level exemption in auth-api (IsDemo / IsPlatformOwner) and the shared-auth-client
// IsGatingExempt funnel.
var exemptSlugs = map[string]bool{
	platformOwnerSlug: true, // platform owner (operating tenant)
	demoSlug:          true, // demo sandbox — see project_demo_tenant memory
}

// demoSlug is the public demo sandbox among exemptSlugs. Its exempt answer is marked
// IsDemoBypass, so each product gives it that product's free plan (owner, 2026-12-02).
const demoSlug = "codevertex-demo"

// ExemptSlugs lists the built-in exempt tenant slugs, for SQL reports that cannot call
// IsExemptTenant once per row.
func ExemptSlugs() []string {
	out := make([]string, 0, len(exemptSlugs))
	for slug := range exemptSlugs {
		out = append(out, slug)
	}
	sort.Strings(out)
	return out
}

// IsExemptTenant reports whether the tenant bypasses subscriptions entirely. The local
// Tenant mirror only carries slug/status (auth-api owns metadata), so exemption is by
// slug or by the configured platform tenant id. Fail-closed to NOT exempt on lookup error
// so a transient DB issue never silently disables billing for a paying tenant.
func (s *Service) IsExemptTenant(ctx context.Context, tenantID uuid.UUID) bool {
	if s.platformTenantID != uuid.Nil && tenantID == s.platformTenantID {
		return true
	}
	t, err := s.client.Tenant.Query().
		Where(enttenant.IDEQ(tenantID)).
		Only(ctx)
	if err != nil {
		return false
	}
	// Exempt if: the tenant slug is a built-in platform/demo slug, OR the platform explicitly
	// flagged this tenant subscription-exempt (configurable per-tenant grant).
	return t.SubscriptionExempt || exemptSlugs[t.Slug]
}

// platformOwnerSlug is the platform owner's own tenant among exemptSlugs.
const platformOwnerSlug = "codevertex"

// IsPlatformTenant reports whether the tenant is the platform owner's own tenant (not the demo
// sandbox and not a per-tenant exemption). Paid AI work is free only for this tenant (owner,
// 2026-11-12): the demo password is public, so the demo sandbox pays for AI like anyone.
// Fail closed (false) on a lookup error.
func (s *Service) IsPlatformTenant(ctx context.Context, tenantID uuid.UUID) bool {
	if s.platformTenantID != uuid.Nil && tenantID == s.platformTenantID {
		return true
	}
	t, err := s.client.Tenant.Query().Where(enttenant.IDEQ(tenantID)).Only(ctx)
	if err != nil {
		return false
	}
	return t.Slug == platformOwnerSlug
}

// IsDemoTenant reports whether the tenant is the public demo sandbox (demoSlug), whose answers
// carry is_demo_bypass so each product gives it its free plan. False on a lookup error, so the
// platform owner is never mistaken for the demo.
func (s *Service) IsDemoTenant(ctx context.Context, tenantID uuid.UUID) bool {
	t, err := s.client.Tenant.Query().Where(enttenant.IDEQ(tenantID)).Only(ctx)
	return err == nil && t.Slug == demoSlug
}

// SetTenantExemption flips a tenant's explicit subscription-exemption flag. Platform-admin only
// (the caller enforces authz). Returns the new value.
//
// Publishes tenant.subscription.updated (same NATS subject auth-api already subscribes to for
// plan/status sync) with a subscription_exempt field, so auth-api's SubscriptionSubscriber can
// mirror the flag onto its OWN Tenant row — the one actually stamped into the sub_exempt JWT
// claim every downstream service reads. Without this, flipping exemption here was previously
// silently inert for every JWT-based gate fleet-wide: this local flag only ever fed
// subscriptions-api's own backend jobs (dormancy/renewal/IsExemptTenant).
func (s *Service) SetTenantExemption(ctx context.Context, tenantID uuid.UUID, exempt bool) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if err = tx.Tenant.UpdateOneID(tenantID).SetSubscriptionExempt(exempt).Exec(ctx); err != nil {
		return err
	}

	tenantSlug := ""
	if t, terr := tx.Tenant.Get(ctx, tenantID); terr == nil {
		tenantSlug = t.Slug
	}
	s.writeOutboxEvent(ctx, tx, tenantID, "tenant", tenantID, "subscription.updated", map[string]any{
		"tenant_id":           tenantID.String(),
		"tenant_slug":         tenantSlug,
		"subscription_exempt": exempt,
	})

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// exemptResult builds the synthetic, fully-entitled result returned for exempt tenants:
// status ACTIVE, every catalog feature, no limit caps, Exempt=true. Billing/feature-gating
// fields (Status/AccessStatus/Features/Limits/BillingMode/Exempt) are ALWAYS the full-access
// exempt values below, regardless of anything found below — an exempt tenant is never billed
// and never loses access, full stop.
func (s *Service) exemptResult(ctx context.Context, tenantID uuid.UUID) *SubscriptionResult {
	now := time.Now()
	features := s.allFeatureCodes(ctx)
	// PlanName is client-facing: the pricing guide (2026-12-07) keeps internal labels such as
	// "Platform Exempt" off client accounts. PlanCode EXEMPT still marks the synthetic plan.
	result := &SubscriptionResult{
		TenantID:           tenantID,
		PlanCode:           "EXEMPT",
		PlanName:           "Full access",
		FacilityType:       "",
		Status:             "ACTIVE",
		AccessStatus:       "active",
		CurrentPeriodStart: now,
		CurrentPeriodEnd:   now.AddDate(100, 0, 0),
		Features:           features,
		Limits:             map[string]int{},
		BillingMode:        "exempt",
		IsPerpetual:        true,
		Exempt:             true,
		ActiveServiceTags:  s.allServiceTags(ctx),
		AddOns:             []AddOnInfo{},
	}
	// The demo is marked on this normal path (owner, 2026-12-02), with exempt true, so a product
	// can tell it from the older error-path answer (demoBypasResponse), which carries the mark for
	// the platform owner too and no exempt field.
	result.IsDemoBypass = s.IsDemoTenant(ctx, tenantID)
	// An exempt tenant can still carry a real TenantSubscription row purely for CLASSIFICATION/
	// PRESENTATION purposes (facility_type -> hospital-ui's adaptive nav; plan code/name for
	// display) — 2026-09-02, deliberately relaxed so a platform-owner-assigned plan (via the
	// admin-only PlatformHandler.AssignPlanToTenant, never the self-serve/payment paths, which
	// stay fully blocked by guardExempt below) can classify what an exempt tenant actually is,
	// instead of always defaulting to the richest facility tier. This can NEVER touch billing:
	// no field from this lookup feeds Status/AccessStatus/Features/Limits/BillingMode/Exempt
	// above, all of which are already fixed to the full-access exempt values regardless of
	// whether this lookup finds anything, errors, or is skipped entirely.
	if sub, err := s.getSubscription(ctx, tenantID); err == nil {
		if plan, perr := s.loadPlanWithFeatures(ctx, sub.PlanID); perr == nil && plan != nil {
			if ft, ok := plan.Metadata["facility_type"].(string); ok && ft != "" {
				result.FacilityType = ft
			}
			result.PlanCode = plan.PlanCode
			result.PlanName = plan.Name
		}
	}
	return result
}

// allFeatureCodes returns every boolean FEATURE code in the catalog so an exempt tenant's token
// carries the full entitlement set (belt-and-braces for any service that reads features directly
// rather than going through the auth-client gating-exempt funnel).
func (s *Service) allFeatureCodes(ctx context.Context) []string {
	rows, err := s.client.FeatureDefinition.Query().
		Where(entfeaturedefinition.KindEQ(entfeaturedefinition.KindFEATURE)).
		Select(entfeaturedefinition.FieldFeatureCode).
		All(ctx)
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.FeatureCode)
	}
	return out
}

// allServiceTags returns every distinct service_tag in the feature catalog, so an exempt
// tenant's token carries every module (belt-and-braces for RequireServiceAccess, mirroring
// allFeatureCodes' role for FeatureEnabled).
func (s *Service) allServiceTags(ctx context.Context) []string {
	rows, err := s.client.FeatureDefinition.Query().
		Unique(true).
		Select(entfeaturedefinition.FieldServiceTag).
		Strings(ctx)
	if err != nil {
		return []string{}
	}
	return rows
}

// guardExempt returns ErrExemptTenant when the tenant must not own a subscription.
// Used by lifecycle mutations to block creating/changing real subscription records for
// demo/platform tenants.
func (s *Service) guardExempt(ctx context.Context, tenantID uuid.UUID) error {
	if s.IsExemptTenant(ctx, tenantID) {
		return ErrExemptTenant
	}
	return nil
}

// IsExemptErr reports whether err is the exempt-tenant sentinel, so handlers can branch
// on it without importing errors.
func IsExemptErr(err error) bool { return errors.Is(err, ErrExemptTenant) }
