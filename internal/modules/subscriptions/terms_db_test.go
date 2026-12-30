package subscriptions

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bengobox/subscription-service/internal/ent/serviceconfig"
)

func TestPublishAndResetTerms(t *testing.T) {
	svc, client := newSupportTestService(t)
	ctx, now := context.Background(), time.Date(2027, 1, 5, 21, 30, 0, 0, time.UTC)
	start, err := svc.TermsSettings(ctx)
	if err != nil || start.Custom || start.Version != DefaultTermsVersion || start.Content != DefaultTerms {
		t.Fatalf("default: %q %v %v", start.Version, start.Custom, err)
	}
	if same, err := svc.PublishTerms(ctx, strings.ReplaceAll(DefaultTerms, "\n", "\r\n")+"\r\n", now); err != nil || same.Custom {
		t.Fatalf("saving the text in force must change nothing: %v %v", same.Custom, err)
	}
	for _, bad := range []string{"", "too short", strings.Repeat("x", maxTermsLength+1)} {
		if _, err := svc.PublishTerms(ctx, bad, now); !errors.Is(err, ErrInvalidTerms) {
			t.Errorf("%d characters: %v", len(bad), err)
		}
	}
	own, err := svc.PublishTerms(ctx, DefaultTerms+"\n\n## 17. Extra\n\n17.1 Text.", now)
	if err != nil || !own.Custom || own.Version != "2027-01-06.003000" || !strings.HasSuffix(own.Content, "17.1 Text.") || own.DefaultContent != DefaultTerms {
		t.Fatalf("own text: %q %v %v", own.Version, own.Custom, err)
	}
	if inForce, err := TermsInForce(ctx, client); err != nil || inForce != own.Terms {
		t.Fatalf("in force: %q %v", inForce.Version, err)
	}

	// A damaged stored text is an error, never a silent return to the default.
	client.ServiceConfig.Update().Where(serviceconfig.ConfigKeyEQ(TermsConfigKey)).SetConfigValue("{").ExecX(ctx)
	if _, err := TermsInForce(ctx, client); err == nil {
		t.Fatal("a damaged text was replaced without a word")
	}
	back, err := svc.ResetTerms(ctx)
	if err != nil || back.Custom || back.Version != DefaultTermsVersion {
		t.Fatalf("reset: %q %v %v", back.Version, back.Custom, err)
	}
	if n := client.ServiceConfig.Query().Where(serviceconfig.ConfigKeyEQ(TermsConfigKey)).CountX(ctx); n != 0 {
		t.Fatalf("%d rows are left", n)
	}
}
