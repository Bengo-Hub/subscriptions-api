package subscriptions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/outboxevent"
	"github.com/bengobox/subscription-service/internal/ent/tenantemaildomain"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Postgres-backed (skipped unless TEST_DATABASE_URL is set). Seat assign, unassign and listing,
// shared by the tenant's own routes and the webmail admin console (Phase 3, 2026-12-02).

func noMailbox(context.Context, string) (bool, error) { return false, nil }

func eventsFor(t *testing.T, f *emailFixture, licenseID uuid.UUID, eventType string) int {
	t.Helper()
	n, err := f.client.OutboxEvent.Query().
		Where(outboxevent.AggregateIDEQ(licenseID), outboxevent.EventTypeEQ(eventType)).
		Count(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEmailAssignLicenceRules(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantA := f.tenant(t, nil)
	tenantB := f.tenant(t, nil)
	expires := time.Now().UTC().AddDate(0, 1, 0)
	suffix := uuid.NewString()[:8]

	tsA := f.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantA)).OnlyX(ctx)
	f.client.TenantEmailDomain.Create().SetTenantSubscriptionID(tsA.ID).SetDomain("a-" + suffix + ".example").SetStatus(tenantemaildomain.StatusVERIFIED).SaveX(ctx)
	f.client.TenantEmailDomain.Create().SetTenantSubscriptionID(tsA.ID).SetDomain("p-" + suffix + ".example").SetStatus(tenantemaildomain.StatusPENDING_DNS).SaveX(ctx)

	seats := f.seats(t, tenantA, "EMAIL_LITE", 3, expires)
	seatB := f.seats(t, tenantB, "EMAIL_LITE", 1, expires)[0]
	addr := "Jane-" + suffix + "@codevertexafrica.com"

	assign := func(tenant, lic uuid.UUID, email, notify string, exists MailboxExistsFunc) error {
		_, err := f.svc.AssignEmailLicense(ctx, EmailLicenseAssignInput{TenantID: tenant, LicenseID: lic, Email: email, NotifyEmail: notify}, exists)
		return err
	}

	// Refusals, before anything changes.
	checks := []struct {
		name   string
		tenant uuid.UUID
		lic    uuid.UUID
		email  string
		notify string
		exists MailboxExistsFunc
		want   error
	}{
		{"bad address", tenantA, seats[0].ID, "not-an-address", "", noMailbox, ErrEmailAssignInvalid},
		{"notify is the mailbox", tenantA, seats[0].ID, addr, addr, noMailbox, ErrEmailAssignInvalid},
		{"unverified domain", tenantA, seats[0].ID, "x@p-" + suffix + ".example", "", noMailbox, ErrEmailAssignInvalid},
		{"another tenant's domain", tenantB, seatB.ID, "x@a-" + suffix + ".example", "", noMailbox, ErrEmailAssignInvalid},
		{"reserved address", tenantA, seats[0].ID, "support@codevertexafrica.com", "", noMailbox, ErrEmailAssignConflict},
		{"another tenant's seat", tenantB, seats[0].ID, addr, "", noMailbox, ErrEmailLicenseNotFound},
		{"mailbox already exists", tenantA, seats[0].ID, addr, "", func(context.Context, string) (bool, error) { return true, nil }, ErrEmailAssignConflict},
		{"mail server down", tenantA, seats[0].ID, addr, "", func(context.Context, string) (bool, error) { return false, errors.New("down") }, ErrEmailMailServerUnavailable},
		{"no checker", tenantA, seats[0].ID, addr, "", nil, ErrEmailMailServerUnavailable},
	}
	for _, c := range checks {
		if err := assign(c.tenant, c.lic, c.email, c.notify, c.exists); !errors.Is(err, c.want) {
			t.Errorf("%s: err %v, want %v", c.name, err, c.want)
		}
	}
	if got := f.reload(t, seats[0].ID); got.Status != emaillicense.StatusAVAILABLE {
		t.Fatalf("a refused assignment changed the seat: %s", got.Status)
	}

	// Success: normalised address, notify stored, one event.
	if err := assign(tenantA, seats[0].ID, "  "+addr+" ", "Admin@Acme.example", noMailbox); err != nil {
		t.Fatalf("assign: %v", err)
	}
	got := f.reload(t, seats[0].ID)
	want := "jane-" + suffix + "@codevertexafrica.com"
	if got.Status != emaillicense.StatusASSIGNED || got.AssignedToEmail == nil || *got.AssignedToEmail != want || got.Metadata["notify_email"] != "admin@acme.example" {
		t.Fatalf("after assign: %+v", got)
	}
	if n := eventsFor(t, f, seats[0].ID, "license.assigned"); n != 1 {
		t.Fatalf("license.assigned events: %d", n)
	}

	// Same address again is an idempotent retry (no mail-server check); a second seat cannot take it.
	if err := assign(tenantA, seats[0].ID, want, "", nil); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if err := assign(tenantA, seats[1].ID, want, "", noMailbox); !errors.Is(err, ErrEmailAssignConflict) {
		t.Fatalf("address held by another seat: %v", err)
	}
	if err := assign(tenantA, seats[0].ID, "other-"+suffix+"@codevertexafrica.com", "", noMailbox); !errors.Is(err, ErrEmailAssignConflict) {
		t.Fatalf("assigning an already assigned seat: %v", err)
	}
	// A verified custom domain works.
	if err := assign(tenantA, seats[1].ID, "info@a-"+suffix+".example", "", noMailbox); err != nil {
		t.Fatalf("verified domain: %v", err)
	}
}

func TestEmailUnassignLicenceRules(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantA := f.tenant(t, nil)
	tenantB := f.tenant(t, nil)
	expires := time.Now().UTC().AddDate(0, 1, 0)
	suffix := uuid.NewString()[:8]
	seats := f.seats(t, tenantA, "EMAIL_LITE", 4, expires)
	addrs := make([]string, len(seats))
	for i := range seats {
		addrs[i] = "u" + string(rune('a'+i)) + "-" + suffix + "@codevertexafrica.com"
		f.assign(t, seats[i], addrs[i])
	}
	setSuspended := func(i int, reason string) {
		f.client.EmailLicense.UpdateOneID(seats[i].ID).SetStatus(emaillicense.StatusSUSPENDED).SetSuspendReason(reason).ExecX(ctx)
	}
	setSuspended(1, "manual")
	setSuspended(2, "abuse")
	setSuspended(3, EmailSuspendReasonBilling)

	if _, err := f.svc.UnassignEmailLicenseByEmail(ctx, tenantB, addrs[0], true); !errors.Is(err, ErrEmailLicenseNotFound) {
		t.Fatalf("another tenant: %v", err)
	}
	if _, err := f.svc.UnassignEmailLicenseByEmail(ctx, tenantA, addrs[2], false); !errors.Is(err, ErrEmailUnassignForbidden) {
		t.Fatalf("abuse by the tenant: %v", err)
	}
	if _, err := f.svc.UnassignEmailLicenseByEmail(ctx, tenantA, addrs[3], true); !errors.Is(err, ErrEmailLicenseUnpaid) {
		t.Fatalf("billing even for the platform: %v", err)
	}
	for _, i := range []int{0, 1} {
		if _, err := f.svc.UnassignEmailLicenseByEmail(ctx, tenantA, addrs[i], false); err != nil {
			t.Fatalf("unassign %d: %v", i, err)
		}
		got := f.reload(t, seats[i].ID)
		if got.Status != emaillicense.StatusAVAILABLE || got.AssignedToEmail != nil || got.SuspendReason != nil {
			t.Fatalf("seat %d after unassign: %+v", i, got)
		}
		if n := eventsFor(t, f, seats[i].ID, "license.unassigned"); n != 1 {
			t.Fatalf("seat %d license.unassigned events: %d", i, n)
		}
	}
	if _, err := f.svc.UnassignEmailLicenseByEmail(ctx, tenantA, addrs[2], true); err != nil {
		t.Fatalf("abuse by the platform: %v", err)
	}
	// A free seat is a no-op with no new event.
	if _, err := f.svc.UnassignEmailLicense(ctx, tenantA, seats[0].ID, false); err != nil {
		t.Fatalf("free seat: %v", err)
	}
	if n := eventsFor(t, f, seats[0].ID, "license.unassigned"); n != 1 {
		t.Fatalf("no-op unassign published again: %d", n)
	}
}

func TestEmailListSeats(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantA := f.tenant(t, nil)
	tenantB := f.tenant(t, nil)
	expires := time.Now().UTC().AddDate(0, 1, 0)
	seatsA := f.seats(t, tenantA, "EMAIL_LITE", 3, expires)
	f.seats(t, tenantB, "EMAIL_LITE", 1, expires)
	f.assign(t, seatsA[0], "z-"+uuid.NewString()[:8]+"@codevertexafrica.com")
	f.client.EmailLicense.UpdateOneID(seatsA[2].ID).SetStatus(emaillicense.StatusDELETED).ExecX(ctx)

	list, err := f.svc.ListEmailSeats(ctx, &tenantA)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Status != "AVAILABLE" || list[1].Status != "ASSIGNED" || list[0].TenantID != tenantA.String() || list[0].PlanCode != "EMAIL_LITE" {
		t.Fatalf("tenant A seats: %+v", list)
	}
	unknown := uuid.New()
	if l, err := f.svc.ListEmailSeats(ctx, &unknown); err != nil || len(l) != 0 {
		t.Fatalf("unknown tenant: %v %+v", err, l)
	}
	all, err := f.svc.ListEmailSeats(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The shared test database holds other tests' seats too, so only the size is checked here.
	if len(all) < 3 || len(all) > MaxListedEmailSeats {
		t.Fatalf("platform list size %d", len(all))
	}
}
