package subscriptions

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/tenantemaildomain"
)

// PlatformSharedEmailDomain is the domain every tenant may draw addresses from
// without onboarding a custom domain.
const PlatformSharedEmailDomain = "codevertexafrica.com"

// defaultReservedLocalParts are role addresses on the shared platform domain
// that no tenant may claim: RFC 2142 roles, our own platform mailboxes, and the
// role aliases that live on info@ (Stalwart cannot search aliases, so they are
// listed here). EMAIL_RESERVED_LOCALPARTS (comma separated) replaces the list.
var defaultReservedLocalParts = []string{
	"postmaster", "abuse", "hostmaster", "webmaster", "admin", "administrator", "root",
	"mailer-daemon", "noreply", "no-reply", "info", "support", "ingest", "security",
	"billing", "sales", "careers", "contact", "hello", "notifications", "legal",
	"dmarc", "tlsrpt", "fbl", "privacy", "compliance",
}

// licenceHoldsMailboxStatuses are the statuses whose address still maps to a
// live (possibly suspended or archived) Stalwart account.
var licenceHoldsMailboxStatuses = []emaillicense.Status{
	emaillicense.StatusASSIGNED, emaillicense.StatusSUSPENDED, emaillicense.StatusEXPIRED,
}

// NormalizeMailboxAddress lower-cases and trims an address and splits it.
func NormalizeMailboxAddress(email string) (address, localPart, domain string, err error) {
	address = strings.ToLower(strings.TrimSpace(email))
	localPart, domain, ok := strings.Cut(address, "@")
	if !ok || localPart == "" || domain == "" || strings.ContainsAny(address, " \t\r\n<>,;") || strings.Count(address, "@") != 1 {
		return "", "", "", fmt.Errorf("invalid email address %q", email)
	}
	return address, localPart, domain, nil
}

// MailboxDomain returns the lower-cased domain of an address, or "" if it has none.
func MailboxDomain(email string) string {
	_, _, domain, err := NormalizeMailboxAddress(email)
	if err != nil {
		return ""
	}
	return domain
}

// IsReservedSharedAddress reports whether a local part on the shared platform
// domain is reserved for the platform itself. Custom tenant domains are never
// restricted: a tenant may use info@ on its own domain.
func IsReservedSharedAddress(localPart, domain string) bool {
	if domain != PlatformSharedEmailDomain {
		return false
	}
	list := defaultReservedLocalParts
	if raw := strings.TrimSpace(os.Getenv("EMAIL_RESERVED_LOCALPARTS")); raw != "" {
		list = strings.Split(raw, ",")
	}
	for _, r := range list {
		if strings.EqualFold(strings.TrimSpace(r), localPart) {
			return true
		}
	}
	return false
}

// MailboxAddressTaken reports whether any licence, in any tenant, other than
// exclude already holds this address. Addresses are unique across the whole
// platform because they are unique in Stalwart.
func MailboxAddressTaken(ctx context.Context, client *ent.Client, address string, exclude uuid.UUID) (bool, error) {
	q := client.EmailLicense.Query().Where(
		emaillicense.AssignedToEmailEqualFold(address),
		emaillicense.StatusIn(licenceHoldsMailboxStatuses...),
	)
	if exclude != uuid.Nil {
		q = q.Where(emaillicense.IDNEQ(exclude))
	}
	return q.Exist(ctx)
}

// TenantVerifiedDomain reports whether domain is one of this tenant
// subscription's VERIFIED custom email domains.
func TenantVerifiedDomain(ctx context.Context, client *ent.Client, tenantSubID uuid.UUID, domain string) (bool, error) {
	return client.TenantEmailDomain.Query().Where(
		tenantemaildomain.TenantSubscriptionIDEQ(tenantSubID),
		tenantemaildomain.DomainEQ(domain),
		tenantemaildomain.StatusEQ(tenantemaildomain.StatusVERIFIED),
	).Exist(ctx)
}
