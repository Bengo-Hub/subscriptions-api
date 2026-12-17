package main

import (
	"context"
	"fmt"
	"log"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/product"
)

// ── Email Hosting (Stalwart) ─────────────────────────────────────────────────
// Zoho-Mail-like per-seat email hosting product. See
// .claude/plans/codevertex-email-hosting-service-plan.md Parts 3/4/6.

func seedEmailHostingProduct(ctx context.Context, tx *ent.Tx) error {
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("product:email-hosting"))

	existing, err := tx.Product.Get(ctx, id)
	if err != nil && !ent.IsNotFound(err) {
		return fmt.Errorf("lookup email-hosting product: %w", err)
	}

	if existing != nil {
		if _, err := tx.Product.UpdateOneID(id).
			SetCode("email-hosting").
			SetName("Email Hosting").
			SetDescription("Per-user hosted email mailboxes (webmail, IMAP/SMTP, CalDAV/CardDAV on Standard+) — priced per license, not flat.").
			SetCategory(product.CategoryProduct).
			SetStatus(product.StatusActive).
			SetIsPlatform(false).
			SetIsBaseService(false).
			SetMonthlyPrice(0).
			SetYearlyPrice(0).
			SetOnetimePrice(0).
			SetIncludedInBundle(false).
			SetSortOrder(80).
			Save(ctx); err != nil {
			return fmt.Errorf("update email-hosting product: %w", err)
		}
	} else {
		if _, err := tx.Product.Create().
			SetID(id).
			SetCode("email-hosting").
			SetName("Email Hosting").
			SetDescription("Per-user hosted email mailboxes (webmail, IMAP/SMTP, CalDAV/CardDAV on Standard+) — priced per license, not flat.").
			SetCategory(product.CategoryProduct).
			SetStatus(product.StatusActive).
			SetIsPlatform(false).
			SetIsBaseService(false).
			SetMonthlyPrice(0).
			SetYearlyPrice(0).
			SetOnetimePrice(0).
			SetIncludedInBundle(false).
			SetSortOrder(80).
			Save(ctx); err != nil {
			return fmt.Errorf("create email-hosting product: %w", err)
		}
	}

	log.Println("  product: Email Hosting (email-hosting)")
	return nil
}

func seedEmailPlans(ctx context.Context, tx *ent.Tx) error {
	type planDef struct {
		id            uuid.UUID
		code          string
		name          string
		description   string
		monthly       float64
		yearly        float64
		storageGB     int
		maxAliases    int
		maxEmailSizeMB int
		sortOrder     int
		features      map[string]any
	}

	// Prices reviewed 2026-12-15 against what Kenyan businesses are offered (Find, Flip, Fix section in
	// .claude/plans/codevertex-mail-market-ready-2026-11-30.md). Per mailbox per year, before tax: Zoho
	// Mail Lite 5 GB KES 1,080 and 10 GB KES 1,350, Zoho Workplace Standard 30 GB KES 3,240, Zoho Mail
	// Premium 50 GB KES 4,320, Truehost 3 GB KES 672, HostAfrica 10 GB KES 1,542 (half-price offer).
	// Raised by the owner on 2026-12-17 so the lowest plan starts at KES 120 a month for 5 GB. Paid
	// yearly, Lite (1,152) is now slightly above Zoho's 5 GB plan. Yearly is 20% off twelve months.
	//
	// Vacation replies, calendar and contacts work for every mailbox in mail-ui and over
	// CalDAV/CardDAV, so every plan lists them.
	//
	// Feature flags below are modeled on Zoho Mail Lite/Premium's real
	// published feature list (custom domain, Calendar, Directory/Contacts,
	// MFA, migration assistance, S/MIME, email retention & eDiscovery) — not
	// every Zoho flag maps to a real Stalwart capability yet. Two flags are
	// explicitly ROADMAP (tracked for entitlement/plan-comparison purposes,
	// NOT yet enforced anywhere in email-provisioner/mail-ui — do not gate a
	// UI feature on these until the underlying Stalwart mechanism is
	// confirmed, per this plan's own "probe before building" discipline):
	// smime_encryption (Zoho Premium's S/MIME — Stalwart's own S/MIME support
	// unconfirmed) and email_retention_archival (Zoho Premium's Email
	// Retention & eDiscovery — no Stalwart equivalent investigated per the
	// master plan's Part 8 finding). Zoho's "Huge Attachment" mechanism
	// (raising the effective attachment ceiling well past max_email_size_mb
	// via a special send path) is deliberately NOT modeled — a non-trivial
	// Stalwart-side mechanism of its own, out of scope for this pass.
	//
	// Rate-limit defaults per plan Part 6 (Stalwart queue.limiter.inbound Layer 1,
	// written into Stalwart's config by email-provisioner at license-assign time).
	plans := []planDef{
		{
			id:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("email_plan:EMAIL_LITE")),
			code:           "EMAIL_LITE",
			name:           "Lite",
			description:    "Email on your own domain for one person or a small team, with calendar, contacts, auto-reply and phone access.",
			monthly:        120,
			yearly:         1152, // KES 96 a month
			storageGB:      5,
			maxAliases:     10,
			maxEmailSizeMB: 25,
			sortOrder:      1,
			features: map[string]any{
				"custom_domain":            true,
				"mfa_identity_management": true, // provided by platform SSO, not Stalwart-enforced per-plan
				"forwarding":               true,
				"autoresponder":            true,
				"calendar":                 true,
				"contacts":                 true,
				"shared_mailboxes":         false,
				"custom_sieve_filters":     false,
				"migration_assistance":     false,
				"smime_encryption":         false, // ROADMAP — see file header
				"email_retention_archival": false, // ROADMAP — see file header
				"priority_support":         false,
				"admin_delegation":         false,
				"max_daily_sends":          200,
				"max_hourly_sends":         30,
				"max_per_minute_sends":     10,
				"max_recipients_per_day":   500,
			},
		},
		{
			id:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("email_plan:EMAIL_STANDARD")),
			code:           "EMAIL_STANDARD",
			name:           "Standard",
			description:    "More storage and aliases for growing teams, with custom filters and help moving your old mail.",
			monthly:        200,
			yearly:         1920, // KES 160 a month
			storageGB:      15,
			maxAliases:     30,
			maxEmailSizeMB: 50,
			sortOrder:      2,
			features: map[string]any{
				"custom_domain":            true,
				"mfa_identity_management": true,
				"forwarding":               true,
				"autoresponder":            true,
				"calendar":                 true,
				"contacts":                 true,
				"shared_mailboxes":         false,
				"custom_sieve_filters":     true,
				"migration_assistance":     true,
				"smime_encryption":         false, // ROADMAP — see file header
				"email_retention_archival": false, // ROADMAP — see file header
				"priority_support":         false,
				"admin_delegation":         true,
				"max_daily_sends":          500,
				"max_hourly_sends":         60,
				"max_per_minute_sends":     15,
				"max_recipients_per_day":   1500,
			},
		},
		{
			id:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("email_plan:EMAIL_PROFESSIONAL")),
			code:           "EMAIL_PROFESSIONAL",
			name:           "Professional",
			description:    "The most storage, unlimited aliases, shared mailboxes and priority support for larger organisations.",
			monthly:        420,
			yearly:         4032, // KES 336 a month
			storageGB:      30,
			maxAliases:     -1, // unlimited
			maxEmailSizeMB: 100,
			sortOrder:      3,
			features: map[string]any{
				"custom_domain":            true,
				"mfa_identity_management": true,
				"forwarding":               true,
				"autoresponder":            true,
				"calendar":                 true,
				"contacts":                 true,
				"shared_mailboxes":         true,
				"custom_sieve_filters":     true,
				"migration_assistance":     true,
				"smime_encryption":         false, // ROADMAP — see file header
				"email_retention_archival": false, // ROADMAP — see file header
				"priority_support":         true,
				"admin_delegation":         true,
				"max_daily_sends":          2000,
				"max_hourly_sends":         150,
				"max_per_minute_sends":     25,
				"max_recipients_per_day":   5000,
			},
		},
	}

	for _, p := range plans {
		existing, err := tx.EmailPlan.Get(ctx, p.id)
		if err != nil && !ent.IsNotFound(err) {
			return fmt.Errorf("lookup email plan %s: %w", p.code, err)
		}

		if existing != nil {
			if _, err := tx.EmailPlan.UpdateOneID(p.id).
				SetCode(p.code).
				SetName(p.name).
				SetDescription(p.description).
				SetPricePerUserMonthly(p.monthly).
				SetPricePerUserYearly(p.yearly).
				SetStoragePerUserGB(p.storageGB).
				SetMaxAliases(p.maxAliases).
				SetMaxEmailSizeMB(p.maxEmailSizeMB).
				SetFeaturesJSON(p.features).
				SetIsActive(true).
				SetIsPublic(true).
				SetSortOrder(p.sortOrder).
				Save(ctx); err != nil {
				return fmt.Errorf("update email plan %s: %w", p.code, err)
			}
		} else {
			if _, err := tx.EmailPlan.Create().
				SetID(p.id).
				SetCode(p.code).
				SetName(p.name).
				SetDescription(p.description).
				SetPricePerUserMonthly(p.monthly).
				SetPricePerUserYearly(p.yearly).
				SetStoragePerUserGB(p.storageGB).
				SetMaxAliases(p.maxAliases).
				SetMaxEmailSizeMB(p.maxEmailSizeMB).
				SetFeaturesJSON(p.features).
				SetIsActive(true).
				SetIsPublic(true).
				SetSortOrder(p.sortOrder).
				Save(ctx); err != nil {
				return fmt.Errorf("create email plan %s: %w", p.code, err)
			}
		}

		log.Printf("  email plan: %s (%s) — KES %.0f/user/mo", p.name, p.code, p.monthly)
	}

	return nil
}
