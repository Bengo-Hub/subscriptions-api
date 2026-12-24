package tenantmerge

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/supportagreement"
	"github.com/bengobox/subscription-service/internal/ent/supportfeecycle"
	"github.com/bengobox/subscription-service/internal/ent/tenantemaildomain"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Metadata keys the merge leaves on what it moved or ended.
const (
	metaEndedByMerge = "ended_by_merge"
	metaMovedByMerge = "moved_by_merge"
	// metaOutletID on an email domain is the outlet it serves. A domain that served all of S now
	// serves the outlet S became in T, so mail from it keeps S's brand.
	metaOutletID = "outlet_id"
)

// targetSubscription is T's newest subscription, which S's records join.
func targetSubscription(ctx context.Context, tx *ent.Tx, req Request) (*ent.TenantSubscription, error) {
	sub, err := tx.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(req.TargetID)).
		Order(ent.Desc(tenantsubscription.FieldCreatedAt)).First(ctx)
	if ent.IsNotFound(err) {
		return nil, fmt.Errorf("%w: %s has no subscription to join", ErrCannotMerge, slugOr(req.TargetSlug, req.TargetID))
	}
	return sub, err
}

func slugOr(slug string, id uuid.UUID) string {
	if slug != "" {
		return slug
	}
	return id.String()
}

func mergeMark(req Request, now time.Time) map[string]any {
	return map[string]any{"merge_id": req.MergeID.String(), "merged_into": req.TargetID.String(), "at": now.Format(time.RFC3339)}
}

// moveAgreements ends S's STANDARD support agreements, which belong to S's plan and close with it,
// waiving their cycles not yet invoiced. T keeps its own STANDARD agreement. S's SPECIAL agreements
// are their own deals and move to T with every cycle not yet paid. It returns the rows changed.
// S's agreements are found by tenant, because a STANDARD one may sit on an older subscription.
func moveAgreements(ctx context.Context, tx *ent.Tx, req Request, dst *ent.TenantSubscription, now time.Time) (int, error) {
	agreements, err := tx.SupportAgreement.Query().Where(supportagreement.TenantIDEQ(req.SourceID),
		supportagreement.StatusNEQ(supportagreement.StatusENDED)).All(ctx)
	if err != nil {
		return 0, err
	}
	rows := 0
	for _, a := range agreements {
		md := cloneMap(a.Metadata)
		if a.Kind == supportagreement.KindSTANDARD {
			md[metaEndedByMerge] = mergeMark(req, now)
			if err := tx.SupportAgreement.UpdateOneID(a.ID).SetStatus(supportagreement.StatusENDED).
				SetEndsAt(now).SetMetadata(md).Exec(ctx); err != nil {
				return rows, fmt.Errorf("end agreement %s: %w", a.ID, err)
			}
			n, err := tx.SupportFeeCycle.Update().Where(supportfeecycle.AgreementIDEQ(a.ID),
				supportfeecycle.StatusEQ(supportfeecycle.StatusPENDING)).
				SetStatus(supportfeecycle.StatusWAIVED).Save(ctx)
			if err != nil {
				return rows, fmt.Errorf("waive cycles of %s: %w", a.ID, err)
			}
			rows += 1 + n
			continue
		}
		md[metaMovedByMerge] = mergeMark(req, now)
		if err := tx.SupportAgreement.UpdateOneID(a.ID).SetTenantID(req.TargetID).
			SetTenantSubscriptionID(dst.ID).SetMetadata(md).Exec(ctx); err != nil {
			return rows, fmt.Errorf("move agreement %s: %w", a.ID, err)
		}
		n, err := tx.SupportFeeCycle.Update().Where(supportfeecycle.AgreementIDEQ(a.ID),
			supportfeecycle.StatusIn(supportfeecycle.StatusPENDING, supportfeecycle.StatusINVOICED, supportfeecycle.StatusOVERDUE)).
			SetTenantID(req.TargetID).SetTenantSubscriptionID(dst.ID).Save(ctx)
		if err != nil {
			return rows, fmt.Errorf("move cycles of %s: %w", a.ID, err)
		}
		rows += 1 + n
	}
	return rows, nil
}

// moveEmail moves S's email domains and mailboxes to T's subscription. A mailbox joins T's
// subscription to the same email product when T has one; otherwise S's product subscription moves
// to T with its mailboxes. It returns the rows changed.
func moveEmail(ctx context.Context, tx *ent.Tx, req Request, src, dst *ent.TenantSubscription) (int, error) {
	rows := 0
	domains, err := tx.TenantEmailDomain.Query().Where(tenantemaildomain.TenantSubscriptionIDEQ(src.ID)).All(ctx)
	if err != nil {
		return 0, err
	}
	for _, d := range domains {
		md := cloneMap(d.Metadata)
		if _, set := md[metaOutletID]; !set && req.HQOutletID != uuid.Nil {
			md[metaOutletID] = req.HQOutletID.String()
		}
		if err := tx.TenantEmailDomain.UpdateOneID(d.ID).SetTenantSubscriptionID(dst.ID).SetMetadata(md).Exec(ctx); err != nil {
			return rows, fmt.Errorf("move email domain %s: %w", d.Domain, err)
		}
		rows++
	}

	products, err := tx.ProductSubscription.Query().Where(productsubscription.TenantSubscriptionIDEQ(src.ID),
		productsubscription.HasEmailLicensesWith(emaillicense.StatusNEQ(emaillicense.StatusDELETED))).All(ctx)
	if err != nil {
		return rows, err
	}
	for _, ps := range products {
		own, err := tx.ProductSubscription.Query().Where(productsubscription.TenantSubscriptionIDEQ(dst.ID),
			productsubscription.ProductCodeEQ(ps.ProductCode)).First(ctx)
		switch {
		case ent.IsNotFound(err):
			if err := tx.ProductSubscription.UpdateOneID(ps.ID).SetTenantSubscriptionID(dst.ID).Exec(ctx); err != nil {
				return rows, fmt.Errorf("move %s: %w", ps.ProductCode, err)
			}
			rows++
			n, err := tx.EmailLicense.Update().Where(emaillicense.ProductSubscriptionIDEQ(ps.ID)).
				SetTenantSubscriptionID(dst.ID).Save(ctx)
			if err != nil {
				return rows, fmt.Errorf("move mailboxes of %s: %w", ps.ProductCode, err)
			}
			rows += n
		case err != nil:
			return rows, err
		default:
			n, err := tx.EmailLicense.Update().Where(emaillicense.ProductSubscriptionIDEQ(ps.ID),
				emaillicense.StatusNEQ(emaillicense.StatusDELETED)).
				SetTenantSubscriptionID(dst.ID).SetProductSubscriptionID(own.ID).Save(ctx)
			if err != nil {
				return rows, fmt.Errorf("move mailboxes of %s: %w", ps.ProductCode, err)
			}
			rows += n
		}
	}
	return rows, nil
}
