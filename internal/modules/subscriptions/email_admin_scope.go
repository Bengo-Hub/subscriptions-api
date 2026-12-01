package subscriptions

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/tenantemaildomain"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// What a tenant admin may see and manage in the webmail admin console (mail-ui /admin, Phase 3 of
// the 2026-11-30 mail plan). This service owns which domains and mailboxes belong to a tenant, so
// mail-ui asks here on every admin request instead of keeping its own copy.

// EmailScopeMailbox is one address a tenant's licence holds.
type EmailScopeMailbox struct {
	Email         string `json:"email"`
	LicenseID     string `json:"license_id"`
	Status        string `json:"status"`
	SuspendReason string `json:"suspend_reason,omitempty"`
	// NotifyEmail is where setup links for this mailbox go (the address given at assignment).
	NotifyEmail string `json:"notify_email,omitempty"`
}

// EmailMailScope lists a tenant's verified custom domains and every address its licences hold. On
// the shared platform domain a tenant owns only the addresses in Mailboxes, never the whole domain.
type EmailMailScope struct {
	TenantID        string              `json:"tenant_id"`
	SharedDomain    string              `json:"shared_domain"`
	VerifiedDomains []string            `json:"verified_domains"`
	Mailboxes       []EmailScopeMailbox `json:"mailboxes"`
}

// EmailMailScope builds the scope for tenantID. A tenant with no subscription has an empty scope.
func (s *Service) EmailMailScope(ctx context.Context, tenantID uuid.UUID) (EmailMailScope, error) {
	out := EmailMailScope{
		TenantID:        tenantID.String(),
		SharedDomain:    PlatformSharedEmailDomain,
		VerifiedDomains: []string{},
		Mailboxes:       []EmailScopeMailbox{},
	}
	tsID, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).OnlyID(ctx)
	if ent.IsNotFound(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}

	domains, err := s.client.TenantEmailDomain.Query().
		Where(tenantemaildomain.TenantSubscriptionIDEQ(tsID), tenantemaildomain.StatusEQ(tenantemaildomain.StatusVERIFIED)).
		All(ctx)
	if err != nil {
		return out, err
	}
	for _, d := range domains {
		name := strings.ToLower(strings.TrimSpace(d.Domain))
		// The shared domain is never a tenant's whole domain, whatever a row says.
		if name != "" && name != PlatformSharedEmailDomain {
			out.VerifiedDomains = append(out.VerifiedDomains, name)
		}
	}
	sort.Strings(out.VerifiedDomains)

	lics, err := s.client.EmailLicense.Query().
		Where(
			emaillicense.TenantSubscriptionIDEQ(tsID),
			emaillicense.AssignedToEmailNotNil(),
			emaillicense.StatusIn(licenceHoldsMailboxStatuses...),
		).
		All(ctx)
	if err != nil {
		return out, err
	}
	for _, l := range lics {
		m := EmailScopeMailbox{
			Email:     strings.ToLower(strings.TrimSpace(*l.AssignedToEmail)),
			LicenseID: l.ID.String(),
			Status:    string(l.Status),
		}
		if l.SuspendReason != nil {
			m.SuspendReason = *l.SuspendReason
		}
		if v, ok := l.Metadata["notify_email"].(string); ok {
			m.NotifyEmail = v
		}
		out.Mailboxes = append(out.Mailboxes, m)
	}
	sort.Slice(out.Mailboxes, func(i, j int) bool { return out.Mailboxes[i].Email < out.Mailboxes[j].Email })
	return out, nil
}

// ErrEmailLicenseNotActive means the seat is not in a state that can be suspended.
var ErrEmailLicenseNotActive = errors.New("only an active licence can be suspended")

// ErrEmailSuspendReasonForbidden means a tenant admin asked for a reason only the platform may set.
var ErrEmailSuspendReasonForbidden = errors.New("only the platform can suspend for that reason")

// tenantLicenceByEmail finds the tenant's seat that holds address.
func (s *Service) tenantLicenceByEmail(ctx context.Context, tenantID uuid.UUID, address string) (*ent.EmailLicense, error) {
	addr, _, _, err := NormalizeMailboxAddress(address)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	tsID, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).OnlyID(ctx)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	lic, err := s.client.EmailLicense.Query().
		Where(
			emaillicense.TenantSubscriptionIDEQ(tsID),
			emaillicense.AssignedToEmailEQ(addr),
			emaillicense.StatusIn(licenceHoldsMailboxStatuses...),
		).
		First(ctx)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	return lic, nil
}

// EmailLicenceOwner is the tenant and seat that hold a mailbox address.
type EmailLicenceOwner struct {
	TenantID  uuid.UUID `json:"tenant_id"`
	LicenseID uuid.UUID `json:"license_id"`
	Status    string    `json:"status"`
}

// EmailLicenceOwnerByEmail finds the seat holding address in any tenant, with the same status
// filter as tenantLicenceByEmail. Only the platform owner's console uses it (through mail-ui's
// server), so a platform-owner suspend still goes through the licence rules instead of straight
// to the mailbox. ErrEmailLicenseNotFound when no seat holds the address.
func (s *Service) EmailLicenceOwnerByEmail(ctx context.Context, address string) (*EmailLicenceOwner, error) {
	addr, _, _, err := NormalizeMailboxAddress(address)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	lic, err := s.client.EmailLicense.Query().
		Where(
			emaillicense.AssignedToEmailEQ(addr),
			emaillicense.StatusIn(licenceHoldsMailboxStatuses...),
		).
		WithTenantSubscription().
		First(ctx)
	if err != nil || lic.Edges.TenantSubscription == nil {
		return nil, ErrEmailLicenseNotFound
	}
	return &EmailLicenceOwner{TenantID: lic.Edges.TenantSubscription.TenantID, LicenseID: lic.ID, Status: string(lic.Status)}, nil
}

// SuspendEmailLicense suspends one of the tenant's active seats and publishes license.suspended,
// which email-provisioner turns into a locked mailbox. reason defaults to manual; billing is the
// lifecycle job's alone, and abuse needs the platform (privileged).
func (s *Service) SuspendEmailLicense(ctx context.Context, tenantID, licenseID uuid.UUID, reason string, privileged bool) (*ent.EmailLicense, error) {
	switch reason {
	case "":
		reason = "manual"
	case "manual":
	case EmailSuspendReasonBilling:
		return nil, ErrEmailSuspendReasonForbidden
	default:
		if !privileged {
			return nil, ErrEmailSuspendReasonForbidden
		}
	}
	lic, err := s.tenantEmailLicense(ctx, tenantID, licenseID, false)
	if err != nil {
		return nil, err
	}
	if lic.Status != emaillicense.StatusASSIGNED && lic.Status != emaillicense.StatusAVAILABLE {
		return nil, ErrEmailLicenseNotActive
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	updated, err := tx.EmailLicense.UpdateOneID(lic.ID).
		SetStatus(emaillicense.StatusSUSPENDED).
		SetSuspendReason(reason).
		Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	payload := map[string]any{
		"license_id":        lic.ID.String(),
		"assigned_to_email": lic.AssignedToEmail,
		"suspend_reason":    reason,
	}
	if lic.AssignedToEmail != nil {
		payload["domain"] = MailboxDomain(*lic.AssignedToEmail)
	}
	s.writeOutboxEvent(ctx, tx, tenantID, "email", lic.ID, "license.suspended", payload)
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// SuspendEmailLicenseByEmail suspends the tenant's seat holding address (mail-ui admin console).
func (s *Service) SuspendEmailLicenseByEmail(ctx context.Context, tenantID uuid.UUID, address, reason string, privileged bool) (*ent.EmailLicense, error) {
	lic, err := s.tenantLicenceByEmail(ctx, tenantID, address)
	if err != nil {
		return nil, err
	}
	return s.SuspendEmailLicense(ctx, tenantID, lic.ID, reason, privileged)
}

// UnsuspendEmailLicenseByEmail lifts the suspension on the tenant's seat holding address, under the
// same rules as UnsuspendEmailLicense.
func (s *Service) UnsuspendEmailLicenseByEmail(ctx context.Context, tenantID uuid.UUID, address string, privileged bool, now time.Time) (*ent.EmailLicense, error) {
	lic, err := s.tenantLicenceByEmail(ctx, tenantID, address)
	if err != nil {
		return nil, err
	}
	return s.UnsuspendEmailLicense(ctx, tenantID, lic.ID, privileged, now)
}
