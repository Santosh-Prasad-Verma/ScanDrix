package sandbox

import (
	"log/slog"
	"os"
	"strings"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/sandbox/local"
	"github.com/scandrix/backend/internal/sandbox/null"
)

func isLocalSandboxPermitted() bool {
	candidates := []string{
		strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("ENVIRONMENT"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("SCANDRIX_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("GO_ENV"))),
	}
	hasDev := false
	for _, c := range candidates {
		if c == "production" || c == "prod" || c == "staging" || c == "stage" {
			return false
		}
		if c == "development" || c == "dev" || c == "test" {
			hasDev = true
		}
	}
	return hasDev && strings.EqualFold(strings.TrimSpace(os.Getenv("ALLOW_LOCAL_SANDBOX")), "true")
}

// FactoryConfig contains all configuration parameters required to instantiate the sandbox subsystem.
type FactoryConfig struct {
	ProviderType ProviderType
	E2B          e2b.Config
}

// NewSandboxProvider instantiates the appropriate ISandboxProvider based on configuration:
// - Explicit "null"  -> NullSandboxProvider (in-memory test double)
// - Explicit "local" -> LocalSandboxProvider only when ALLOW_LOCAL_SANDBOX=true in non-prod development
// - Explicit "e2b"   -> E2BProvider when E2B_API_KEY is set, otherwise fails closed
// - "auto" (default) -> E2B if E2B_API_KEY is set; fails closed rather than host sh -c execution unless ALLOW_LOCAL_SANDBOX=true in development.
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
	case ProviderAuto:
		fallthrough
	default:
		if strings.TrimSpace(cfg.E2B.APIKey) != "" {
			return e2b.NewE2BProvider(cfg.E2B)
		}
		if isLocalSandboxPermitted() {
			slog.Warn("SANDBOX SECURITY WARNING: E2B_API_KEY unset; falling back to local host sh -c sandbox in development via ALLOW_LOCAL_SANDBOX=true")
			return local.NewLocalSandboxProvider()
		}
		slog.Error("E2B_API_KEY is not configured; failing closed instead of executing untrusted commands on host")
		return null.NewUnavailableSandboxProvider("E2B_API_KEY is not configured; host shell fallback is disabled")
	}
}

// NewSandboxProviderFromConfig initializes an ISandboxProvider directly from application configuration.
func NewSandboxProviderFromConfig(cfg *config.Config) ISandboxProvider {
	if cfg == nil {
		return null.NewUnavailableSandboxProvider("sandbox configuration missing")
	}
	fCfg := FactoryConfig{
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
	}
	return NewSandboxProvider(fCfg)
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

