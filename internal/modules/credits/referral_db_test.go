package credits

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

func (f *fixture) aiBalance(t *testing.T, tenant uuid.UUID) int64 {
	t.Helper()
	var b int64
	err := f.db.QueryRow(`SELECT balance FROM api_token_wallets WHERE tenant_id = $1 AND service_tag = $2`, tenant, billing.ServiceAI).Scan(&b)
	if err != nil {
		return 0
	}
	return b
}

func (f *fixture) setConfig(t *testing.T, key, value string) {
	t.Helper()
	if err := f.orm.ServiceConfig.Create().SetConfigKey(key).SetConfigValue(value).SetConfigType("int").Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Gift a friend (owner, 2026-11-12): the inviter and the friend each get 5 AI credits once per
// friend, and an inviter is rewarded for at most 10 friends in all.
func TestReferralRewardOncePerFriend(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	inviter, friend := f.tenantID, uuid.New()

	got, err := f.svc.GrantReferralReward(ctx, inviter, friend)
	if err != nil || got.Inviter != DefaultReferralAIReward || got.Friend != DefaultReferralAIReward {
		t.Fatalf("first payment: %+v %v", got, err)
	}
	// A renewal or a redelivered event pays nothing more.
	got, err = f.svc.GrantReferralReward(ctx, inviter, friend)
	if err != nil || got.Inviter != 0 || got.Friend != 0 {
		t.Fatalf("second payment: %+v %v", got, err)
	}
	if b := f.aiBalance(t, inviter); b != DefaultReferralAIReward {
		t.Fatalf("inviter balance %d", b)
	}
	if b := f.aiBalance(t, friend); b != DefaultReferralAIReward {
		t.Fatalf("friend balance %d", b)
	}
	if got, err := f.svc.GrantReferralReward(ctx, inviter, inviter); err != nil || got.Inviter != 0 {
		t.Fatalf("a tenant cannot reward itself: %+v %v", got, err)
	}
}

// Whichever path grants an invited business's purchase pays the invite reward, once: the reconcile
// job, or a direct grant (the confirm route, the payment event and the admin grant all call
// FulfilIntent). A grant that fails pays nothing.
func TestEveryGrantPathPaysTheReferralRewardOnce(t *testing.T) {
	for _, path := range []string{"job", "direct"} {
		t.Run(path, func(t *testing.T) {
			f := newFixture(t, map[string]any{})
			unpaid := f.withTreasury(t)
			ctx, now, inviter, intent := context.Background(), time.Now().UTC(), uuid.New(), uuid.New()
			if err := f.orm.TenantSubscription.UpdateOneID(f.subID).SetReferredBy(inviter).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			unpaid.Store(true)
			if err := f.svc.FulfilIntent(ctx, f.tenantID, intent); err == nil || f.aiBalance(t, inviter) != 0 || f.aiBalance(t, f.tenantID) != 0 {
				t.Fatalf("an unpaid purchase paid a reward: %v", err)
			}
			unpaid.Store(false)
			if path == "job" {
				f.queue(t, intent, now)
				if res, err := f.svc.RunPurchaseReconcile(ctx, now); err != nil || res.Granted != 1 {
					t.Fatalf("job: %+v %v", res, err)
				}
			}
			// The first direct grant, then the same purchase again at once from several callers, then another purchase.
			if err := f.svc.FulfilIntent(ctx, f.tenantID, intent); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for range 5 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := f.svc.FulfilIntent(ctx, f.tenantID, intent); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			if err := f.svc.FulfilIntent(ctx, f.tenantID, uuid.New()); err != nil {
				t.Fatal(err)
			}
			if in, fr := f.aiBalance(t, inviter), f.aiBalance(t, f.tenantID); in != DefaultReferralAIReward || fr != DefaultReferralAIReward {
				t.Fatalf("inviter %d friend %d, want %d each", in, fr, DefaultReferralAIReward)
			}
			if got := f.bal(t, "sms"); got != 200 {
				t.Fatalf("two purchases granted %d SMS", got)
			}
		})
	}
}

// The cap holds even when friends pay at the same moment, and past it neither side is paid.
func TestReferralRewardCapHoldsUnderRace(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.setConfig(t, ReferralAICapConfigKey, "3")
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	paid, capped := 0, 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := f.svc.GrantReferralReward(ctx, f.tenantID, uuid.New())
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if got.Capped {
				capped++
				if got.Friend != 0 {
					t.Error("a friend past the cap was paid")
				}
			} else if got.Inviter > 0 {
				paid++
			}
		}()
	}
	wg.Wait()
	if paid != 3 || capped != 5 {
		t.Fatalf("paid %d capped %d, want 3 and 5", paid, capped)
	}
	if b := f.aiBalance(t, f.tenantID); b != 3*DefaultReferralAIReward {
		t.Fatalf("inviter balance %d", b)
	}
}

// A reward set above the owner's limit is held to it; zero turns rewards off.
func TestReferralTermsFromConfig(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.setConfig(t, ReferralAIRewardConfigKey, "50")
	if terms := f.svc.ReferralTerms(context.Background()); terms.RewardCredits != MaxReferralAIReward || terms.InviteCap != DefaultReferralAICap {
		t.Fatalf("terms %+v", terms)
	}
}
