package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Assigning and unassigning email seats. Both the tenant's own routes (subscriptions-ui, user JWT)
// and the webmail admin console (mail-ui /admin through the S2S routes) call these, so the rules
// live in one place.

var (
	// ErrEmailAssignInvalid: the address or its domain cannot be used (HTTP 400).
	ErrEmailAssignInvalid = errors.New("the address cannot be assigned")
	// ErrEmailAssignConflict: the seat or the address is not free (HTTP 409).
	ErrEmailAssignConflict = errors.New("the seat or address is not free")
	// ErrEmailMailServerUnavailable: the mail server could not be asked whether the address exists (HTTP 503).
	ErrEmailMailServerUnavailable = errors.New("the mail server could not be reached, try again shortly")
	// ErrEmailUnassignForbidden: the seat's suspension does not allow unassigning it (HTTP 403).
	ErrEmailUnassignForbidden = errors.New("this seat cannot be unassigned while it is suspended for that reason")
)

// emailAssignError carries a message for the caller and a kind for the status code.
type emailAssignError struct {
	kind error
	msg  string
}

func (e *emailAssignError) Error() string { return e.msg }
func (e *emailAssignError) Unwrap() error { return e.kind }

func assignErr(kind error, format string, args ...any) error {
	return &emailAssignError{kind: kind, msg: fmt.Sprintf(format, args...)}
}

// MailboxExistsFunc asks the mail server whether an account with this exact address exists. Any
// error makes the assignment fail closed.
type MailboxExistsFunc func(ctx context.Context, address string) (bool, error)

// EmailLicenseAssignInput is one seat assignment.
type EmailLicenseAssignInput struct {
	TenantID  uuid.UUID
	LicenseID uuid.UUID
	Email     string
	// NotifyEmail is an address the new mailbox's owner can already read; the setup link goes there.
	NotifyEmail string
}

// AssignEmailLicense gives an available seat to a new address. Rules (2026-11-30, unchanged):
//   - the address is normalised to lower case and must be on the shared platform domain or one of
//     the tenant's VERIFIED custom domains;
//   - reserved platform role addresses on the shared domain are refused;
//   - only an AVAILABLE seat can be assigned; the same address again on an ASSIGNED seat is an
//     idempotent retry;
//   - no other licence in any tenant may hold the address, and it must not already exist on the
//     mail server, so a tenant can never take over someone else's mailbox.
//
// It publishes license.assigned, which email-provisioner turns into a mailbox and a setup link.
func (s *Service) AssignEmailLicense(ctx context.Context, in EmailLicenseAssignInput, exists MailboxExistsFunc) (*ent.EmailLicense, error) {
	address, localPart, domain, err := NormalizeMailboxAddress(in.Email)
	if err != nil {
		return nil, assignErr(ErrEmailAssignInvalid, "a valid email address is required")
	}
	notify := strings.TrimSpace(in.NotifyEmail)
	if notify != "" {
		n, _, _, nerr := NormalizeMailboxAddress(notify)
		if nerr != nil || n == address {
			return nil, assignErr(ErrEmailAssignInvalid, "the setup link must go to a valid address other than the new mailbox")
		}
		notify = n
	}

	tsID, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(in.TenantID)).OnlyID(ctx)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	if domain != PlatformSharedEmailDomain {
		ok, derr := TenantVerifiedDomain(ctx, s.client, tsID, domain)
		if derr != nil {
			return nil, derr
		}
		if !ok {
			return nil, assignErr(ErrEmailAssignInvalid, "domain %q is not the shared platform domain or one of this organisation's verified domains", domain)
		}
	}
	if IsReservedSharedAddress(localPart, domain) {
		return nil, assignErr(ErrEmailAssignConflict, "%s is reserved for the platform, choose another address", address)
	}

	lic, err := s.client.EmailLicense.Query().
		Where(emaillicense.ID(in.LicenseID), emaillicense.TenantSubscriptionIDEQ(tsID)).
		Only(ctx)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	sameAddressRetry := lic.Status == emaillicense.StatusASSIGNED && lic.AssignedToEmail != nil && strings.EqualFold(*lic.AssignedToEmail, address)
	if lic.Status != emaillicense.StatusAVAILABLE && !sameAddressRetry {
		return nil, assignErr(ErrEmailAssignConflict, "licence is %s; only an available licence can be assigned", lic.Status)
	}

	taken, err := MailboxAddressTaken(ctx, s.client, address, lic.ID)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, assignErr(ErrEmailAssignConflict, "%s is already in use", address)
	}
	if !sameAddressRetry {
		if exists == nil {
			return nil, ErrEmailMailServerUnavailable
		}
		found, xerr := exists(ctx, address)
		if xerr != nil {
			return nil, fmt.Errorf("%w: %v", ErrEmailMailServerUnavailable, xerr)
		}
		if found {
			return nil, assignErr(ErrEmailAssignConflict, "%s already exists on the mail server", address)
		}
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	update := tx.EmailLicense.UpdateOneID(lic.ID).
		SetAssignedToEmail(address).
		SetStatus(emaillicense.StatusASSIGNED)
	if !sameAddressRetry {
		update = update.SetAssignedAt(time.Now().UTC())
	}
	if notify != "" {
		meta := copyMeta(lic.Metadata)
		meta["notify_email"] = notify
		update = update.SetMetadata(meta)
	}
	updated, err := update.Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	s.writeOutboxEvent(ctx, tx, in.TenantID, "email", lic.ID, "license.assigned", map[string]any{
		"license_id":        lic.ID.String(),
		"assigned_to_email": address,
		"domain":            domain,
		"storage_quota_gb":  updated.StorageQuotaGB,
		"notify_email":      notify,
	})
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// UnassignEmailLicense frees a seat. The mailbox is locked (license.unassigned makes
// email-provisioner suspend it) and the seat becomes AVAILABLE for another address.
//
// Since 2026-12-02 a suspended seat follows the suspend rules: a manual suspension may be
// unassigned, an abuse one only by the platform, and a billing one never (paying the renewal is
// the way out). Before, unassigning a billing-suspended seat made it AVAILABLE again, so it could
// be handed to a new address without paying. An already free seat is a no-op.
func (s *Service) UnassignEmailLicense(ctx context.Context, tenantID, licenseID uuid.UUID, privileged bool) (*ent.EmailLicense, error) {
	lic, err := s.tenantEmailLicense(ctx, tenantID, licenseID, false)
	if err != nil {
		return nil, err
	}
	switch lic.Status {
	case emaillicense.StatusAVAILABLE:
		return lic, nil
	case emaillicense.StatusEXPIRED, emaillicense.StatusDELETED:
		return nil, ErrEmailLicenseEnded
	case emaillicense.StatusSUSPENDED:
		reason := ""
		if lic.SuspendReason != nil {
			reason = *lic.SuspendReason
		}
		switch {
		case reason == EmailSuspendReasonBilling:
			return nil, ErrEmailLicenseUnpaid
		case reason != "" && reason != "manual" && !privileged:
			return nil, ErrEmailUnassignForbidden
		}
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	updated, err := tx.EmailLicense.UpdateOneID(lic.ID).
		ClearAssignedToEmail().
		ClearSuspendReason().
		SetStatus(emaillicense.StatusAVAILABLE).
		Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	payload := map[string]any{
		"license_id":        lic.ID.String(),
		"assigned_to_email": lic.AssignedToEmail,
		"domain":            "",
	}
	if lic.AssignedToEmail != nil {
		payload["domain"] = MailboxDomain(*lic.AssignedToEmail)
	}
	s.writeOutboxEvent(ctx, tx, tenantID, "email", lic.ID, "license.unassigned", payload)
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// UnassignEmailLicenseByEmail frees the tenant's seat holding address (mail-ui admin console).
func (s *Service) UnassignEmailLicenseByEmail(ctx context.Context, tenantID uuid.UUID, address string, privileged bool) (*ent.EmailLicense, error) {
	lic, err := s.tenantLicenceByEmail(ctx, tenantID, address)
	if err != nil {
		return nil, err
	}
	return s.UnassignEmailLicense(ctx, tenantID, lic.ID, privileged)
}

// EmailSeat is one seat as the admin console lists it.
type EmailSeat struct {
	LicenseID      string     `json:"license_id"`
	TenantID       string     `json:"tenant_id"`
	PlanCode       string     `json:"plan_code"`
	PlanName       string     `json:"plan_name"`
	Status         string     `json:"status"`
	Email          string     `json:"email,omitempty"`
	SuspendReason  string     `json:"suspend_reason,omitempty"`
	StorageQuotaGB int        `json:"storage_quota_gb"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
}

// MaxListedEmailSeats caps one listing; the platform-wide list is for the owner's console only.
const MaxListedEmailSeats = 1000

// ListEmailSeats lists seats that are not deleted: one tenant's, or every tenant's when tenantID is
// nil (platform owner). Free seats come first, then by address.
func (s *Service) ListEmailSeats(ctx context.Context, tenantID *uuid.UUID) ([]EmailSeat, error) {
	q := s.client.EmailLicense.Query().
		Where(emaillicense.StatusNEQ(emaillicense.StatusDELETED)).
		WithEmailPlan().
		WithTenantSubscription().
		Limit(MaxListedEmailSeats)
	if tenantID != nil {
		tsID, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(*tenantID)).OnlyID(ctx)
		if ent.IsNotFound(err) {
			return []EmailSeat{}, nil
		}
		if err != nil {
			return nil, err
		}
		q = q.Where(emaillicense.TenantSubscriptionIDEQ(tsID))
	}
	lics, err := q.All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]EmailSeat, 0, len(lics))
	for _, l := range lics {
		seat := EmailSeat{
			LicenseID:      l.ID.String(),
			Status:         string(l.Status),
			StorageQuotaGB: l.StorageQuotaGB,
			ExpiresAt:      l.ExpiresAt,
		}
		if l.Edges.TenantSubscription != nil {
			seat.TenantID = l.Edges.TenantSubscription.TenantID.String()
		}
		if l.Edges.EmailPlan != nil {
			seat.PlanCode = l.Edges.EmailPlan.Code
			seat.PlanName = l.Edges.EmailPlan.Name
		}
		if l.AssignedToEmail != nil {
			seat.Email = strings.ToLower(*l.AssignedToEmail)
		}
		if l.SuspendReason != nil {
			seat.SuspendReason = *l.SuspendReason
		}
		out = append(out, seat)
	}
	sort.SliceStable(out, func(i, j int) bool {
		fi, fj := out[i].Status == string(emaillicense.StatusAVAILABLE), out[j].Status == string(emaillicense.StatusAVAILABLE)
		if fi != fj {
			return fi
		}
		if out[i].Email != out[j].Email {
			return out[i].Email < out[j].Email
		}
		return out[i].LicenseID < out[j].LicenseID
	})
	return out, nil
}
