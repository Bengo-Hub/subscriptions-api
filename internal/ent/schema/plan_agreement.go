package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// PlanAgreement is one plan agreement a company accepted: the general terms and the schedule of its
// own plan and price, exactly as they were shown, with who accepted them, when and from where. It is
// the evidence of the contract, so a row is never changed or deleted. The database refuses both
// (migrate.KeepPlanAgreements); only the mail_* columns, which record the sending of the copy, and
// tenant_id, when auth moves a tenant to another id, may change. It has no foreign keys, because it
// must outlive the subscription and the tenant row. SupportAgreement is something else: a recurring
// support charge.
type PlanAgreement struct {
	ent.Schema
}

// Fields of the PlanAgreement.
func (PlanAgreement) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New).Immutable(),
		field.UUID("tenant_id", uuid.UUID{}).Immutable(),
		field.UUID("tenant_subscription_id", uuid.UUID{}).Optional().Nillable().Immutable().
			Comment("The subscription at that moment; null when the agreement was accepted before the first subscription"),
		field.Enum("source").Values("dashboard", "checkout").Immutable().
			Comment("checkout: accepted for a plan being bought, which counts only once that plan is the company's plan"),

		field.String("terms_version").NotEmpty().Immutable(),
		field.UUID("plan_id", uuid.UUID{}).Immutable(),
		field.String("plan_code").NotEmpty().Immutable(),
		field.String("plan_name").NotEmpty().Immutable(),
		field.Float("price").Immutable().Comment("Agreed price per month, or the price of a one-time licence, before VAT"),
		field.String("currency").Default("KES").Immutable(),
		field.String("billing_cycle").NotEmpty().Immutable(),

		field.Text("document").NotEmpty().Immutable().Comment("The agreement as shown, JSON (agreements.Document), byte for byte what document_sha256 was made from"),
		field.String("document_sha256").NotEmpty().MaxLen(64).Immutable(),
		field.Bytes("pdf").Immutable().Comment("The accepted agreement with its acceptance details, given out again unchanged"),
		field.String("pdf_sha256").NotEmpty().MaxLen(64).Immutable(),

		field.UUID("accepted_by", uuid.UUID{}).Immutable().Comment("User id in auth-api"),
		field.String("signer_name").NotEmpty().Immutable(),
		field.String("signer_title").NotEmpty().Immutable(),
		field.String("signer_email").NotEmpty().Immutable(),
		field.Text("statement").NotEmpty().Immutable().Comment("The sentence the signer ticked"),
		field.Time("accepted_at").Immutable(),
		field.String("ip_address").Default("").Immutable(),
		field.Text("user_agent").Default("").Immutable(),

		field.Int("mail_attempts").Default(0).Comment("Tries at sending the copy, counted before each try"),
		field.Time("mail_next_at").Optional().Nillable().Comment("When the next try is due, or the lease of a running one; null when none is due"),
		field.Time("mailed_at").Optional().Nillable().Comment("When both sides were sent their copy"),
		field.String("mail_error").Default(""),
	}
}

// Indexes of the PlanAgreement.
func (PlanAgreement) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "accepted_at"),
		index.Fields("mail_next_at"),
	}
}
