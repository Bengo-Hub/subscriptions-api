package tenant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	enttenant "github.com/bengobox/subscription-service/internal/ent/tenant"
)

// ErrTenantUnknown means auth-api, which owns tenants, has no tenant with the given id.
var ErrTenantUnknown = errors.New("tenant not found in auth-api")

const ensureTimeout = 10 * time.Second

// EnsureTenantByID makes sure the tenant has its local row, fetching it from auth-api when it
// is missing. The request middleware only syncs the caller's own tenant, so a platform admin
// acting on a tenant that has never used this service needs this first.
func (s *Syncer) EnsureTenantByID(ctx context.Context, id uuid.UUID) error {
	exists, err := s.client.Tenant.Query().Where(enttenant.IDEQ(id)).Exist(ctx)
	if err != nil {
		return fmt.Errorf("tenant.Syncer: query tenant: %w", err)
	}
	if exists {
		return nil
	}

	slug, err := s.fetchSlugByID(ctx, id)
	if err != nil {
		return err
	}
	got, err := s.SyncTenant(ctx, slug)
	if err != nil {
		return err
	}
	if got != id {
		return fmt.Errorf("tenant.Syncer: slug %q resolved to %s, want %s", slug, got, id)
	}
	return nil
}

func (s *Syncer) fetchSlugByID(ctx context.Context, id uuid.UUID) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, ensureTimeout)
	defer cancel()
	endpoint := strings.TrimRight(s.authURL, "/") + "/api/v1/tenants/by-id/" + id.String()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("tenant.Syncer: build request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("tenant.Syncer: GET %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrTenantUnknown
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tenant.Syncer: auth-api HTTP %d for tenant %s", resp.StatusCode, id)
	}
	var remote authAPITenantResponse
	if err := json.NewDecoder(resp.Body).Decode(&remote); err != nil {
		return "", fmt.Errorf("tenant.Syncer: decode response: %w", err)
	}
	if strings.TrimSpace(remote.Slug) == "" {
		return "", fmt.Errorf("tenant.Syncer: auth-api returned no slug for tenant %s", id)
	}
	return remote.Slug, nil
}
