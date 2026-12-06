package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// CreditPurchaseRetry is a paid credit purchase whose grant failed, waiting for the reconcile job
// (credits/reconcile.go). Treasury owns the payment intent and the ledger gets a row only once a
// grant succeeds, so nothing else here records it. It was first kept in the tenant subscription's
// metadata, where any writer saving the whole object could drop it. A granted purchase's row is
// deleted; a failed one stays for support.
type CreditPurchaseRetry struct {
	ent.Schema
}

// Fields of the CreditPurchaseRetry.
func (CreditPurchaseRetry) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New).Immutable(),
		field.UUID("tenant_id", uuid.UUID{}).Immutable(),
		field.UUID("intent_id", uuid.UUID{}).Immutable().Comment("Treasury payment intent"),
		field.Enum("status").Values("retrying", "failed").Default("retrying"),
		field.Int("attempts").Default(0).Comment("Attempts claimed, counted before each try so a crash uses one up"),
		field.Time("next_attempt_at").Optional().Nillable().Comment("Due time, or the claim's lease while an attempt runs; null once failed"),
		field.Text("last_error").Default(""),
		field.Int("alert_attempts").Default(0).Comment("Tries at telling the platform admins a failed purchase needs them"),
		field.Time("next_alert_at").Optional().Nillable().Comment("When the alert is due, or its lease; null when none is due"),
		field.Time("alerted_at").Optional().Nillable().Comment("When the one alert for this purchase went out"),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

// Indexes of the CreditPurchaseRetry.
func (CreditPurchaseRetry) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "intent_id").Unique(),
		index.Fields("status", "next_attempt_at"),
	}
}
