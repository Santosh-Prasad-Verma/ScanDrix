package sandbox_test

import (
	"errors"
	"testing"

	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/failover"
	"github.com/scandrix/backend/internal/sandbox/instabox"
	"github.com/scandrix/backend/internal/sandbox/sandscale"
	"github.com/scandrix/backend/internal/sandbox/vercel"
)

func TestFactoryOrderedFailoverChain_BlocksFallbacksAndUnverifiedProvidersInProd(t *testing.T) {
	cfg := sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderAuto,
		E2B:          e2b.Config{APIKey: "k-e2b-1"},
		E2BFallback:  e2b.Config{APIKey: "k-e2b-2"},
		Vercel:       vercel.Config{Token: "k-vc", Enabled: true, AccountSlug: "scan-drix"},
		Instabox:     instabox.Config{APIKey: "ibk_test"},
		Sandscale:    sandscale.Config{APIKey: "nia_test"},
	}

	for _, envVal := range []string{"production", "staging"} {
		t.Run("auto_"+envVal, func(t *testing.T) {
			t.Setenv("APP_ENV", envVal)
			t.Setenv("ALLOW_UNVERIFIED_SANDBOX_FAILOVER", "true")

			p := sandbox.NewSandboxProvider(cfg)
			ep, ok := p.(*e2b.E2BProvider)
			if !ok || ep == nil {
				t.Fatalf("expected direct *e2b.E2BProvider (no fallback chain) in %s, got %T", envVal, p)
			}
		})

		for _, blockedProvider := range []sandbox.ProviderType{
			sandbox.ProviderLocal,
			sandbox.ProviderType("e2b-fallback"),
			sandbox.ProviderType("vercel"),
			sandbox.ProviderType("instabox"),
			sandbox.ProviderType("sandscale"),
		} {
			t.Run("explicit_"+string(blockedProvider)+"_"+envVal, func(t *testing.T) {
				t.Setenv("APP_ENV", envVal)
				t.Setenv("ALLOW_LOCAL_SANDBOX", "true")
				pCfg := cfg
				pCfg.ProviderType = blockedProvider
				p := sandbox.NewSandboxProvider(pCfg)
				if p.IsAvailable() {
					t.Fatalf("provider %q must be unavailable in %s", blockedProvider, envVal)
				}
				if _, err := p.CreateSandboxWithRepo(t.Context(), sandbox.CreateSandboxParams{}); !errors.Is(err, sandbox.ErrSandboxUnavailable) {
					t.Fatalf("expected ErrSandboxUnavailable for %q in %s, got %v", blockedProvider, envVal, err)
				}
			})
		}
	}
}

func TestFactoryProdFallbackAllowlist_RejectsStockAndAllowsHardenedTemplates(t *testing.T) {
	const pinnedDigest = "ghcr.io/scandrix/scandrix-sandbox@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	for _, envVal := range []string{"production", "staging"} {
		t.Run("rejects_stock_templates_"+envVal, func(t *testing.T) {
			t.Setenv("APP_ENV", envVal)

			cfg := sandbox.FactoryConfig{
				ProviderType:          sandbox.ProviderAuto,
				ProdFallbackProviders: []string{"instabox", "sandscale"},
				E2B:                   e2b.Config{APIKey: "k-e2b-1"},
				E2BFallback:           e2b.Config{APIKey: "k-e2b-2"},
				Vercel:                vercel.Config{Token: "k-vc", Enabled: true, AccountSlug: "scan-drix"},
				Instabox: instabox.Config{
					APIKey:           "ibk_test",
					TemplateStaticID: "agent-browser",
					TemplateTestID:   "tmpl-ib-test-v1",
				},
				Sandscale: sandscale.Config{
					APIKey:           "nia_test",
					TemplateStaticID: "builtin:go",
					TemplateTestID:   pinnedDigest,
				},
			}
			p := sandbox.NewSandboxProvider(cfg)
			if _, ok := p.(*e2b.E2BProvider); !ok {
				t.Fatalf("expected stock templates to be rejected in %s leaving only *e2b.E2BProvider, got %T", envVal, p)
			}
		})

		t.Run("rejects_root_guest_and_mutable_tag_"+envVal, func(t *testing.T) {
			t.Setenv("APP_ENV", envVal)

			pIb := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
				ProviderType:          sandbox.ProviderType("instabox"),
				ProdFallbackProviders: []string{"instabox"},
				Instabox: instabox.Config{
					APIKey:     "ibk_test",
					TemplateID: "scandrix-ib-hardened-v1",
					GuestUser:  "root",
				},
			})
			if pIb.IsAvailable() {
				t.Fatalf("expected instabox with GuestUser=root rejected in %s", envVal)
			}

			pSc := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
				ProviderType:          sandbox.ProviderType("sandscale"),
				ProdFallbackProviders: []string{"sandscale"},
				Sandscale: sandscale.Config{
					APIKey:     "nia_test",
					TemplateID: "ghcr.io/scandrix/scandrix-sandbox:latest",
				},
			})
			if pSc.IsAvailable() {
				t.Fatalf("expected sandscale with :latest mutable tag rejected in %s", envVal)
			}
		})

		t.Run("allows_hardened_custom_templates_in_order_"+envVal, func(t *testing.T) {
			t.Setenv("APP_ENV", envVal)

			p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
				ProviderType:          sandbox.ProviderAuto,
				ProdFallbackProviders: []string{"e2b-fallback", "vercel", "instabox", "sandscale"},
				E2B:                   e2b.Config{APIKey: "k-e2b-1", TemplateID: "scandrix-primary-v1"},
				E2BFallback:           e2b.Config{APIKey: "k-e2b-2", TemplateStaticID: "scandrix-fb-static-v1", TemplateTestID: "scandrix-fb-test-v1"},
				Vercel: vercel.Config{
					Token:            "k-vc",
					Enabled:          true,
					ProjectID:        "prj_123",
					TeamID:           "team_123",
					SnapshotStaticID: "snap_staticHardened01",
					SnapshotTestID:   "snap_testHardened02",
				},
				Instabox: instabox.Config{
					APIKey:           "ibk_test",
					TemplateStaticID: "scandrix-ib-static-v1",
					TemplateTestID:   "scandrix-ib-test-v1",
					GuestUser:        "scandrix",
				},
				Sandscale: sandscale.Config{
					APIKey:           "nia_test",
					TemplateStaticID: pinnedDigest,
					TemplateTestID:   "tpl_sc_test_hardened_v1",
				},
			})
			fp, ok := p.(*failover.FailoverProvider)
			if !ok {
				t.Fatalf("expected *failover.FailoverProvider in %s, got %T", envVal, p)
			}
			want := []string{"e2b-primary", "e2b-fallback", "vercel", "instabox", "sandscale"}
			got := fp.SlotOrder()
			if len(got) != len(want) {
				t.Fatalf("slot order mismatch in %s: want %v got %v", envVal, want, got)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("slot[%d]: want %q got %q", i, want[i], got[i])
				}
			}
			e2bProvs := sandbox.ExtractAllE2BProviders(p)
			if len(e2bProvs) != 2 {
				t.Fatalf("expected 2 E2B canary providers in %s, got %d", envVal, len(e2bProvs))
			}
			probers := sandbox.ExtractFallbackCanaryProbers(p)
			if len(probers) != 3 || probers[0].ProviderName() != "vercel" || probers[1].ProviderName() != "instabox" || probers[2].ProviderName() != "sandscale" {
				t.Fatalf("expected vercel/instabox/sandscale canary probers in %s, got %+v", envVal, probers)
			}
		})

		t.Run("rejects_e2b_fallback_same_key_and_stock_vercel_runtime_"+envVal, func(t *testing.T) {
			t.Setenv("APP_ENV", envVal)

			p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
				ProviderType:          sandbox.ProviderAuto,
				ProdFallbackProviders: []string{"e2b-fallback", "vercel"},
				E2B:                   e2b.Config{APIKey: "k-same", TemplateID: "scandrix-primary-v1"},
				E2BFallback:           e2b.Config{APIKey: "k-same", TemplateID: "scandrix-fb-v1"},
				Vercel: vercel.Config{
					Token:      "k-vc",
					Enabled:    true,
					ProjectID:  "prj_123",
					TeamID:     "team_123",
					SnapshotID: "node22",
				},
			})
			if _, ok := p.(*e2b.E2BProvider); !ok {
				t.Fatalf("expected same-key e2b-fallback and stock node22 vercel rejected in %s, got %T", envVal, p)
			}
		})
	}
}
