package credits

import (
	"context"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// purchaseSpreadPolicy is what every WhatsApp kind should hold after a purchase.
var purchaseSpreadPolicy = billing.SpreadPolicy{Floors: map[string]int64{
	billing.ServiceWhatsAppService:        DefaultSpreadServiceFloor,
	billing.ServiceWhatsAppAuthentication: DefaultSpreadAuthFloor,
	billing.ServiceWhatsAppMarketing:      DefaultSpreadMarketingFloor,
	billing.ServiceWhatsAppUtility:        DefaultSpreadUtilityFloor,
}}

// spreadPurchase shares a paid WhatsApp bundle with the kinds the tenant has run short of (owner,
// 2026-12-28), whichever page it was bought on: a distributor bought 500 order updates and held no
// replies or promotions. The buyer's kind keeps at least half (billing.PlanPurchaseSpread).
//
// It leaves alone a split purchase (its buyer chose the lines), an automatic top-up, a kind that
// tops itself up (less in it could set off another card charge) and a tenant with auto-convert
// switched off. grantKey makes it apply once. The credits are already in, so a failure is logged
// and never fails the purchase; auto-convert still covers a send of a kind left empty.
func (s *Service) spreadPurchase(ctx context.Context, tenantID uuid.UUID, offer PurchaseOffer, grantKey string) {
	if offer.Kind != KindBundle || offer.Service.Group != billing.GroupWhatsApp || !s.AutoConvertEnabled(ctx, tenantID) {
		return
	}
	bought := offer.Service.BundleTag
	log := s.log.With(zap.String("tenant_id", tenantID.String()), zap.String("service", bought), zap.String("key", grantKey))
	topup, err := s.GetAutoTopup(ctx, tenantID, offer.Service.Code)
	if err != nil {
		log.Warn("bought WhatsApp credits not spread: auto top-up setting not read", zap.Error(err))
		return
	}
	if topup.Enabled {
		return
	}
	res, err := s.wallets.RebalanceWhatsApp(ctx, billing.RebalanceRequest{
		TenantID: tenantID, Key: grantKey + ":spread", Reason: billing.RebalanceReasonSpread,
		Plan: func(balances map[string]int64) ([]billing.WhatsAppMove, error) {
			return billing.PlanPurchaseSpread(balances, bought, offer.Units, purchaseSpreadPolicy)
		},
	})
	if err != nil {
		log.Warn("bought WhatsApp credits not spread", zap.Error(err))
		return
	}
	if len(res.Moves) > 0 {
		log.Info("bought WhatsApp credits spread", zap.Any("after", res.After))
	}
}
