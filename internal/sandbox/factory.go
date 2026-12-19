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
	"github.com/scandrix/backend/internal/sandbox/instabox"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/sandbox/local"
	"github.com/scandrix/backend/internal/sandbox/null"
	"github.com/scandrix/backend/internal/sandbox/sandscale"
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
	ProviderType          ProviderType
	ProdFallbackProviders []string
	E2B                   e2b.Config
	E2BFallback           e2b.Config
	Vercel                vercel.Config
	Instabox              instabox.Config
	Sandscale             sandscale.Config
}

func isProdFallbackAllowed(cfg FactoryConfig, name string) bool {
	target := strings.ToLower(strings.TrimSpace(name))
	for _, entry := range cfg.ProdFallbackProviders {
		if strings.ToLower(strings.TrimSpace(entry)) == target {
			return true
		}
	}
	return false
}

// NewSandboxProvider instantiates the appropriate ISandboxProvider based on configuration:
//   - Explicit "null"  -> NullSandboxProvider
//   - Explicit "local" -> LocalSandboxProvider only when ALLOW_LOCAL_SANDBOX=true in non-prod development
//   - Explicit provider name -> single targeted cloud provider ("e2b", "e2b-fallback", "vercel", "instabox", "sandscale")
//   - "auto" (default) -> Ordered failover chain:
//     E2B Primary -> E2B Fallback -> Vercel Sandbox -> InstaBox -> Sandscale.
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
		fbKey := strings.TrimSpace(cfg.E2BFallback.APIKey)
		if contracts.IsProductionLikeEnv() {
			if !isProdFallbackAllowed(cfg, "e2b-fallback") {
				slog.Error("Refusing e2b-fallback sandbox provider in production/staging without SANDBOX_PROD_FALLBACK_PROVIDERS allowlist")
				return null.NewUnavailableSandboxProvider("e2b-fallback sandbox provider requires SANDBOX_PROD_FALLBACK_PROVIDERS in production/staging")
			}
			if fbKey == "" || fbKey == strings.TrimSpace(cfg.E2B.APIKey) {
				slog.Error("Refusing e2b-fallback sandbox provider in production/staging: distinct E2B_FALLBACK_API_KEY required")
				return null.NewUnavailableSandboxProvider("e2b-fallback requires a distinct E2B_FALLBACK_API_KEY in production/staging")
			}
			p := e2b.NewE2BProvider(cfg.E2BFallback)
			if err := p.ValidateProductionConfig(); err != nil {
				slog.Error("Refusing e2b-fallback sandbox provider in production/staging: invalid hardened configuration", "error", err)
				return null.NewUnavailableSandboxProvider(err.Error())
			}
			return p
		}
		if fbKey != "" {
			return e2b.NewE2BProvider(cfg.E2BFallback)
		}
		return null.NewUnavailableSandboxProvider("E2B_FALLBACK_API_KEY is not configured")
	case ProviderType("vercel"):
		vcCfg := cfg.Vercel
		if contracts.IsProductionLikeEnv() {
			if !isProdFallbackAllowed(cfg, "vercel") {
				slog.Error("Refusing vercel sandbox provider in production/staging without SANDBOX_PROD_FALLBACK_PROVIDERS allowlist")
				return null.NewUnavailableSandboxProvider("vercel sandbox provider requires SANDBOX_PROD_FALLBACK_PROVIDERS in production/staging")
			}
			vcCfg.RequireHardenedRuntime = true
			p := vercel.NewProvider(vcCfg)
			if err := p.ValidateProductionConfig(); err != nil {
				slog.Error("Refusing vercel sandbox provider in production/staging: invalid hardened configuration", "error", err)
				return null.NewUnavailableSandboxProvider(err.Error())
			}
			return p
		}
		p := vercel.NewProvider(vcCfg)
		if p.IsAvailable() {
			return p
		}
		return null.NewUnavailableSandboxProvider("VERCEL_TOKEN and VERCEL_SANDBOX_ENABLED=true are required")
	case ProviderType("instabox"):
		ibCfg := cfg.Instabox
		if contracts.IsProductionLikeEnv() {
			if !isProdFallbackAllowed(cfg, "instabox") {
				slog.Error("Refusing instabox sandbox provider in production/staging without SANDBOX_PROD_FALLBACK_PROVIDERS allowlist")
				return null.NewUnavailableSandboxProvider("instabox sandbox provider requires SANDBOX_PROD_FALLBACK_PROVIDERS in production/staging")
			}
			ibCfg.RequireHardenedRuntime = true
			p := instabox.NewProvider(ibCfg)
			if err := p.ValidateProductionConfig(); err != nil {
				slog.Error("Refusing instabox sandbox provider in production/staging: invalid hardened configuration", "error", err)
				return null.NewUnavailableSandboxProvider(err.Error())
			}
			return p
		}
		p := instabox.NewProvider(ibCfg)
		if p.IsAvailable() {
			return p
		}
		return null.NewUnavailableSandboxProvider("INSTABOX_API_KEY is required")
	case ProviderType("sandscale"):
		scCfg := cfg.Sandscale
		if contracts.IsProductionLikeEnv() {
			if !isProdFallbackAllowed(cfg, "sandscale") {
				slog.Error("Refusing sandscale sandbox provider in production/staging without SANDBOX_PROD_FALLBACK_PROVIDERS allowlist")
				return null.NewUnavailableSandboxProvider("sandscale sandbox provider requires SANDBOX_PROD_FALLBACK_PROVIDERS in production/staging")
			}
			scCfg.RequireHardenedRuntime = true
			p := sandscale.NewProvider(scCfg)
			if err := p.ValidateProductionConfig(); err != nil {
				slog.Error("Refusing sandscale sandbox provider in production/staging: invalid hardened configuration", "error", err)
				return null.NewUnavailableSandboxProvider(err.Error())
			}
			return p
		}
		p := sandscale.NewProvider(scCfg)
		if p.IsAvailable() {
			return p
		}
		return null.NewUnavailableSandboxProvider("SANDSCALE_API_KEY is required")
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
		return null.NewUnavailableSandboxProvider("no sandbox API key configured (e2b); host shell fallback is disabled")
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

	// In production/staging, enable fallback providers (e2b-fallback, vercel, instabox, sandscale)
	// ONLY when explicitly listed in SANDBOX_PROD_FALLBACK_PROVIDERS AND backed by custom
	// non-stock hardened templates/snapshots with runtime hardening enforced.
	if contracts.IsProductionLikeEnv() {
		if isProdFallbackAllowed(cfg, "e2b-fallback") {
			fbKey := strings.TrimSpace(cfg.E2BFallback.APIKey)
			if fbKey == "" || fbKey == strings.TrimSpace(cfg.E2B.APIKey) {
				slog.Error("Skipping e2b-fallback production fallback: distinct E2B_FALLBACK_API_KEY required")
			} else {
				fb := e2b.NewE2BProvider(cfg.E2BFallback)
				if err := fb.ValidateProductionConfig(); err != nil {
					slog.Error("Skipping e2b-fallback production fallback: hardened config invalid", "error", err)
				} else {
					slots = append(slots, failover.ProviderSlot{
						Name:     "e2b-fallback",
						Provider: fb,
					})
				}
			}
		}
		if isProdFallbackAllowed(cfg, "vercel") {
			vcCfg := cfg.Vercel
			vcCfg.RequireHardenedRuntime = true
			vc := vercel.NewProvider(vcCfg)
			if err := vc.ValidateProductionConfig(); err != nil {
				slog.Error("Skipping vercel production fallback: hardened config invalid", "error", err)
			} else {
				slots = append(slots, failover.ProviderSlot{
					Name:     "vercel",
					Provider: vc,
				})
			}
		}
		if isProdFallbackAllowed(cfg, "instabox") {
			ibCfg := cfg.Instabox
			ibCfg.RequireHardenedRuntime = true
			ib := instabox.NewProvider(ibCfg)
			if err := ib.ValidateProductionConfig(); err != nil {
				slog.Error("Skipping instabox production fallback: hardened config invalid", "error", err)
			} else {
				slots = append(slots, failover.ProviderSlot{
					Name:     "instabox",
					Provider: ib,
				})
			}
		}
		if isProdFallbackAllowed(cfg, "sandscale") {
			scCfg := cfg.Sandscale
			scCfg.RequireHardenedRuntime = true
			sc := sandscale.NewProvider(scCfg)
			if err := sc.ValidateProductionConfig(); err != nil {
				slog.Error("Skipping sandscale production fallback: hardened config invalid", "error", err)
			} else {
				slots = append(slots, failover.ProviderSlot{
					Name:     "sandscale",
					Provider: sc,
				})
			}
		}
		return slots
	}

	// 2. E2B Fallback Sandbox (non-prod development only)
	if fbKey := strings.TrimSpace(cfg.E2BFallback.APIKey); fbKey != "" && fbKey != strings.TrimSpace(cfg.E2B.APIKey) {
		slots = append(slots, failover.ProviderSlot{
			Name:     "e2b-fallback",
			Provider: e2b.NewE2BProvider(cfg.E2BFallback),
		})
	}

	// 3. Vercel Sandbox
	vc := vercel.NewProvider(cfg.Vercel)
	if vc.IsAvailable() {
		slots = append(slots, failover.ProviderSlot{
			Name:     "vercel",
			Provider: vc,
		})
	}

	// 4. InstaBox Fallback (non-prod development only)
	ib := instabox.NewProvider(cfg.Instabox)
	if ib.IsAvailable() {
		slots = append(slots, failover.ProviderSlot{
			Name:     "instabox",
			Provider: ib,
		})
	}

	// 5. Sandscale Fallback (non-prod development only)
	sc := sandscale.NewProvider(cfg.Sandscale)
	if sc.IsAvailable() {
		slots = append(slots, failover.ProviderSlot{
			Name:     "sandscale",
			Provider: sc,
		})
	}

	return slots
}

// NewSandboxProviderFromConfig initializes an ISandboxProvider directly from application configuration.
func NewSandboxProviderFromConfig(cfg *config.Config) ISandboxProvider {
	return NewSandboxProviderFromConfigWithKillSwitch(cfg, nil)
}

// NewSandboxProviderFromConfigWithKillSwitch initializes an ISandboxProvider with a shared P0-04 KillSwitchController.
func NewSandboxProviderFromConfigWithKillSwitch(cfg *config.Config, ks *e2b.KillSwitchController) ISandboxProvider {
	if cfg == nil {
		return null.NewUnavailableSandboxProvider("sandbox configuration missing")
	}
	fCfg := factoryConfigFromConfig(cfg)
	if ks != nil {
		fCfg.E2B.KillSwitch = ks
		fCfg.E2BFallback.KillSwitch = ks
		fCfg.Vercel.KillSwitch = ks
		fCfg.Instabox.KillSwitch = ks
		fCfg.Sandscale.KillSwitch = ks
	}
	return NewSandboxProvider(fCfg)
}

// ExtractE2BProvider unwraps the active primary *e2b.E2BProvider from provider (direct or failover slot).
func ExtractE2BProvider(provider ISandboxProvider) *e2b.E2BProvider {
	if p, ok := provider.(*e2b.E2BProvider); ok {
		return p
	}
	if fp, ok := provider.(*failover.FailoverProvider); ok && fp != nil {
		for _, slot := range fp.SlotProviders() {
			if p, ok := slot.Provider.(*e2b.E2BProvider); ok {
				return p
			}
		}
	}
	return nil
}

// ExtractAllE2BProviders returns every active *e2b.E2BProvider slot (e2b-primary and e2b-fallback).
func ExtractAllE2BProviders(provider ISandboxProvider) []*e2b.E2BProvider {
	if p, ok := provider.(*e2b.E2BProvider); ok && p != nil {
		return []*e2b.E2BProvider{p}
	}
	var out []*e2b.E2BProvider
	if fp, ok := provider.(*failover.FailoverProvider); ok && fp != nil {
		for _, slot := range fp.SlotProviders() {
			if p, ok := slot.Provider.(*e2b.E2BProvider); ok && p != nil {
				out = append(out, p)
			}
		}
	}
	return out
}

// ExtractFallbackCanaryProbers returns active non-E2B TemplateCanaryProber instances
// (such as hardened Vercel, InstaBox, and Sandscale fallbacks) from a direct or failover provider.
func ExtractFallbackCanaryProbers(provider ISandboxProvider) []contracts.TemplateCanaryProber {
	if provider == nil {
		return nil
	}
	var out []contracts.TemplateCanaryProber
	if p, ok := provider.(contracts.TemplateCanaryProber); ok && p != nil && p.IsAvailable() {
		return []contracts.TemplateCanaryProber{p}
	}
	if fp, ok := provider.(*failover.FailoverProvider); ok && fp != nil {
		for _, slot := range fp.SlotProviders() {
			if p, ok := slot.Provider.(contracts.TemplateCanaryProber); ok && p != nil && p.IsAvailable() {
				out = append(out, p)
			}
		}
	}
	return out
}

func factoryConfigFromConfig(cfg *config.Config) FactoryConfig {
	e2bFallbackEndpoint := strings.TrimSpace(cfg.E2BFallbackEndpoint)
	if e2bFallbackEndpoint == "" {
		e2bFallbackEndpoint = strings.TrimSpace(cfg.E2BEndpoint)
	}

	return FactoryConfig{
		ProviderType:          ProviderType(cfg.SandboxProvider),
		ProdFallbackProviders: append([]string(nil), cfg.SandboxProdFallbackProviders...),
		E2B: e2b.Config{
			APIKey:           cfg.E2BAPIKey,
			Domain:           cfg.E2BDomain,
			Endpoint:         cfg.E2BEndpoint,
			Environment:      string(cfg.Environment),
			TemplateID:       cfg.E2BTemplateID,
			TemplateStaticID: cfg.E2BTemplateStaticID,
			TemplateTestID:   cfg.E2BTemplateTestID,
			TemplateGraphID:  cfg.E2BTemplateGraphID,
			ProxyHost:        cfg.E2BProxyHost,
			ProxyPort:        cfg.E2BProxyPort,
			ProxyPassword:    cfg.E2BProxyPassword,
			ProxyMethod:      cfg.E2BProxyMethod,
		},
		E2BFallback: e2b.Config{
			APIKey:           cfg.E2BFallbackAPIKey,
			Domain:           cfg.E2BDomain,
			Endpoint:         e2bFallbackEndpoint,
			Environment:      string(cfg.Environment),
			TemplateID:       firstNonEmptyString(cfg.E2BFallbackTemplateID, cfg.E2BTemplateID),
			TemplateStaticID: firstNonEmptyString(cfg.E2BFallbackTemplateStaticID, cfg.E2BTemplateStaticID),
			TemplateTestID:   firstNonEmptyString(cfg.E2BFallbackTemplateTestID, cfg.E2BTemplateTestID),
			TemplateGraphID:  firstNonEmptyString(cfg.E2BFallbackTemplateGraphID, cfg.E2BTemplateGraphID),
			ProxyHost:        cfg.E2BProxyHost,
			ProxyPort:        cfg.E2BProxyPort,
			ProxyPassword:    cfg.E2BProxyPassword,
			ProxyMethod:      cfg.E2BProxyMethod,
		},
		Vercel: vercel.Config{
			Token:                  cfg.VercelToken,
			Enabled:                cfg.VercelSandboxEnabled,
			AccountSlug:            cfg.VercelAccountSlug,
			ProjectID:              cfg.VercelProjectID,
			TeamID:                 cfg.VercelTeamID,
			Environment:            string(cfg.Environment),
			SnapshotID:             firstNonEmptyString(cfg.VercelSnapshotID, os.Getenv("VERCEL_SANDBOX_SNAPSHOT_ID")),
			SnapshotStaticID:       firstNonEmptyString(cfg.VercelSnapshotStaticID, os.Getenv("VERCEL_SANDBOX_SNAPSHOT_STATIC_ID")),
			SnapshotTestID:         firstNonEmptyString(cfg.VercelSnapshotTestID, os.Getenv("VERCEL_SANDBOX_SNAPSHOT_TEST_ID")),
			SnapshotGraphID:        firstNonEmptyString(cfg.VercelSnapshotGraphID, os.Getenv("VERCEL_SANDBOX_SNAPSHOT_GRAPH_ID")),
			VCPUs:                  cfg.VercelSandboxVCPUs,
			RequireHardenedRuntime: contracts.IsProductionLikeEnv(),
		},
		Instabox: instabox.Config{
			BaseURL:                firstNonEmptyString(cfg.InstaboxAPIURL, os.Getenv("INSTABOX_API_URL")),
			APIKey:                 firstNonEmptyString(cfg.InstaboxAPIKey, os.Getenv("INSTABOX_API_KEY")),
			Environment:            string(cfg.Environment),
			TemplateID:             firstNonEmptyString(cfg.InstaboxTemplateID, os.Getenv("INSTABOX_TEMPLATE_ID")),
			TemplateStaticID:       firstNonEmptyString(cfg.InstaboxTemplateStaticID, os.Getenv("INSTABOX_TEMPLATE_STATIC_ID")),
			TemplateTestID:         firstNonEmptyString(cfg.InstaboxTemplateTestID, os.Getenv("INSTABOX_TEMPLATE_TEST_ID")),
			TemplateGraphID:        firstNonEmptyString(cfg.InstaboxTemplateGraphID, os.Getenv("INSTABOX_TEMPLATE_GRAPH_ID")),
			GuestUser:              firstNonEmptyString(cfg.InstaboxGuestUser, os.Getenv("INSTABOX_GUEST_USER")),
			VCPUs:                  cfg.InstaboxVCPUs,
			MemMiB:                 cfg.InstaboxMemMiB,
			RequireHardenedRuntime: contracts.IsProductionLikeEnv(),
		},
		Sandscale: sandscale.Config{
			BaseURL:                firstNonEmptyString(cfg.SandscaleAPIURL, os.Getenv("SANDSCALE_API_URL")),
			APIKey:                 firstNonEmptyString(cfg.SandscaleAPIKey, os.Getenv("SANDSCALE_API_KEY")),
			Environment:            string(cfg.Environment),
			TemplateID:             firstNonEmptyString(cfg.SandscaleTemplateID, os.Getenv("SANDSCALE_TEMPLATE_ID")),
			TemplateStaticID:       firstNonEmptyString(cfg.SandscaleTemplateStaticID, os.Getenv("SANDSCALE_TEMPLATE_STATIC_ID")),
			TemplateTestID:         firstNonEmptyString(cfg.SandscaleTemplateTestID, os.Getenv("SANDSCALE_TEMPLATE_TEST_ID")),
			TemplateGraphID:        firstNonEmptyString(cfg.SandscaleTemplateGraphID, os.Getenv("SANDSCALE_TEMPLATE_GRAPH_ID")),
			CPUCount:               cfg.SandscaleCPUCount,
			MemMB:                  cfg.SandscaleMemMB,
			DiskMB:                 cfg.SandscaleDiskMB,
			EnvironmentID:          firstNonEmptyString(cfg.SandscaleEnvironmentID, os.Getenv("SANDSCALE_ENVIRONMENT_ID")),
			RequireHardenedRuntime: contracts.IsProductionLikeEnv(),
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
// cleanup hooks to a SandboxLeaseReaper so orphaned VMs across E2B, Vercel, InstaBox, and Sandscale
// are cleanly terminated even after worker restarts.
func AttachLeaseReaperHooks(reaper *lease.SandboxLeaseReaper, provider ISandboxProvider) {
	if reaper == nil {
		return
	}

	register := func(d contracts.RemoteSandboxDestroyer) {
		if d != nil {
			reaper.RegisterProviderDestroyer(d.ProviderName(), d.DestroyExternal)
			if l, ok := d.(contracts.RemoteSandboxLister); ok && l != nil {
				reaper.RegisterProviderLister(l)
			}
		}
	}

	if cfg := reaper.Config(); cfg != nil {
		fCfg := factoryConfigFromConfig(cfg)
		if strings.TrimSpace(fCfg.E2B.APIKey) != "" {
			register(e2b.NewE2BProvider(fCfg.E2B))
		} else if fbKey := strings.TrimSpace(fCfg.E2BFallback.APIKey); fbKey != "" {
			register(e2b.NewE2BProvider(fCfg.E2BFallback))
		}
		if vc := vercel.NewProvider(fCfg.Vercel); vc.IsAvailable() {
			register(vc)
		}
		if ib := instabox.NewProvider(fCfg.Instabox); ib.IsAvailable() {
			register(ib)
		}
		if sc := sandscale.NewProvider(fCfg.Sandscale); sc.IsAvailable() {
			register(sc)
		}
	}

	if fp, ok := provider.(*failover.FailoverProvider); ok && fp != nil {
		for _, slot := range fp.SlotProviders() {
			if d, ok := slot.Provider.(contracts.RemoteSandboxDestroyer); ok {
				register(d)
			} else if l, ok := slot.Provider.(contracts.RemoteSandboxLister); ok {
				reaper.RegisterProviderLister(l)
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

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
