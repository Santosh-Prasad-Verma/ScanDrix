package sandbox_test

import (
	"testing"

	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/failover"
	"github.com/scandrix/backend/internal/sandbox/vercel"
)

func TestFactoryOrderedFailoverChain_BlocksUnverifiedProvidersInProd(t *testing.T) {
	cfg := sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderAuto,
		E2B:          e2b.Config{APIKey: "k-e2b-1"},
		E2BFallback:  e2b.Config{APIKey: "k-e2b-2"},
		Vercel:       vercel.Config{Token: "k-vc", Enabled: true, AccountSlug: "scan-drix"},
	}

	for _, envVal := range []string{"production", "staging"} {
		t.Run(envVal, func(t *testing.T) {
			t.Setenv("APP_ENV", envVal)
			t.Setenv("ALLOW_UNVERIFIED_SANDBOX_FAILOVER", "")

			p := sandbox.NewSandboxProvider(cfg)
			fp, ok := p.(*failover.FailoverProvider)
			if !ok {
				t.Fatalf("expected *failover.FailoverProvider, got %T", p)
			}
			got := fp.SlotOrder()
			want := []string{"e2b-primary", "e2b-fallback"}
			if len(got) != len(want) {
				t.Fatalf("expected only verified slots %v in %s, got %v", want, envVal, got)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("slot[%d] = %q, want %q", i, got[i], want[i])
				}
			}
		})
	}

	t.Run("explicit override includes unverified slots", func(t *testing.T) {
		t.Setenv("APP_ENV", "staging")
		t.Setenv("ALLOW_UNVERIFIED_SANDBOX_FAILOVER", "true")

		p := sandbox.NewSandboxProvider(cfg)
		fp, ok := p.(*failover.FailoverProvider)
		if !ok {
			t.Fatalf("expected *failover.FailoverProvider, got %T", p)
		}
		if len(fp.SlotOrder()) != 3 {
			t.Fatalf("expected 3 slots when override set, got %v", fp.SlotOrder())
		}
	})
}
