package billing

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/apitokentransaction"
	"github.com/bengobox/subscription-service/internal/ent/apitokenwallet"
)

// AllowanceUse is how much of a recurring allowance wallet is used in its current period, read
// from the ledger: the period starts at the wallet's last reset (SetQuota, ref_type quota_reset).
// Granted is what the period holds in all (used plus what is left), so a trial's starter grant or
// a plan change's top-up are counted as they were really granted.
type AllowanceUse struct {
	Used    int64
	Granted int64
	Found   bool
}

// ServiceByPlanQuotaKey returns the credit service whose allowance a plan limit key grants
// (ai_credits_monthly is AI credits).
func ServiceByPlanQuotaKey(key string) (MeteredService, bool) {
	for _, code := range MeteredServiceCodes() {
		if s := creditServices[code]; s.PlanQuotaKey != "" && s.PlanQuotaKey == key && s.QuotaTag != "" {
			return s, true
		}
	}
	return MeteredService{}, false
}

// ReadAllowanceUse reads the current period's use of a tenant's allowance wallet. A tenant without
// the wallet reads Found false.
func ReadAllowanceUse(ctx context.Context, orm *ent.Client, tenantID uuid.UUID, quotaTag string) (AllowanceUse, error) {
	w, err := orm.ApiTokenWallet.Query().
		Where(apitokenwallet.TenantIDEQ(tenantID), apitokenwallet.ServiceTagEQ(quotaTag)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return AllowanceUse{}, nil
	}
	if err != nil {
		return AllowanceUse{}, fmt.Errorf("read allowance wallet: %w", err)
	}
	q := orm.ApiTokenTransaction.Query().Where(apitokentransaction.WalletIDEQ(w.ID))
	last, err := orm.ApiTokenTransaction.Query().
		Where(apitokentransaction.WalletIDEQ(w.ID), apitokentransaction.RefTypeEQ("quota_reset")).
		Order(ent.Desc(apitokentransaction.FieldCreatedAt)).
		First(ctx)
	switch {
	case err == nil:
		q = q.Where(apitokentransaction.CreatedAtGT(last.CreatedAt))
	case !ent.IsNotFound(err):
		return AllowanceUse{}, fmt.Errorf("read allowance reset: %w", err)
	}
	rows, err := q.Where(apitokentransaction.ActionIn(apitokentransaction.ActionDeduction, apitokentransaction.ActionRefund)).
		All(ctx)
	if err != nil {
		return AllowanceUse{}, fmt.Errorf("read allowance use: %w", err)
	}
	var used int64
	for _, r := range rows {
		used -= r.Tokens // a deduction is negative, a refund positive
	}
	if used < 0 {
		used = 0
	}
	return AllowanceUse{Used: used, Granted: used + w.Balance, Found: true}, nil
}
