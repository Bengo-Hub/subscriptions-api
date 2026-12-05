package handlers

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/Bengo-Hub/httpware"
)

// A platform owner with no tenant selected reads their own business's credits and usage; a
// selected tenant still wins, and the platform-wide resolver keeps "" for all tenants.
func TestResolveOwnTenantID(t *testing.T) {
	own := "4414b8d9-6b00-4ad1-a0b4-3094cbc5e398"
	ctx := context.WithValue(httpware.WithTenantID(context.Background(), own), httpware.IsPlatformOwnerKey, true)

	r := httptest.NewRequest("GET", "/api/v1/credits", nil).WithContext(ctx)
	if got := resolveTenantID(r); got != "" {
		t.Fatalf("platform-wide resolver should stay empty, got %q", got)
	}
	if got := resolveOwnTenantID(r); got != own {
		t.Fatalf("own tenant: got %q want %q", got, own)
	}

	picked := "11111111-1111-1111-1111-111111111111"
	r = httptest.NewRequest("GET", "/api/v1/credits", nil).WithContext(ctx)
	r.Header.Set("X-Tenant-ID", picked)
	if got := resolveOwnTenantID(r); got != picked {
		t.Fatalf("a selected tenant wins: got %q", got)
	}

	tenant := httpware.WithTenantID(context.Background(), picked)
	r = httptest.NewRequest("GET", "/api/v1/credits", nil).WithContext(tenant)
	if got := resolveOwnTenantID(r); got != picked {
		t.Fatalf("a regular tenant: got %q", got)
	}
}
