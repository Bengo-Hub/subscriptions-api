package subscriptions

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/tenantemaildomain"
)

// Postgres-backed (skipped unless TEST_DATABASE_URL is set). The webmail admin console's tenant
// scope and suspend/unsuspend by address (Phase 3 of the 2026-11-30 mail plan).

func TestEmailMailScopeListsOnlyTheTenantsOwnDomainsAndAddresses(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantA := f.tenant(t, nil)
	tenantB := f.tenant(t, nil)
	expires := time.Now().UTC().AddDate(0, 1, 0)

	addDomain := func(tenant uuid.UUID, name string, status tenantemaildomain.Status) {
		ts, err := f.client.TenantSubscription.Query().All(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range ts {
			if s.TenantID == tenant {
				f.client.TenantEmailDomain.Create().SetTenantSubscriptionID(s.ID).SetDomain(name).SetStatus(status).SaveX(ctx)
				return
			}
		}
		t.Fatal("tenant subscription not found")
	}
	suffix := uuid.NewString()[:8]
	addDomain(tenantA, "a-"+suffix+".example", tenantemaildomain.StatusVERIFIED)
	addDomain(tenantA, "pending-"+suffix+".example", tenantemaildomain.StatusPENDING_DNS)
	addDomain(tenantB, "b-"+suffix+".example", tenantemaildomain.StatusVERIFIED)

	seatA := f.assign(t, f.seats(t, tenantA, "EMAIL_LITE", 1, expires)[0], "jane-"+suffix+"@codevertexafrica.com")
	f.assign(t, f.seats(t, tenantB, "EMAIL_LITE", 1, expires)[0], "bob-"+suffix+"@codevertexafrica.com")
	f.seats(t, tenantA, "EMAIL_LITE", 1, expires) // unassigned: holds no address

	scope, err := f.svc.EmailMailScope(ctx, tenantA)
	if err != nil {
		t.Fatal(err)
	}
	if len(scope.VerifiedDomains) != 1 || scope.VerifiedDomains[0] != "a-"+suffix+".example" {
		t.Fatalf("verified domains %v", scope.VerifiedDomains)
	}
	if len(scope.Mailboxes) != 1 || scope.Mailboxes[0].Email != *seatA.AssignedToEmail || scope.Mailboxes[0].NotifyEmail != "admin@acme.example" {
		t.Fatalf("mailboxes %+v", scope.Mailboxes)
	}
	if scope.SharedDomain != PlatformSharedEmailDomain {
		t.Fatalf("shared domain %q", scope.SharedDomain)
	}

	empty, err := f.svc.EmailMailScope(ctx, uuid.New())
	if err != nil || len(empty.VerifiedDomains) != 0 || len(empty.Mailboxes) != 0 {
		t.Fatalf("unknown tenant: %v %+v", err, empty)
	}
}

func TestEmailSuspendAndUnsuspendByEmail(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantA := f.tenant(t, nil)
	tenantB := f.tenant(t, nil)
	now := time.Now().UTC()
	addr := "jane-" + uuid.NewString()[:8] + "@codevertexafrica.com"
	lic := f.assign(t, f.seats(t, tenantA, "EMAIL_LITE", 1, now.AddDate(0, 1, 0))[0], addr)

	if _, err := f.svc.SuspendEmailLicenseByEmail(ctx, tenantB, addr, "", false); !errors.Is(err, ErrEmailLicenseNotFound) {
		t.Fatalf("another tenant suspending the address: err %v", err)
	}
	if _, err := f.svc.SuspendEmailLicenseByEmail(ctx, tenantA, addr, EmailSuspendReasonBilling, true); !errors.Is(err, ErrEmailSuspendReasonForbidden) {
		t.Fatalf("billing reason by hand: err %v", err)
	}
	if _, err := f.svc.SuspendEmailLicenseByEmail(ctx, tenantA, addr, "abuse", false); !errors.Is(err, ErrEmailSuspendReasonForbidden) {
		t.Fatalf("tenant setting abuse: err %v", err)
	}
	if _, err := f.svc.SuspendEmailLicenseByEmail(ctx, tenantA, "  "+addr+" ", "", false); err != nil {
		t.Fatalf("tenant suspending its own seat: %v", err)
	}
	got := f.reload(t, lic.ID)
	if got.Status != emaillicense.StatusSUSPENDED || got.SuspendReason == nil || *got.SuspendReason != "manual" {
		t.Fatalf("after suspend: %s %v", got.Status, got.SuspendReason)
	}
	if len(f.events(t, "license.suspended")) != 1 {
		t.Fatal("license.suspended not published")
	}
	if _, err := f.svc.SuspendEmailLicenseByEmail(ctx, tenantA, addr, "", false); !errors.Is(err, ErrEmailLicenseNotActive) {
		t.Fatalf("suspending twice: err %v", err)
	}

	if _, err := f.svc.UnsuspendEmailLicenseByEmail(ctx, tenantB, addr, true, now); !errors.Is(err, ErrEmailLicenseNotFound) {
		t.Fatalf("another tenant lifting it: err %v", err)
	}
	if _, err := f.svc.UnsuspendEmailLicenseByEmail(ctx, tenantA, addr, false, now); err != nil {
		t.Fatalf("tenant lifting its manual suspension: %v", err)
	}
	if f.reload(t, lic.ID).Status != emaillicense.StatusASSIGNED || len(f.events(t, "license.reactivated")) != 1 {
		t.Fatal("unsuspend by email did not reactivate")
	}
}

func TestEmailLicenceOwnerByEmailFindsTheHoldingTenant(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantA := f.tenant(t, nil)
	// Stored lowercase, as the real assign path does (NormalizeMailboxAddress); the lookup is
	// given a padded, mixed-case form to prove it normalises its input.
	addr := "owner-" + uuid.NewString()[:8] + "@codevertexafrica.com"
	lic := f.assign(t, f.seats(t, tenantA, "EMAIL_LITE", 1, time.Now().UTC().AddDate(0, 1, 0))[0], addr)

	owner, err := f.svc.EmailLicenceOwnerByEmail(ctx, " "+strings.ToUpper(addr[:1])+addr[1:]+" ")
	if err != nil {
		t.Fatal(err)
	}
	if owner.TenantID != tenantA || owner.LicenseID != lic.ID {
		t.Fatalf("owner %+v, want tenant %s licence %s", owner, tenantA, lic.ID)
	}
	if _, err := f.svc.EmailLicenceOwnerByEmail(ctx, "nobody-"+uuid.NewString()[:8]+"@codevertexafrica.com"); !errors.Is(err, ErrEmailLicenseNotFound) {
		t.Fatalf("unheld address: err %v", err)
	}
	if _, err := f.svc.EmailLicenceOwnerByEmail(ctx, "not an address"); !errors.Is(err, ErrEmailLicenseNotFound) {
		t.Fatalf("bad address: err %v", err)
	}
	// A deleted seat no longer holds the mailbox.
	f.client.EmailLicense.UpdateOneID(lic.ID).SetStatus(emaillicense.StatusDELETED).ExecX(ctx)
	if _, err := f.svc.EmailLicenceOwnerByEmail(ctx, addr); !errors.Is(err, ErrEmailLicenseNotFound) {
		t.Fatalf("deleted seat: err %v", err)
	}
}
