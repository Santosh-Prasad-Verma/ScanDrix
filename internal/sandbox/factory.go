package sandbox

import (
	"context"
	"log/slog"
	"os"
	"strings"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/failover"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/sandbox/local"
	"github.com/scandrix/backend/internal/sandbox/null"
	"github.com/scandrix/backend/internal/sandbox/vercel"
)

func isLocalSandboxPermitted() bool {
	if contracts.IsProductionLikeEnv() {
		return false
	}
	candidates := []string{
		strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("ENVIRONMENT"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("SCANDRIX_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("GO_ENV"))),
	}
	hasDev := false
	for _, c := range candidates {
		if c == "development" || c == "dev" || c == "test" {
			hasDev = true
			break
		}
	}
	return hasDev && strings.EqualFold(strings.TrimSpace(os.Getenv("ALLOW_LOCAL_SANDBOX")), "true")
}

// FactoryConfig contains all configuration parameters required to instantiate the sandbox subsystem.
type FactoryConfig struct {
	ProviderType ProviderType
	E2B          e2b.Config
	E2BFallback  e2b.Config
	Vercel       vercel.Config
}

// NewSandboxProvider instantiates the appropriate ISandboxProvider based on configuration:
//   - Explicit "null"  -> NullSandboxProvider
//   - Explicit "local" -> LocalSandboxProvider only when ALLOW_LOCAL_SANDBOX=true in non-prod development
//   - Explicit provider name -> single targeted cloud provider ("e2b", "e2b-fallback", "vercel")
//   - "auto" (default) -> Ordered failover chain:
//     E2B Primary -> E2B Fallback -> Vercel Sandbox.
func NewSandboxProvider(cfg FactoryConfig) ISandboxProvider {
	normalized := ProviderType(strings.ToLower(strings.TrimSpace(string(cfg.ProviderType))))
	if normalized == "" {
		normalized = ProviderAuto
	}

	switch normalized {
	case ProviderNull:
		return null.NewNullSandboxProvider()
	case ProviderLocal:
		if isLocalSandboxPermitted() {
			slog.Warn("SANDBOX SECURITY WARNING: local host sh -c sandbox provider explicitly enabled via ALLOW_LOCAL_SANDBOX=true in development")
			return local.NewLocalSandboxProvider()
		}
		slog.Error("Refusing local host sandbox provider: requires ALLOW_LOCAL_SANDBOX=true in development environment")
		return null.NewUnavailableSandboxProvider("local host sandbox disabled without ALLOW_LOCAL_SANDBOX=true in development")
	case ProviderE2B:
		if strings.TrimSpace(cfg.E2B.APIKey) != "" {
			return e2b.NewE2BProvider(cfg.E2B)
		}
		slog.Error("Refusing E2B sandbox provider: E2B_API_KEY is not configured")
		return null.NewUnavailableSandboxProvider("E2B_API_KEY is not configured")
	case ProviderType("e2b-fallback"):
		if strings.TrimSpace(cfg.E2BFallback.APIKey) != "" {
			return e2b.NewE2BProvider(cfg.E2BFallback)
		}
		return null.NewUnavailableSandboxProvider("E2B_FALLBACK_API_KEY is not configured")
	case ProviderType("vercel"):
		p := vercel.NewProvider(cfg.Vercel)
		if p.IsAvailable() {
			return p
		}
		return null.NewUnavailableSandboxProvider("VERCEL_TOKEN and VERCEL_SANDBOX_ENABLED=true are required")
	case ProviderAuto:
		slots := buildOrderedSlots(cfg)
		if len(slots) == 1 && slots[0].Name == "e2b-primary" {
			return slots[0].Provider
		}
		if len(slots) > 0 {
			return failover.NewFailoverProvider(slots, failover.Options{})
		}
		if isLocalSandboxPermitted() {
			slog.Warn("SANDBOX SECURITY WARNING: no cloud sandbox credentials set; falling back to local host sh -c sandbox in development via ALLOW_LOCAL_SANDBOX=true")
			return local.NewLocalSandboxProvider()
		}
		slog.Error("No sandbox provider credentials configured; failing closed instead of executing untrusted commands on host")
		return null.NewUnavailableSandboxProvider("no sandbox API key configured (e2b, e2b-fallback, vercel); host shell fallback is disabled")
	default:
		slog.Warn("Unknown SANDBOX_PROVIDER, failing closed", "provider", cfg.ProviderType)
		return null.NewUnavailableSandboxProvider("unknown sandbox provider: " + string(cfg.ProviderType))
	}
}

func buildOrderedSlots(cfg FactoryConfig) []failover.ProviderSlot {
	var slots []failover.ProviderSlot

	// 1. E2B Primary
	if strings.TrimSpace(cfg.E2B.APIKey) != "" {
		slots = append(slots, failover.ProviderSlot{
			Name:     "e2b-primary",
			Provider: e2b.NewE2BProvider(cfg.E2B),
		})
	}

	// 2. E2B Fallback Sandbox
	if fbKey := strings.TrimSpace(cfg.E2BFallback.APIKey); fbKey != "" && fbKey != strings.TrimSpace(cfg.E2B.APIKey) {
		slots = append(slots, failover.ProviderSlot{
			Name:     "e2b-fallback",
			Provider: e2b.NewE2BProvider(cfg.E2BFallback),
		})
	}

	// Never auto-failover in production/staging to sandbox providers that lack
	// verified egress-firewall / metadata-block enforcement.
	if contracts.IsProductionLikeEnv() && !strings.EqualFold(strings.TrimSpace(os.Getenv("ALLOW_UNVERIFIED_SANDBOX_FAILOVER")), "true") {
		return slots
	}

	// 3. Vercel Sandbox
	vc := vercel.NewProvider(cfg.Vercel)
	if vc.IsAvailable() {
		slots = append(slots, failover.ProviderSlot{
			Name:     "vercel",
			Provider: vc,
		})
	}

	return slots
}

// NewSandboxProviderFromConfig initializes an ISandboxProvider directly from application configuration.
func NewSandboxProviderFromConfig(cfg *config.Config) ISandboxProvider {
	if cfg == nil {
		return null.NewUnavailableSandboxProvider("sandbox configuration missing")
	}
	return NewSandboxProvider(factoryConfigFromConfig(cfg))
}

func factoryConfigFromConfig(cfg *config.Config) FactoryConfig {
	e2bFallbackEndpoint := strings.TrimSpace(cfg.E2BFallbackEndpoint)
	if e2bFallbackEndpoint == "" {
		e2bFallbackEndpoint = strings.TrimSpace(cfg.E2BEndpoint)
	}

	return FactoryConfig{
		ProviderType: ProviderType(cfg.SandboxProvider),
		E2B: e2b.Config{
			APIKey:          cfg.E2BAPIKey,
			Domain:          cfg.E2BDomain,
			Endpoint:        cfg.E2BEndpoint,
			TemplateID:      cfg.E2BTemplateID,
			TemplateGraphID: cfg.E2BTemplateGraphID,
			ProxyHost:       cfg.E2BProxyHost,
			ProxyPort:       cfg.E2BProxyPort,
			ProxyPassword:   cfg.E2BProxyPassword,
			ProxyMethod:     cfg.E2BProxyMethod,
		},
		E2BFallback: e2b.Config{
			APIKey:          cfg.E2BFallbackAPIKey,
			Domain:          cfg.E2BDomain,
			Endpoint:        e2bFallbackEndpoint,
			TemplateID:      cfg.E2BTemplateID,
			TemplateGraphID: cfg.E2BTemplateGraphID,
			ProxyHost:       cfg.E2BProxyHost,
			ProxyPort:       cfg.E2BProxyPort,
			ProxyPassword:   cfg.E2BProxyPassword,
			ProxyMethod:     cfg.E2BProxyMethod,
		},
		Vercel: vercel.Config{
			Token:       cfg.VercelToken,
			Enabled:     cfg.VercelSandboxEnabled,
			AccountSlug: cfg.VercelAccountSlug,
			ProjectID:   cfg.VercelProjectID,
			TeamID:      cfg.VercelTeamID,
		},
	}
}

// NewSandboxLeaseManager creates an initialized lease manager adhering to ScanDrix architecture.
func NewSandboxLeaseManager(
	provider ISandboxProvider,
	repo lease.ISandboxLeaseRepository,
	cfg *config.Config,
) *lease.SandboxLeaseManager {
	return lease.NewSandboxLeaseManager(provider, repo, cfg)
}

// NewSandboxLeaseReaper creates an initialized lease reaper adhering to ScanDrix architecture.
func NewSandboxLeaseReaper(
	repo lease.ISandboxLeaseRepository,
	cfg *config.Config,
) *lease.SandboxLeaseReaper {
	return lease.NewSandboxLeaseReaper(repo, cfg)
}

// AttachLeaseReaperHooks attaches failover, single-provider, and persisted multi-provider
// cleanup hooks to a SandboxLeaseReaper so orphaned VMs across E2B and Vercel
// are cleanly terminated even after worker restarts.
func AttachLeaseReaperHooks(reaper *lease.SandboxLeaseReaper, provider ISandboxProvider) {
	if reaper == nil {
		return
	}

	register := func(d contracts.RemoteSandboxDestroyer) {
		if d != nil {
			reaper.RegisterProviderDestroyer(d.ProviderName(), d.DestroyExternal)
		}
	}

	if cfg := reaper.Config(); cfg != nil {
		fCfg := factoryConfigFromConfig(cfg)
		if strings.TrimSpace(fCfg.E2B.APIKey) != "" {
			register(e2b.NewE2BProvider(fCfg.E2B))
		}
		if fbKey := strings.TrimSpace(fCfg.E2BFallback.APIKey); fbKey != "" && fbKey != strings.TrimSpace(fCfg.E2B.APIKey) {
			register(e2b.NewE2BProvider(fCfg.E2BFallback))
		}
		if vc := vercel.NewProvider(fCfg.Vercel); vc.IsAvailable() {
			register(vc)
		}
	}

	if fp, ok := provider.(*failover.FailoverProvider); ok && fp != nil {
		for _, slot := range fp.SlotProviders() {
			if d, ok := slot.Provider.(contracts.RemoteSandboxDestroyer); ok {
				register(d)
			}
		}
		reaper.SetFallbackKillHook(func(ctx context.Context, sandboxID string) error {
			handled, err := fp.CleanupTrackedByID(ctx, sandboxID)
			if handled {
				return err
			}
			return nil
		})
		return
	}

	if d, ok := provider.(contracts.RemoteSandboxDestroyer); ok && d != nil {
		register(d)
		reaper.SetFallbackKillHook(func(ctx context.Context, sandboxID string) error {
			return d.DestroyExternal(ctx, sandboxID)
		})
	}
}

