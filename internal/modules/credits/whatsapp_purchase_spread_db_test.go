package credits

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// payFor settles a credit purchase with this metadata, twice, as a redelivered payment would.
func (f *fixture) payFor(t *testing.T, amount int, metadata string) {
	t.Helper()
	id := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/s2s/"+f.tenantID.String()+"/payments/intents/"+id.String() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"reference_type":"credit_purchase","status":"succeeded","amount":"%d","metadata":%s}`, amount, metadata)
	}))
	defer srv.Close()
	cfg := serviceclient.DefaultConfig(srv.URL, "treasury-api", zap.NewNop())
	cfg.MaxElapsedTime = 300 * time.Millisecond
	log := zap.NewNop()
	svc := New(log, f.orm, billing.NewTokenWalletService(log, f.orm, f.db), subscriptions.New(f.orm, log, serviceclient.New(cfg), "key", uuid.Nil))
	for i := 0; i < 2; i++ {
		if err := svc.FulfilIntent(context.Background(), f.tenantID, id); err != nil {
			t.Fatalf("paid purchase: %v", err)
		}
	}
}

func (f *fixture) wantWhatsApp(t *testing.T, updates, replies, codes, promotions int64) {
	t.Helper()
	for tag, want := range map[string]int64{
		billing.ServiceWhatsAppUtility: updates, billing.ServiceWhatsAppService: replies,
		billing.ServiceWhatsAppAuthentication: codes, billing.ServiceWhatsAppMarketing: promotions,
	} {
		if got := f.bal(t, tag); got != want {
			t.Errorf("%s: %d credits, want %d", tag, got, want)
		}
	}
}

const paidUpdates = `{"credit_service":"whatsapp_utility","purchase_kind":"bundle","purchase_code":"bundle_500"%s}`

func TestABoughtWhatsAppBundleReachesEveryKindInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.payFor(t, 500, fmt.Sprintf(paidUpdates, ""))
	f.wantWhatsApp(t, 260, 20, 20, 50)
	// The next bundle stays whole: no kind is short any more.
	f.payFor(t, 500, fmt.Sprintf(paidUpdates, ""))
	f.wantWhatsApp(t, 760, 20, 20, 50)
}

func TestASplitPurchaseKeepsTheBuyersOwnSplitInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.payFor(t, 100, `{"purchase_kind":"mix","mix":[{"service":"whatsapp_utility","units":90},{"service":"whatsapp_service","units":10}]}`)
	f.wantWhatsApp(t, 90, 10, 0, 0)
}

// Moving credits out of a kind with automatic top-up could set off another card charge.
func TestAutomaticTopUpCreditsAreNotSpreadInPostgres(t *testing.T) {
	t.Run("the top-up itself", func(t *testing.T) {
		f := newFixture(t, map[string]any{})
		f.payFor(t, 500, fmt.Sprintf(paidUpdates, `,"auto_topup":true`))
		f.wantWhatsApp(t, 500, 0, 0, 0)
	})
	t.Run("a purchase of a kind that tops itself up", func(t *testing.T) {
		f := newFixture(t, map[string]any{})
		f.saveCard(t)
		f.grant(t, billing.ServiceWhatsAppUtility, KindBundle, "bundle_100", "first", 1)
		enableTopup(t, f, billing.ServiceWhatsAppUtility, 300, "bundle_100", nil)
		f.payFor(t, 500, fmt.Sprintf(paidUpdates, ""))
		f.wantWhatsApp(t, 600, 0, 0, 0)
	})
}

func TestAutoConvertOffKeepsAPurchaseInItsKindInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	promotions, _ := billing.LookupMeteredService(billing.ServiceWhatsAppMarketing)
	starting := func() int64 {
		t.Helper()
		snap, err := f.svc.Snapshot(context.Background(), f.tenantID, promotions)
		if err != nil {
			t.Fatal(err)
		}
		return snap.StartingUnits
	}
	if got := starting(); got != DefaultSpreadMarketingFloor {
		t.Errorf("the page is told promotions start at %d, want %d", got, DefaultSpreadMarketingFloor)
	}
	if err := f.svc.SetPlatformAutoConvert(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := starting(); got != 0 {
		t.Errorf("with auto-convert off the page is still told %d", got)
	}
	f.payFor(t, 500, fmt.Sprintf(paidUpdates, ""))
	f.wantWhatsApp(t, 500, 0, 0, 0)
}
