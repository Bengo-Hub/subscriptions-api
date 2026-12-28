package billing

import (
	"context"
	"database/sql"

	events "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
)

// creditsAddedEvent is published as billing.credits.added when a tenant buys or is given credits.
// notifications-api then has the WhatsApp customers who waited for them answered.
const creditsAddedEvent = "credits.added"

// insertCreditsAdded writes the event in the credit's own transaction, so credits that were rolled
// back announce nothing. An allowance wallet, or credits that all went to units owed, is no news.
func insertCreditsAdded(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, serviceTag string, units, balance int64) error {
	spec, ok := LookupMeteredService(serviceTag)
	if !ok || balance <= 0 {
		return nil
	}
	return insertOutboxEvent(ctx, tx, events.NewEvent(creditsAddedEvent, "billing", tenantID, tenantID, map[string]any{
		"tenant_id": tenantID.String(), "service": spec.Code, "units": units, "balance": balance,
	}))
}
