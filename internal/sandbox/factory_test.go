package sandbox_test

import (
	"context"
	"errors"
	"testing"

	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/local"
	"github.com/scandrix/backend/internal/sandbox/null"
	"github.com/scandrix/backend/pkg/models"
)

func TestNewSandboxProvider(t *testing.T) {
	// 1. Explicit Null provider
	pNull := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderNull,
	})
	if _, ok := pNull.(*null.NullSandboxProvider); !ok {
		t.Fatalf("expected *null.NullSandboxProvider, got %T", pNull)
	}

	// 2. Explicit Local provider (only when explicitly permitted in development)
	t.Run("explicit local with opt-in", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		t.Setenv("ENVIRONMENT", "")
		t.Setenv("SCANDRIX_ENV", "")
		t.Setenv("ALLOW_LOCAL_SANDBOX", "true")
		pLocal := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
			ProviderType: sandbox.ProviderLocal,
		})
		if _, ok := pLocal.(*local.LocalSandboxProvider); !ok {
			t.Fatalf("expected *local.LocalSandboxProvider, got %T", pLocal)
		}
	})

	// 3. Explicit E2B provider with API key
	pE2B := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderE2B,
		E2B: e2b.Config{
			APIKey: "e2b_test_key",
		},
	})
	if _, ok := pE2B.(*e2b.E2BProvider); !ok {
		t.Fatalf("expected *e2b.E2BProvider, got %T", pE2B)
	}

	// 4. Auto mode with API key -> prefers E2B
	pAutoWithKey := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderAuto,
		E2B: e2b.Config{
			APIKey: "e2b_test_key",
		},
	})
	if _, ok := pAutoWithKey.(*e2b.E2BProvider); !ok {
		t.Fatalf("expected *e2b.E2BProvider for auto with key, got %T", pAutoWithKey)
	}

	// 5. Auto mode without API key fails closed instead of host shell execution
	t.Setenv("ALLOW_LOCAL_SANDBOX", "")
	pAutoNoKey := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: sandbox.ProviderAuto,
		E2B: e2b.Config{
			APIKey: "",
		},
	})
	if _, ok := pAutoNoKey.(*null.UnavailableSandboxProvider); !ok {
		t.Fatalf("expected *null.UnavailableSandboxProvider for auto without key, got %T", pAutoNoKey)
	}

	// 6. Empty provider string defaults to Auto and fails closed when E2B_API_KEY is unset
	pEmpty := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
		ProviderType: "",
	})
	if _, ok := pEmpty.(*null.UnavailableSandboxProvider); !ok {
		t.Fatalf("expected *null.UnavailableSandboxProvider for empty provider type without key, got %T", pEmpty)
	}

	// 7. Factory helpers for LeaseManager and LeaseReaper
	mgr := sandbox.NewSandboxLeaseManager(pNull, nil, nil)
	if mgr == nil {
		t.Fatal("expected non-nil SandboxLeaseManager")
	}

	reaper := sandbox.NewSandboxLeaseReaper(nil, nil)
	if reaper == nil {
		t.Fatal("expected non-nil SandboxLeaseReaper")
	}
}

func TestSandboxFactoryFailClosed(t *testing.T) {
	ctx := context.Background()
	params := contracts.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "main",
		Platform: models.ProviderGitHub,
	}

	t.Run("auto without E2B key refuses host shell fallback", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		t.Setenv("ENVIRONMENT", "")
		t.Setenv("SCANDRIX_ENV", "")
		t.Setenv("ALLOW_LOCAL_SANDBOX", "")

		p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
			ProviderType: sandbox.ProviderAuto,
			E2B:          e2b.Config{APIKey: ""},
		})
		if _, isLocal := p.(*local.LocalSandboxProvider); isLocal {
			t.Fatal("ProviderAuto without E2B_API_KEY must NEVER fall back to *local.LocalSandboxProvider")
		}
		if p.IsAvailable() {
			t.Fatal("unavailable provider must report IsAvailable() == false")
		}
		_, err := p.CreateSandboxWithRepo(ctx, params)
		if !errors.Is(err, sandbox.ErrSandboxUnavailable) {
			t.Fatalf("expected ErrSandboxUnavailable, got %v", err)
		}
	})

	t.Run("auto without E2B key even in default unset env refuses host shell fallback", func(t *testing.T) {
		t.Setenv("APP_ENV", "")
		t.Setenv("ENVIRONMENT", "")
		t.Setenv("SCANDRIX_ENV", "")
		t.Setenv("ALLOW_LOCAL_SANDBOX", "")

		p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
			ProviderType: sandbox.ProviderAuto,
		})
		if _, isLocal := p.(*local.LocalSandboxProvider); isLocal {
			t.Fatal("ProviderAuto without ALLOW_LOCAL_SANDBOX=true must NOT return *local.LocalSandboxProvider")
		}
		if p.IsAvailable() {
			t.Fatal("expected IsAvailable() == false")
		}
		_, err := p.CreateSandboxWithRepo(ctx, params)
		if !errors.Is(err, sandbox.ErrSandboxUnavailable) {
			t.Fatalf("expected ErrSandboxUnavailable, got %v", err)
		}
	})

	t.Run("local provider blocked in production even if ALLOW_LOCAL_SANDBOX=true", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("ALLOW_LOCAL_SANDBOX", "true")

		p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
			ProviderType: sandbox.ProviderLocal,
		})
		if _, isLocal := p.(*local.LocalSandboxProvider); isLocal {
			t.Fatal("ENVIRONMENT=production must block *local.LocalSandboxProvider even when ALLOW_LOCAL_SANDBOX=true")
		}
		_, err := p.CreateSandboxWithRepo(ctx, params)
		if !errors.Is(err, sandbox.ErrSandboxUnavailable) {
			t.Fatalf("expected ErrSandboxUnavailable, got %v", err)
		}
	})

	t.Run("e2b provider without API key fails closed", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
			ProviderType: sandbox.ProviderE2B,
		})
		if p.IsAvailable() {
			t.Fatal("e2b provider without key must report IsAvailable() == false")
		}
		_, err := p.CreateSandboxWithRepo(ctx, params)
		if !errors.Is(err, sandbox.ErrSandboxUnavailable) {
			t.Fatalf("expected ErrSandboxUnavailable, got %v", err)
		}
	})

	t.Run("explicit local provider allowed only in development with ALLOW_LOCAL_SANDBOX=true", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		t.Setenv("ENVIRONMENT", "")
		t.Setenv("SCANDRIX_ENV", "")
		t.Setenv("ALLOW_LOCAL_SANDBOX", "true")

		p := sandbox.NewSandboxProvider(sandbox.FactoryConfig{
			ProviderType: sandbox.ProviderLocal,
		})
		if _, ok := p.(*local.LocalSandboxProvider); !ok {
			t.Fatalf("expected *local.LocalSandboxProvider when explicitly permitted in dev, got %T", p)
		}
	})
}

