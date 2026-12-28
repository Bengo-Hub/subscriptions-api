package credits

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent/apitokenwallet"
	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// ErrUnknownService is returned for a service that has no credits.
var ErrUnknownService = errors.New("unknown credit service")

// Holders lists the tenants with credits left for a service, bought or included. For a WhatsApp
// category it counts every category, since a tenant may pay for one with another. It narrows a
// search; Check still decides whether one of them can spend now.
func (s *Service) Holders(ctx context.Context, service string) ([]uuid.UUID, error) {
	spec, ok := billing.LookupMeteredService(service)
	if !ok {
		return nil, ErrUnknownService
	}
	tags := []string{spec.BundleTag}
	if spec.QuotaTag != "" {
		tags = append(tags, spec.QuotaTag)
	}
	if spec.Group == billing.GroupWhatsApp {
		for _, c := range billing.WhatsAppCategories() {
			tags = append(tags, c.Code)
		}
	}
	ids := []uuid.UUID{}
	err := s.orm.ApiTokenWallet.Query().
		Where(apitokenwallet.ServiceTagIn(tags...), apitokenwallet.BalanceGT(0)).
		Order(apitokenwallet.ByTenantID()).
		Unique(true).
		Select(apitokenwallet.FieldTenantID).
		Scan(ctx, &ids)
	if err != nil {
		return nil, fmt.Errorf("list credit holders: %w", err)
	}
	return ids, nil
}
