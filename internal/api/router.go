package api

import (
	"context"

	"encoding/json"

	"log/slog"
	"net/http"
	"os"

	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/scandrix/backend/internal/api/controllers"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"

	corehealth "github.com/scandrix/backend/internal/core/health"

	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/enterprise/scim"

	"github.com/scandrix/backend/internal/integrations/zoho"
	"github.com/scandrix/backend/internal/llm"

	"github.com/scandrix/backend/internal/queue/failover"

	"github.com/scandrix/backend/internal/review"

	"github.com/scandrix/backend/internal/rules"

	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"

	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/internal/telemetry"
	"github.com/scandrix/backend/internal/try"

	cmcontracts "github.com/scandrix/backend/internal/platform/domain/contracts"

	platformgithub "github.com/scandrix/backend/internal/platform/github"

	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// 1. ROUTER CONFIGURATION & DEPENDENCY INJECTION (Server options & service bindings)
// ═══════════════════════════════════════════════════════════════

// RouterConfig holds dependency references required to wire up the API server.
type RouterConfig struct {
	Repo             *database.Repository
	AuthService      *auth.Authenticator
	Orchestrator     *review.Orchestrator
	StreamHub        *review.StreamHub
	Evaluator        *rules.Evaluator
	PublicTryService *try.PublicReviewService
	SCIMService      *scim.SCIMService
	OAuthService     *oauth.OAuthService
	Mailer           mailer.EmailSender
	BillingService   *razorpay.BillingService
	BudgetLimiter    *llm.TokenBudgetLimiter
	CacheClient      *cache.Client
	RateLimiter      limiter.RateLimiter
	TierRateLimiter  *scandrixMiddleware.TierAwareRateLimiter
	AppBaseURL       string
	Environment      string
	JWTSecret        string
	HelpdeskService  *auth.HelpdeskTokenService
	LicenseManager   *license.LicenseManager
	AvatarStorage    controllers.AvatarObjectStore
	AvatarBucket     string
	MediaStorage     storage.RawMediaStorage

	// SCMProviders holds one code-management adapter per provider, used to read
	// live pull request diffs. Adapters are stateless: credentials travel per
	// request, so a single instance serves every workspace. A provider absent from
	// the map is reported as unavailable rather than being served an empty file
	// list.
	SCMProviders    map[models.SCMProvider]cmcontracts.ICodeManagementService
	SandboxProvider sandboxContracts.ISandboxProvider

	// GitHub App installation & user-authorization handshake credentials
	GitHubTokenRotator    *platformgithub.AppTokenRotator
	GitHubAppClientID     string
	GitHubAppClientSecret string
	WebhookPublicURL      string

	licenseResolver *license.Resolver

	// Registration anti-abuse & verification controls
	RequireEmailVerification bool
	BlockedEmailDomains      []string
	TurnstileSecretKey       string
	IPInspector              controllers.SignupIPInspector
	ZohoDeskClient           *zoho.DeskClient

	// Webhook secrets for Git SCM and Billing ingestion
	GitHubWebhookSecret        string
	GitLabWebhookSecret        string
	BitbucketWebhookSecret     string
	AzureDevOpsWebhookSecret   string
	ForgejoWebhookSecret       string
	CodeManagementSecret       string
	CodeManagementWebhookToken string
	BillingWebhookSecret       string
	JiraWebhookSecret          string
	LinearWebhookSecret        string
	SlackSigningSecret         string
	TeamsWebhookSecret         string

	// Cloudflare Workflow & Upstash QStash callback configuration (ARCH-001)
	// when cmd/api handles webhooks.<domain> directly.
	QueueRouter                      *failover.Router
	CloudflareWorkflowCallbackSecret string
	QStashCurrentSigningKey          string
	QStashNextSigningKey             string
	QStashCallbackURL                string
	WorkerQStashDispatchURL          string

	// Optional callback for subsystems (e.g., background deep scans) to register graceful shutdown drain hooks.
	RegisterShutdown func(func(context.Context) error)
}

// entitlementResolver memoizes the single resolver shared by the license
// controller, the feature gates and the capabilities endpoint, so no two
// consumers can disagree about what a workspace is entitled to.
func (c *RouterConfig) EntitlementResolver() *license.Resolver {
	if c.licenseResolver == nil {
		c.licenseResolver = license.NewResolver(c.LicenseManager, c.licenseStore(), c.seatCounter())
	}
	return c.licenseResolver
}

// seatCounter adapts the repository to the license package seat counter.
func (c *RouterConfig) seatCounter() license.SeatCounter {
	if c.Repo == nil {
		return nil
	}
	return c.Repo
}

// licenseStore adapts the billing repository to the license package store.
func (c *RouterConfig) licenseStore() license.Store {
	if c.Repo == nil {
		return nil
	}
	return billingLicenseStore{repo: c.Repo}
}

type billingLicenseStore struct {
	repo *database.Repository
}

func (s billingLicenseStore) GetActiveLicense(ctx context.Context, wsID uuid.UUID) (*license.StoredLicense, error) {
	lic, err := s.repo.GetActiveLicense(ctx, wsID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if lic != nil && license.NormalizeTier(license.LicenseTier(lic.PlanTier)) != license.TierCommunity {
		return &license.StoredLicense{
			Tier:       lic.PlanTier,
			Features:   lic.FeaturesEnabled,
			MaxSeats:   lic.TotalSeats,
			CustomerNm: lic.OrganizationName,
			ExpiresAt:  lic.ExpiresAt,
		}, nil
	}
	// Check active 14-day workspace trial: unlocks TEAM features (without Enterprise-only SSO/SCIM/Audit/AirGapped).
	if trial, tErr := s.repo.GetWorkspaceTrialState(ctx, wsID); tErr == nil && trial != nil && trial.Valid && trial.SubscriptionStatus == "trial" {
		trialEnd, pErr := time.Parse(time.RFC3339, strings.TrimSpace(trial.TrialEnd))
		if pErr != nil || trialEnd.IsZero() {
			trialEnd = now.Add(24 * time.Hour)
		}
		return &license.StoredLicense{
			Tier:       string(license.TierTeam),
			Features:   license.TrialTeamFeatures(),
			MaxSeats:   0,
			MaxRepos:   0,
			ExpiresAt:  trialEnd,
			CustomerNm: "Trial Workspace",
			IsTrial:    true,
		}, nil
	}
	if lic == nil {
		return nil, nil
	}
	return &license.StoredLicense{
		Tier:       lic.PlanTier,
		Features:   lic.FeaturesEnabled,
		MaxSeats:   lic.TotalSeats,
		CustomerNm: lic.OrganizationName,
		ExpiresAt:  lic.ExpiresAt,
	}, nil
}

// ═══════════════════════════════════════════════════════════════
// 2. MASTER ROUTER BUILDER (Chi router initialization & pipeline assembly)
// ═══════════════════════════════════════════════════════════════

// BuildRouter constructs the master Chi HTTP router mounting all domain controllers.
func metricsAuthMiddleware() func(http.Handler) http.Handler {
	return scandrixMiddleware.MetricsAuth()
}

func BuildRouter(cfg RouterConfig) chi.Router {
	r := chi.NewRouter()

	// ═══════════════════════════════════════════════════════════════
	// 3. GLOBAL MIDDLEWARE PIPELINE (CORS, RateLimiting, CSRF, Metrics & Security)
	// ═══════════════════════════════════════════════════════════════

	// Base Middlewares (Order: Recoverer -> RequestID -> RequestBodyLimit -> SecurityHeaders -> CORS -> RateLimit -> CSRF -> Metrics -> Logger -> Timeout)
	r.Use(middleware.Recoverer)
	r.Use(middleware.RequestID)
	r.Use(scandrixMiddleware.Tracing(nil))
	r.Use(scandrixMiddleware.RequestBodyLimit(10 * 1024 * 1024))
	r.Use(scandrixMiddleware.SecurityHeaders)
	corsCfg := scandrixMiddleware.DefaultCORSConfig()
	r.Use(scandrixMiddleware.CORS(corsCfg))

	// Rate limiting.
	//
	// Where a shared store is available, limiting is distributed (Redis token
	// bucket with a Lua script). Where it is not, the behaviour depends on the
	// environment, because the alternative is not "no limiting" but *weaker*
	// limiting (AUDIT_REMEDIATION.md F-29/F-32):
	//
	//   - development/test: a per-process bucket is genuinely correct, since
	//     there is one process. It is still used.
	//   - production/staging: a per-process bucket would multiply the effective
	//     limit by the replica count, so a single client could send N times the
	//     intended request volume, and a brute-force or lockout budget would be
	//     N times larger than intended. Requests are therefore denied outright
	//     rather than silently limited less.
	//
	// The Redis limiter is also put into fail-closed mode outside development, so
	// an outage does not silently swap the shared bucket for a local one.
	rateLimiter := cfg.RateLimiter
	if rateLimiter == nil {
		if cfg.CacheClient != nil {
			redisLimiter := limiter.NewRedisTokenBucketLimiter(cfg.CacheClient.Raw(), limiter.RateLimitConfig{
				Capacity:         200,
				RefillRatePerSec: 100,
			})
			if limiter.DistributedRequired() {
				redisLimiter.SetFailClosed(true)
			}
			rateLimiter = redisLimiter
		} else if limiter.DistributedRequired() {
			slog.Error("no shared cache client configured; refusing requests because " +
				"per-process rate limiting would multiply the effective limit by the replica count")
			rateLimiter = limiter.NewUnavailableLimiter(
				"no distributed rate-limit store configured")
		} else {
			rateLimiter = limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
				Capacity:         200,
				RefillRatePerSec: 100,
			})
		}
	}
	r.Use(scandrixMiddleware.RateLimit(rateLimiter))

	tierLimiter := cfg.TierRateLimiter
	if tierLimiter == nil {
		if cfg.CacheClient != nil {
			tierLimiter = scandrixMiddleware.NewTierAwareRateLimiterWithRedis(cfg.CacheClient.Raw())
		} else {
			tierLimiter = scandrixMiddleware.NewTierAwareRateLimiter()
		}
	}

	r.Use(scandrixMiddleware.CSRFProtection(corsCfg.AllowedOrigins))
	r.Use(telemetry.MeasureHTTP)
	r.Use(scandrixMiddleware.Compress(5))
	r.Use(middleware.Logger)
	// Skip the 60s request timeout on Server-Sent Events (SSE) streams so live
	// execution telemetry connections remain open cleanly.
	timeoutMiddleware := middleware.Timeout(60 * time.Second)
	r.Use(func(next http.Handler) http.Handler {
		wrapped := timeoutMiddleware(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if strings.HasSuffix(req.URL.Path, "/executions/events") ||
				strings.HasSuffix(req.URL.Path, "/stream") ||
				strings.HasSuffix(req.URL.Path, "/tunnel/connect") ||
				strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
				next.ServeHTTP(w, req)
				return
			}
			wrapped.ServeHTTP(w, req)
		})
	})

	// ═══════════════════════════════════════════════════════════════
	// 4. OBSERVABILITY & SYSTEM PROBES (Health checks, livez & Prometheus metrics)
	// ═══════════════════════════════════════════════════════════════

	// Prometheus Metrics (requires METRICS_SCRAPE_TOKEN, or loopback in non-production)
	r.With(metricsAuthMiddleware()).Handle("/metrics", telemetry.Handler())

	// Probes
	//
	// These use internal/core/health, which is the real implementation (it pings
	// the pool and reports process uptime). The previous inline handler here
	// duplicated it and only checked the database, so liveness and readiness were
	// two different code paths reporting two different things.
	var healthRedis *redis.Client
	if cfg.CacheClient != nil {
		healthRedis = cfg.CacheClient.Raw()
	}
	healthSvc := corehealth.NewService(cfg.Repo.Pool(), healthRedis, nil, os.Getenv("RELEASE_VERSION"))

	// Readiness: 503 when a dependency is down, so a load balancer stops routing.
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		code, resp := healthSvc.ReadyCheck(r.Context())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(resp)
	})

	// Health with details.
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		code, resp := healthSvc.Check(r.Context())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(resp)
	})

	// Liveness: process only, no dependency checks, so a database blip does not
	// get the container killed and restarted.
	r.Get("/livez", func(w http.ResponseWriter, r *http.Request) {
		code, resp := healthSvc.SimpleCheck()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(resp)
	})

	// Enterprise SCIM 2.0 — SCIM provisioning is a licensed capability.
	//
	// The entitlement check is enforced inside the SCIM service, not here: SCIM
	// authenticates with a bearer token and has no session, so the
	// workspace-scoped RequireFeature middleware could never resolve a workspace
	// and rejected every request with 401 before the service was reached. The
	// service holds its own tenant binding, so it answers the question itself.
	if cfg.SCIMService != nil {
		r.Mount("/scim/v2", cfg.SCIMService.Routes())
	}

	// RBAC Policy Engine
	policyEngine := rbac.NewPolicyEngine()

	deps := buildRouterDeps(cfg, corsCfg, policyEngine, tierLimiter)
	mountRoutes := func(target chi.Router) {
		mountAPIRoutes(target, cfg, policyEngine, tierLimiter, deps)
	}

	// ═══════════════════════════════════════════════════════════════
	// 8. REST V1 & ROOT COMPATIBILITY MOUNT (Dual-route path binding)
	// ═══════════════════════════════════════════════════════════════

	// Mount on /api/v1 (standard REST spec) and root / (for Next.js frontend dashboard proxy compatibility)
	r.Route("/api/v1", mountRoutes)
	// Also expose /v1/auth/ide and /v1/ide directly for IDE extension endpoints
	r.Route("/v1", func(v1 chi.Router) {
		v1.Group(func(ideAuthPub chi.Router) {
			ideAuthPub.Use(deps.authCtrl.RateLimitMiddleware())
			ideAuthPub.Post("/auth/ide/exchange", deps.ideAuthHandler.HandleExchange)
			ideAuthPub.Post("/auth/ide/refresh", deps.ideAuthHandler.HandleRefresh)
			ideAuthPub.Post("/auth/ide/logout", deps.ideAuthHandler.HandleLogout)
		})
		v1.Get("/tunnel/connect", deps.tunnelCtrl.HandleWebSocketConnect)
		v1.Group(func(ideAuthPriv chi.Router) {
			ideAuthPriv.Use(cfg.AuthService.Middleware)
			ideAuthPriv.Use(auth.EnforceTokenScopes)
			if cfg.Repo != nil && cfg.Repo.Client() != nil {
				ideAuthPriv.Use(scandrixMiddleware.IdempotencyKeyMiddleware(cfg.Repo.Client()))
			}
			if tierLimiter != nil && cfg.Repo != nil {
				ideAuthPriv.Use(scandrixMiddleware.TierRateLimit(tierLimiter, cfg.Repo))
			}
			ideAuthPriv.Post("/auth/ide/authorize", deps.ideAuthHandler.HandleAuthorize)
			ideAuthPriv.Get("/auth/ide/session", deps.ideAuthHandler.HandleSession)
			ideAuthPriv.Get("/auth/ide/workspaces", deps.ideAuthHandler.HandleListWorkspaces)
			ideAuthPriv.Route("/ide", deps.ideReviewHandler.MountRoutes)
			ideAuthPriv.With(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureMultiAgentDeliberation)).
				Mount("/security", deps.secV2Ctrl.Routes(policyEngine))
			ideAuthPriv.Mount("/triage", deps.triageCtrl.Routes(policyEngine))
			ideAuthPriv.Mount("/verify", deps.verifyCtrl.Routes(policyEngine))
			ideAuthPriv.Mount("/plans", deps.planCtrl.Routes(policyEngine))
			ideAuthPriv.Mount("/chatops", deps.chatOpsCtrl.ProtectedRoutes(policyEngine))
			ideAuthPriv.Mount("/reports", deps.reportsCtrl.Routes(policyEngine))
			ideAuthPriv.Mount("/tunnel", deps.tunnelCtrl.ProtectedRoutes(policyEngine))
		})
	})
	r.Group(func(unversioned chi.Router) {
		unversioned.Use(scandrixMiddleware.UnversionedDeprecationMiddleware)
		mountRoutes(unversioned)
	})

	return r
}
