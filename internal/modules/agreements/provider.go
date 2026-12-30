package agreements

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/config"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// ProviderConfigKey holds the platform owner's own company details for the agreement, JSON of
// config.ProviderConfig. A field left empty falls back to the service's configuration.
const ProviderConfigKey = "subscriptions.agreement_provider"

// Provider is the company that provides the service, as printed on an agreement.
type Provider config.ProviderConfig

// Provider returns the details in force.
func (s *Service) Provider(ctx context.Context) (Provider, error) {
	raw, err := subscriptions.PlatformConfig(ctx, s.orm, ProviderConfigKey)
	if err != nil {
		return Provider{}, err
	}
	p := s.provider
	if raw != "" {
		// Only the fields in the stored JSON change; empty ones are never stored.
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return Provider{}, fmt.Errorf("the stored company details (%s) cannot be read: %w", ProviderConfigKey, err)
		}
	}
	return p, nil
}

var hexColor = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// SetProvider stores the platform owner's own details. All fields empty goes back to the default.
func (s *Service) SetProvider(ctx context.Context, p Provider) (Provider, error) {
	for _, f := range []*string{&p.Name, &p.RegistrationNumber, &p.Address, &p.Email, &p.Phone, &p.Website, &p.LogoURL, &p.BrandColor} {
		*f = strings.TrimSpace(*f)
		if len([]rune(*f)) > 300 {
			return Provider{}, fmt.Errorf("%w: a field is longer than 300 characters", ErrInvalid)
		}
	}
	if p.Email != "" {
		if a, err := mail.ParseAddress(p.Email); err != nil || a.Address != p.Email {
			return Provider{}, fmt.Errorf("%w: the email address is not valid", ErrInvalid)
		}
	}
	for _, u := range []string{p.Website, p.LogoURL} {
		if u != "" && !strings.HasPrefix(u, "https://") {
			return Provider{}, fmt.Errorf("%w: the website and the logo must start with https://", ErrInvalid)
		}
	}
	if p.BrandColor != "" && !hexColor.MatchString(p.BrandColor) {
		return Provider{}, fmt.Errorf("%w: the colour must look like #9100B0", ErrInvalid)
	}
	raw := ""
	if p != (Provider{}) {
		b, err := json.Marshal(p)
		if err != nil {
			return Provider{}, fmt.Errorf("encode company details: %w", err)
		}
		raw = string(b)
	}
	if err := s.subs.SetPlatformConfig(ctx, ProviderConfigKey, raw, "json", "Company details printed on every plan agreement"); err != nil {
		return Provider{}, err
	}
	return s.Provider(ctx)
}

func (p Provider) party() Party {
	out := Party{Name: p.Name, Lines: []string{}}
	add := func(label, v string) {
		if v != "" {
			out.Lines = append(out.Lines, label+v)
		}
	}
	add("Company number: ", p.RegistrationNumber)
	add("", p.Address)
	add("Email: ", p.Email)
	add("Phone: ", p.Phone)
	add("Website: ", p.Website)
	return out
}

const (
	maxLogoBytes = 1 << 20
	logoTTL      = 6 * time.Hour
	logoRetry    = 5 * time.Minute
)

// logoCache keeps the provider's logo in memory, so a PDF does not wait for it each time.
type logoCache struct {
	mu    sync.Mutex
	url   string
	until time.Time
	png   []byte
}

// logo returns the provider's logo, or nil: a missing logo never stops an agreement.
func (s *Service) logo(ctx context.Context, url string) []byte {
	if url == "" {
		return nil
	}
	c := &s.logos
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.url == url && s.now().Before(c.until) {
		return c.png
	}
	img, err := fetchLogo(ctx, url)
	ttl := logoTTL
	if err != nil {
		s.log.Warn("agreement logo not loaded", zap.Error(err))
		ttl = logoRetry
		if c.url == url {
			img = c.png // the last good one
		}
	}
	c.url, c.png, c.until = url, img, s.now().Add(ttl)
	return img
}

func fetchLogo(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxLogoBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxLogoBytes {
		return nil, errors.New("the logo is larger than 1 MB")
	}
	switch http.DetectContentType(b) {
	case "image/png", "image/jpeg", "image/gif":
		return b, nil
	}
	return nil, errors.New("the logo is not a PNG, JPG or GIF picture")
}
