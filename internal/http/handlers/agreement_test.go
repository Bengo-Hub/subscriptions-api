package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

func requestAs(c *authclient.Claims) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
	if c == nil {
		return r
	}
	return r.WithContext(authclient.ContextWithClaims(r.Context(), c))
}

// Only an admin of the company itself signs, and only for that company.
func TestWhoMaySignAnAgreement(t *testing.T) {
	own := uuid.New()
	h := NewAgreementHandler(zap.NewNop(), nil, nil)
	for _, c := range []struct {
		name   string
		claims *authclient.Claims
		may    bool
	}{
		{"admin", &authclient.Claims{TenantID: own.String(), Roles: []string{"admin"}}, true},
		{"owner", &authclient.Claims{TenantID: own.String(), Roles: []string{"owner"}}, true},
		{"superuser", &authclient.Claims{TenantID: own.String(), Roles: []string{"superuser"}}, true},
		{"cashier", &authclient.Claims{TenantID: own.String(), Roles: []string{"cashier"}}, false},
		{"platform owner", &authclient.Claims{TenantID: own.String(), Roles: []string{"admin"}, IsPlatformOwner: true}, false},
		{"service", &authclient.Claims{TenantID: own.String(), Roles: []string{"admin"}, IsService: true, ServiceName: "auth-api"}, false},
		{"no company", &authclient.Claims{Roles: []string{"admin"}}, false},
		{"nobody", nil, false},
	} {
		r := requestAs(c.claims)
		// A company named in the request changes nothing: the token decides.
		r.Header.Set("X-Tenant-ID", uuid.NewString())
		id, _, ok := signerTenant(r)
		if ok != c.may || (ok && id != own) {
			t.Errorf("%s: %v %v", c.name, id, ok)
		}
		if !c.may {
			w := httptest.NewRecorder()
			h.Accept(w, r)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "not_admin") {
				t.Errorf("%s: accept answered %d %s", c.name, w.Code, w.Body)
			}
		}
	}
}

// The terms of a subscribe request are accepted by the signed-in user. A platform owner never
// accepts for a customer.
func TestWhoAcceptsTheTerms(t *testing.T) {
	user, stranger := uuid.New(), uuid.New()
	body := subscriptions.CreateInput{TermsAccepted: true, TermsVersion: "v", TermsAcceptedBy: stranger}

	in := body
	claims := &authclient.Claims{TenantID: uuid.NewString(), Roles: []string{"admin"}}
	claims.Subject = user.String()
	setTermsAcceptance(requestAs(claims), &in)
	if in.TermsAcceptedBy != user || in.TermsLater || !in.TermsAccepted {
		t.Fatalf("a company user: %+v", in)
	}

	for _, owner := range []*authclient.Claims{
		{TenantID: uuid.NewString(), IsPlatformOwner: true},
		{TenantID: uuid.NewString(), IsPlatformOwner: true, IsService: true, ServiceName: "platform"},
	} {
		in = body
		setTermsAcceptance(requestAs(owner), &in)
		if !in.TermsLater || in.TermsAccepted || in.TermsVersion != "" || in.TermsAcceptedBy != uuid.Nil {
			t.Fatalf("a platform owner (service %v): %+v", owner.IsService, in)
		}
	}

	in = subscriptions.CreateInput{TrialDays: 14}
	auth := &authclient.Claims{IsService: true, ServiceName: "auth-api"}
	if setTermsAcceptance(requestAs(auth), &in); !in.TermsLater {
		t.Fatal("auth-api's sign-up trial needs no terms")
	}
	in = subscriptions.CreateInput{}
	if setTermsAcceptance(requestAs(auth), &in); in.TermsLater {
		t.Fatal("a service cannot start a paid plan without the terms")
	}
}

func TestSentence(t *testing.T) {
	for in, want := range map[string]string{"enter your job title": "Enter your job title.", "Done.": "Done.", "": ""} {
		if got := sentence(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
