package subscriptions

import (
	"testing"

	"github.com/google/uuid"
)

func TestNormalizeMailboxAddress(t *testing.T) {
	cases := []struct {
		in, addr, local, domain string
		ok                      bool
	}{
		{" John@Acme.CO.ke ", "john@acme.co.ke", "john", "acme.co.ke", true},
		{"no-at-sign", "", "", "", false},
		{"@acme.co.ke", "", "", "", false},
		{"john@", "", "", "", false},
		{"a@b@c.com", "", "", "", false},
		{"john doe@acme.co.ke", "", "", "", false},
		{"john@acme.co.ke,eve@x.com", "", "", "", false},
	}
	for _, c := range cases {
		addr, local, domain, err := NormalizeMailboxAddress(c.in)
		if (err == nil) != c.ok {
			t.Fatalf("NormalizeMailboxAddress(%q) err=%v, want ok=%v", c.in, err, c.ok)
		}
		if c.ok && (addr != c.addr || local != c.local || domain != c.domain) {
			t.Errorf("NormalizeMailboxAddress(%q) = %q %q %q", c.in, addr, local, domain)
		}
	}
}

func TestIsReservedSharedAddress(t *testing.T) {
	t.Setenv("EMAIL_RESERVED_LOCALPARTS", "")
	if !IsReservedSharedAddress("info", PlatformSharedEmailDomain) {
		t.Error("info@ on the shared domain must be reserved")
	}
	if !IsReservedSharedAddress("Postmaster", PlatformSharedEmailDomain) {
		t.Error("reserved check must ignore case")
	}
	if IsReservedSharedAddress("info", "acme.co.ke") {
		t.Error("a tenant's own domain is never restricted")
	}
	if IsReservedSharedAddress("jane", PlatformSharedEmailDomain) {
		t.Error("an ordinary name must not be reserved")
	}
	t.Setenv("EMAIL_RESERVED_LOCALPARTS", "ceo, board")
	if !IsReservedSharedAddress("board", PlatformSharedEmailDomain) || IsReservedSharedAddress("info", PlatformSharedEmailDomain) {
		t.Error("EMAIL_RESERVED_LOCALPARTS must replace the default list")
	}
}

func TestEmailLicenseSeatIDIsStablePerIntentAndIndex(t *testing.T) {
	intent := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	if EmailLicenseSeatID(intent, 0) != EmailLicenseSeatID(intent, 0) {
		t.Fatal("same intent and index must give the same id")
	}
	if EmailLicenseSeatID(intent, 0) == EmailLicenseSeatID(intent, 1) {
		t.Fatal("different seats of one intent must differ")
	}
	if EmailLicenseSeatID(intent, 0) == EmailLicenseSeatID(uuid.New(), 0) {
		t.Fatal("different intents must differ")
	}
}
