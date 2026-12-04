package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"
	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/persistence"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/runner"
	"github.com/scandrix/backend/internal/agents/businessrules"
	"github.com/scandrix/backend/internal/agents/conversation"
	"github.com/scandrix/backend/internal/analytics/pricing"
	analyticsRepo "github.com/scandrix/backend/internal/analytics/repository"
	"github.com/scandrix/backend/internal/analytics/spendlimit"
	"github.com/scandrix/backend/internal/analytics/usage"
	"github.com/scandrix/backend/internal/api/controllers"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/cliauth"
	"github.com/scandrix/backend/internal/auth/clitokens"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	centinfra "github.com/scandrix/backend/internal/centralizedconfig/infrastructure"
	"github.com/scandrix/backend/internal/clireview"
	corehealth "github.com/scandrix/backend/internal/core/health"
	corelog "github.com/scandrix/backend/internal/core/log"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/enterprise/scim"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/mcp"
	"github.com/scandrix/backend/internal/organization"
	"github.com/scandrix/backend/internal/platformdata/application/usecases"
	platformRepo "github.com/scandrix/backend/internal/platformdata/infrastructure/repositories"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/rules"
	drixyModules "github.com/scandrix/backend/internal/rules/drixy/modules"
	"github.com/scandrix/backend/internal/telemetry"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	webhookControllers "github.com/scandrix/backend/internal/webhooks/controllers"
	apiservices "github.com/scandrix/backend/internal/api/services"
	cmcontracts "github.com/scandrix/backend/internal/platform/domain/contracts"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// 1. ROUTER CONFIGURATION & DEPENDENCY INJECTION (Server options & service bindings)
// ═══════════════════════════════════════════════════════════════

// RouterConfig holds dependency references required to wire up the API server.
type RouterConfig struct {
	Repo               *database.Repository
	AuthService        *auth.Authenticator
	Orchestrator       *review.Orchestrator
	StreamHub          *review.StreamHub
	Evaluator          *rules.Evaluator
	SCIMService        *scim.SCIMService
	DeviceFlow         *cliauth.DeviceFlowManager
	OAuthService       *oauth.OAuthService
	Mailer             mailer.EmailSender
	BillingService     *razorpay.BillingService
	BudgetLimiter      *llm.TokenBudgetLimiter
	CacheClient        *cache.Client
	RateLimiter        limiter.RateLimiter
	TierRateLimiter    *scandrixMiddleware.TierAwareRateLimiter
	AppBaseURL         string
	JWTSecret          string
	CLITokenService    *clitokens.TokenService
	LoopbackManager    *cliauth.LoopbackManager
	HelpdeskService    *auth.HelpdeskTokenService
	DeviceQuotaManager *auth.DeviceManager
	CliEngine          *clireview.Engine
	CliDashboard       *clireview.DashboardStore
	LicenseManager     *license.LicenseManager

	// SCMProviders holds one code-management adapter per provider, used to read
	// live pull request diffs. Adapters are stateless: credentials travel per
	// request, so a single instance serves every workspace. A provider absent from
	// the map is reported as unavailable rather than being served an empty file
	// list.
	SCMProviders map[models.SCMProvider]cmcontracts.ICodeManagementService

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

	// Webhook secrets for Git SCM and Billing ingestion
	GitHubWebhookSecret      string
	GitLabWebhookSecret      string
	BitbucketWebhookSecret   string
	AzureDevOpsWebhookSecret string
	ForgejoWebhookSecret     string
	BillingWebhookSecret     string
	JiraWebhookSecret        string
	LinearWebhookSecret      string
	SlackSigningSecret       string
	TeamsWebhookSecret       string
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
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			expectedToken := strings.TrimSpace(os.Getenv("METRICS_SCRAPE_TOKEN"))
			if expectedToken != "" {
				authHeader := r.Header.Get("Authorization")
				const bearerPrefix = "Bearer "
				if !strings.HasPrefix(authHeader, bearerPrefix) {
					http.Error(w, `{"error":"metrics scrape authentication required"}`, http.StatusUnauthorized)
					return
				}
				provided := strings.TrimSpace(strings.TrimPrefix(authHeader, bearerPrefix))
				if len(provided) != len(expectedToken) || subtle.ConstantTimeCompare([]byte(provided), []byte(expectedToken)) != 1 {
					http.Error(w, `{"error":"invalid metrics scrape token"}`, http.StatusForbidden)
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			isProd := false
			for _, envKey := range []string{"ENVIRONMENT", "APP_ENV", "SCANDRIX_ENV", "GO_ENV"} {
				if strings.EqualFold(strings.TrimSpace(os.Getenv(envKey)), "production") {
					isProd = true
					break
				}
			}
			if !isProd {
				host, _, splitErr := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
				if splitErr != nil {
					host = strings.TrimSpace(r.RemoteAddr)
				}
				if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
					next.ServeHTTP(w, r)
					return
				}
			}
			http.Error(w, `{"error":"metrics endpoint requires METRICS_SCRAPE_TOKEN"}`, http.StatusForbidden)
		})
	}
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
		tierLimiter = scandrixMiddleware.NewTierAwareRateLimiter()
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
			if strings.HasSuffix(req.URL.Path, "/executions/events") || strings.HasSuffix(req.URL.Path, "/stream") {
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
	healthSvc := corehealth.NewService(cfg.Repo.Pool(), nil, nil, os.Getenv("RELEASE_VERSION"))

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

	// ═══════════════════════════════════════════════════════════════
	// 5. ENTERPRISE CONTROLLERS FACTORY (Instantiating domain controllers)
	// ═══════════════════════════════════════════════════════════════

	// Controllers
	var (
		authRepo      controllers.AuthRepository
		reviewRepo    controllers.ReviewRepository
		workspaceRepo controllers.WorkspaceRepository
		usageRepo     controllers.UsageRepository
		teamRepo      controllers.TeamRepository
		codeRepo      controllers.CodeManagementRepository
		paramRepo     controllers.ParametersRepository
		orgParamRepo  controllers.OrgParametersRepository
		integRepo     controllers.IntegrationRepository
		licRepo       controllers.LicenseRepository
		healthRepo    controllers.WebhookHealthRepository
		notifRepo     controllers.NotificationRepository
		feedRepo      controllers.FeedbackRepository
		issuesRepo    controllers.IssuesRepository
		autoRepo      controllers.AutomationRepository
		billingRepo   controllers.BillingRepository
		auditRepo     controllers.AuditRepository
		ghRepo        controllers.GitHubRepository
		orgRepo       controllers.OrganizationRepository
	)
	var rulesRepos []controllers.RulesRepository
	if cfg.Repo != nil {
		if cfg.CacheClient != nil {
			cfg.Repo.SetCacheClient(cfg.CacheClient)
		}
		authRepo = cfg.Repo
		reviewRepo = cfg.Repo
		workspaceRepo = cfg.Repo
		usageRepo = cfg.Repo
		teamRepo = cfg.Repo
		codeRepo = cfg.Repo
		paramRepo = cfg.Repo
		orgParamRepo = cfg.Repo
		integRepo = cfg.Repo
		licRepo = cfg.Repo
		healthRepo = cfg.Repo
		notifRepo = cfg.Repo
		feedRepo = cfg.Repo
		issuesRepo = cfg.Repo
		autoRepo = cfg.Repo
		billingRepo = cfg.Repo
		auditRepo = cfg.Repo
		ghRepo = cfg.Repo
		orgRepo = cfg.Repo
		rulesRepos = []controllers.RulesRepository{cfg.Repo}
	}

	// Enforce access-token revocation on every authenticated request
	// (AUDIT_REMEDIATION.md F-18). Without this the middleware's revocation
	// hook is never populated and logout only stops renewal, leaving a copied
	// bearer token valid for its full lifetime.
	//
	// Caching strategy: Revocation lookups and identity validations are cached
	// in an in-memory TTL store (15s) and Redis (30s) so that high-throughput traffic
	// does not exhaust the PostgreSQL connection pool (preventing Supabase EMAXCONN).
	type cachedRevocation struct {
		revoked   bool
		expiresAt time.Time
	}

	type cachedIdentity struct {
		profile   *models.AccountProfile
		expiresAt time.Time
	}

	var (
		revocationMemCache sync.Map
		identityMemCache   sync.Map
		revocationSF       singleflight.Group
		identitySF         singleflight.Group
	)

	if cfg.AuthService != nil && authRepo != nil {
		cfg.AuthService.SetRevocationChecker(func(rctx context.Context, userID uuid.UUID, issuedAt int64) bool {
			cacheKey := userID.String() + ":" + strconv.FormatInt(issuedAt, 10)
			if item, ok := revocationMemCache.Load(cacheKey); ok {
				if entry, valid := item.(cachedRevocation); valid {
					if time.Now().Before(entry.expiresAt) {
						return entry.revoked
					}
				}
				revocationMemCache.Delete(cacheKey)
			}

			// Singleflight coalesces concurrent revocation cache misses across dashboard widgets
			// so a cache expiry triggers one DB query instead of starving the pool.
			v, _, _ := revocationSF.Do(cacheKey, func() (any, error) {
				if item, ok := revocationMemCache.Load(cacheKey); ok {
					if entry, valid := item.(cachedRevocation); valid && time.Now().Before(entry.expiresAt) {
						return entry.revoked, nil
					}
				}
				if cfg.CacheClient != nil {
					redisKey := "auth:revoked:" + cacheKey
					if val, err := cfg.CacheClient.Get(rctx, redisKey); err == nil {
						rev := val == "1"
						revocationMemCache.Store(cacheKey, cachedRevocation{
							revoked:   rev,
							expiresAt: time.Now().Add(15 * time.Second),
						})
						return rev, nil
					}
				}

				checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(rctx), 5*time.Second)
				revoked, err := authRepo.IsAccessTokenRevoked(checkCtx, userID, issuedAt)
				checkCancel()
				if err != nil {
					slog.Error("access-token revocation lookup failed; rejecting request",
						"user_id", userID, "error", err)
					return true, err
				}

				ttlMem := 15 * time.Second
				ttlRedis := 30 * time.Second
				valRedis := "0"
				if revoked {
					ttlMem = 5 * time.Minute
					ttlRedis = 10 * time.Minute
					valRedis = "1"
				}
				revocationMemCache.Store(cacheKey, cachedRevocation{
					revoked:   revoked,
					expiresAt: time.Now().Add(ttlMem),
				})
				if cfg.CacheClient != nil {
					_ = cfg.CacheClient.Set(context.Background(), "auth:revoked:"+cacheKey, valRedis, ttlRedis)
				}
				return revoked, nil
			})
			rev, _ := v.(bool)
			return rev
		})
		cfg.AuthService.SetIdentityValidator(func(rctx context.Context, userID, workspaceID uuid.UUID) (*models.AccountProfile, error) {
			memKey := userID.String() + ":" + workspaceID.String()
			if item, ok := identityMemCache.Load(memKey); ok {
				if entry, valid := item.(cachedIdentity); valid {
					if time.Now().Before(entry.expiresAt) {
						return entry.profile, nil
					}
				}
				identityMemCache.Delete(memKey)
			}

			v, err, _ := identitySF.Do(memKey, func() (any, error) {
				if item, ok := identityMemCache.Load(memKey); ok {
					if entry, valid := item.(cachedIdentity); valid && time.Now().Before(entry.expiresAt) {
						return entry.profile, nil
					}
				}
				if cfg.CacheClient != nil {
					redisKey := "auth:identity:" + memKey
					if val, err := cfg.CacheClient.Get(rctx, redisKey); err == nil && val != "" {
						var prof models.AccountProfile
						if err := json.Unmarshal([]byte(val), &prof); err == nil && prof.ID != uuid.Nil {
							identityMemCache.Store(memKey, cachedIdentity{
								profile:   &prof,
								expiresAt: time.Now().Add(15 * time.Second),
							})
							return &prof, nil
						}
					}
				}

				valCtx, valCancel := context.WithTimeout(context.WithoutCancel(rctx), 5*time.Second)
				type accountIdentityReader interface {
					GetAccountIdentity(ctx context.Context, userUUID uuid.UUID) (*database.AccountIdentity, error)
				}
				var userEmail, userRole, userStatus string
				var userUUID uuid.UUID
				var userOrgID *uuid.UUID
				var err error
				if ir, ok := authRepo.(accountIdentityReader); ok && ir != nil {
					if ident, iErr := ir.GetAccountIdentity(valCtx, userID); iErr != nil {
						err = iErr
					} else if ident != nil {
						userUUID = ident.UUID
						userEmail = ident.Email
						userRole = ident.Role
						userStatus = ident.Status
						userOrgID = ident.OrganizationID
					}
				} else {
					uRec, uErr := authRepo.GetUserByID(valCtx, userID)
					err = uErr
					if uRec != nil {
						userUUID = uRec.UUID
						userEmail = uRec.Email
						userRole = uRec.Role
						userStatus = uRec.Status
						userOrgID = uRec.OrganizationID
					}
				}
				valCancel()
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return nil, errors.New("user not found")
					}
					return nil, err
				}
				if userUUID == uuid.Nil {
					return nil, errors.New("user not found")
				}
				if userStatus != "active" {
					return nil, errors.New("user account is not active")
				}
				if userOrgID == nil || *userOrgID == uuid.Nil {
					return nil, errors.New("user has no active workspace")
				}

				wsCtx, wsCancel := context.WithTimeout(context.WithoutCancel(rctx), 5*time.Second)
				ws, err := authRepo.GetWorkspaceByID(wsCtx, *userOrgID)
				wsCancel()
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return nil, errors.New("workspace not found")
					}
					return nil, err
				}
				if ws == nil {
					return nil, errors.New("workspace not found")
				}
				if ws.Status != models.TenantStatusActive && strings.ToUpper(string(ws.Status)) != "ACTIVE" {
					return nil, errors.New("workspace is not active")
				}
				profile := &models.AccountProfile{
					ID:          userUUID,
					WorkspaceID: *userOrgID,
					Email:       userEmail,
					Role:        models.UserRole(userRole),
				}

				identityMemCache.Store(memKey, cachedIdentity{
					profile:   profile,
					expiresAt: time.Now().Add(15 * time.Second),
				})
				if cfg.CacheClient != nil {
					if b, err := json.Marshal(profile); err == nil {
						_ = cfg.CacheClient.Set(context.Background(), "auth:identity:"+memKey, string(b), 30*time.Second)
					}
				}
				return profile, nil
			})
			if err != nil {
				return nil, err
			}
			prof, ok := v.(*models.AccountProfile)
			if !ok || prof == nil {
				return nil, errors.New("user not found")
			}
			return prof, nil
		})
	} else if cfg.AuthService != nil {
		slog.Warn("no repository available: access-token revocation cannot be enforced, tokens will be accepted without a revocation check")
	}

	authCtrl := controllers.NewAuthController(cfg.AuthService, authRepo)
	authCtrl.SetAllowedOrigins(corsCfg.AllowedOrigins)
	if cfg.DeviceFlow != nil {
		authCtrl.SetDeviceFlowManager(cfg.DeviceFlow)
	}
	if cfg.OAuthService != nil {
		var bindSource string
		if cfg.JWTSecret != "" {
			bindSource = cfg.JWTSecret
		} else if cfg.AuthService != nil {
			bindSource = cfg.AuthService.PurposeSecret("scandrix-oauth-state-bind")
		}
		if cfg.CacheClient != nil || bindSource != "" {
			var stateStore *oauth.StateStore
			if cfg.CacheClient != nil {
				stateStore = oauth.NewRedisStateStore(cfg.CacheClient.RawClient(), 10*time.Minute)
			} else {
				stateStore = oauth.NewStateStore(10 * time.Minute)
			}
			if bindSource != "" {
				bindKey := sha256.Sum256([]byte("scandrix-oauth-state-bind:" + bindSource))
				stateStore.WithBindSecret(bindKey[:])
			}
			authCtrl.SetOAuthStateStore(stateStore)
		}
		authCtrl.SetOAuthService(cfg.OAuthService)
	}
	if cfg.Mailer != nil {
		authCtrl.SetMailer(cfg.Mailer)
	}
	if cfg.AppBaseURL != "" {
		authCtrl.SetAppBaseURL(cfg.AppBaseURL)
	}
	if cfg.JWTSecret != "" {
		authCtrl.SetJWTSecret(cfg.JWTSecret)
	} else if cfg.AuthService != nil {
		if derived := cfg.AuthService.PurposeSecret("scandrix-password-reset"); derived != "" {
			authCtrl.SetJWTSecret(derived)
		}
	}
	if cfg.CLITokenService != nil {
		authCtrl.SetCLITokenService(cfg.CLITokenService)
	}
	if cfg.LoopbackManager != nil {
		authCtrl.SetLoopbackManager(cfg.LoopbackManager)
	}
	if cfg.HelpdeskService != nil {
		authCtrl.SetHelpdeskTokenService(cfg.HelpdeskService)
	}
	if cfg.DeviceQuotaManager != nil {
		authCtrl.SetDeviceManager(cfg.DeviceQuotaManager)
	}
	if cfg.RequireEmailVerification {
		authCtrl.SetRequireEmailVerification(true)
	}
	if len(cfg.BlockedEmailDomains) > 0 {
		authCtrl.SetBlockedEmailDomains(cfg.BlockedEmailDomains)
	}
	if cfg.TurnstileSecretKey != "" {
		authCtrl.SetTurnstileSecretKey(cfg.TurnstileSecretKey)
	}
	if cfg.CacheClient != nil {
		authCtrl.SetCacheClient(cfg.CacheClient)
	}
	if cfg.Repo != nil {
		authCtrl.SetTrialStarter(cfg.Repo)
	}

	reviewCtrl := controllers.NewReviewController(reviewRepo, cfg.Orchestrator, cfg.StreamHub)
	reviewCtrl.SetTokenRotator(cfg.GitHubTokenRotator)
	rulesCtrl := controllers.NewRulesController(cfg.Evaluator, rulesRepos...)

	var dbClient *database.Client
	if cfg.Repo != nil {
		dbClient = cfg.Repo.Client()
	}
	var llmGw *llm.Gateway
	if cfg.Orchestrator != nil {
		llmGw = cfg.Orchestrator.LLMGateway()
	}

	drixyModule := drixyModules.NewDrixyRulesModule(drixyModules.DrixyRulesModuleConfig{
		DatabaseClient:  dbClient,
		LLMGateway:      llmGw,
		CLIKeyValidator: cfg.Repo,
	})
	drixyRulesCtrl := drixyModule.RulesController
	ruleLikeCtrl := drixyModule.RuleLikeController
	cliDrixyRulesCtrl := drixyModule.CliRulesController
	var pool *pgxpool.Pool
	if cfg.Repo != nil && cfg.Repo.Client() != nil {
		pool = cfg.Repo.Client().Pool
	}
	orgModule := organization.NewOrganizationModule(pool, nil, organization.ModuleConfig{
		EmailSender: cfg.Mailer,
		AppBaseURL:  cfg.AppBaseURL,
	})

	// Token Analytics & Pricing Engine
	pricingCatalog := pricing.NewTokenPricingCatalog()
	pricingResolver := pricing.NewPricingResolver(pricingCatalog)
	modelCostCalc := pricing.NewModelCostCalculator(pricingResolver)

	tokenUsageRepo := analyticsRepo.NewTokenUsageRepository(pricingResolver)
	tokenUsageService := analyticsRepo.NewTokenUsageService(tokenUsageRepo)

	if llmGw != nil {
		llmGw.SetSpanIngester(func(ctx context.Context, orgID string, prNumber int, model string, inputTokens, outputTokens int64, isBYOK bool, duration time.Duration) {
			_ = tokenUsageRepo.IngestSpan(ctx, analyticsRepo.RawSpanRecord{
				OrganizationID: orgID,
				PRNumber:       prNumber,
				Timestamp:      time.Now().UTC(),
				Duration:       duration.Milliseconds(),
				TokenUsage: corelog.TokenUsageTu{
					IsByok: isBYOK,
					Model:  model,
					Input:  inputTokens,
					Output: outputTokens,
					Total:  inputTokens + outputTokens,
					Area:   corelog.AreaReview,
				},
			})
		})
	}

	usageSummaryUC := usage.NewBuildUsageSummaryUseCase(tokenUsageService, pricingResolver, nil)
	costEstimateUC := usage.NewCostEstimateUseCase(tokenUsageService, nil, modelCostCalc)
	developerUsageUC := usage.NewTokensByDeveloperUseCase(tokenUsageService, nil, nil)
	monthlySpendUC := usage.NewMonthlySpendUseCase(tokenUsageService, modelCostCalc)
	var spendLimitParamSvc spendlimit.IOrganizationParametersService
	if pool != nil && orgModule != nil && orgModule.OrganizationParametersService != nil {
		spendLimitParamSvc = NewOrgParamsSpendLimitAdapter(orgModule.OrganizationParametersService)
	}
	spendLimitCfgSvc := spendlimit.NewSpendLimitConfigService(spendLimitParamSvc, monthlySpendUC, pricingResolver)
	configureSpendLimitUC := spendlimit.NewConfigureSpendLimitUseCase(spendLimitCfgSvc)
	getSpendLimitConfigUC := spendlimit.NewGetSpendLimitConfigUseCase(spendLimitCfgSvc, nil, nil, pricingResolver)

	workspaceCtrl := controllers.NewWorkspaceController(workspaceRepo)
	usageCtrl := controllers.NewUsageController(usageRepo).WithAnalyticsServices(
		tokenUsageService,
		usageSummaryUC,
		costEstimateUC,
		developerUsageUC,
		pricingCatalog,
		spendLimitCfgSvc,
	)
	teamCtrl := controllers.NewTeamController(teamRepo).
		WithInvitationStore(cfg.Repo).
		WithEntitlements(cfg.EntitlementResolver()).
		WithMailer(cfg.Mailer, cfg.AppBaseURL).
		WithUseCases(
			orgModule.CreateTeamUC,
			orgModule.ListTeamsUC,
			orgModule.ListTeamsWithIntegrationsUC,
			orgModule.CreateTeamMemberUC,
			orgModule.DeleteTeamMemberUC,
			orgModule.GetTeamMembersUC,
			orgModule.TeamCliKeyService,
		)
	teamCtrl.SetCacheClient(cfg.CacheClient)
	codeCtrl := controllers.NewCodeManagementController(codeRepo)
	codeCtrl.SetOAuthService(cfg.OAuthService)
	codeCtrl.SetTokenRotator(cfg.GitHubTokenRotator)
	codeCtrl.SetWebhookBaseURL(cfg.WebhookPublicURL)
	codeCtrl.SetMailer(cfg.Mailer, cfg.AppBaseURL)

	centStorage := centinfra.NewDefaultConfigStorage(paramRepo)
	centTree := centinfra.NewVCSTreeProvider(cfg.Repo, cfg.GitHubTokenRotator)
	centPRSvc := centinfra.NewPRService(centinfra.NewVCSPRClient(cfg.Repo, cfg.GitHubTokenRotator))
	centSvc := centinfra.NewService(centPRSvc, centTree, centStorage)

	paramCtrl := controllers.NewParametersController(paramRepo).
		WithUseCases(
			orgModule.ParamFindByKeyUC,
			orgModule.ParamCreateOrUpdateUC,
			orgModule.ParamGetDefaultConfigUC,
		).
		WithCentralizedConfig(centSvc, centPRSvc)
	paramCtrl.SetCacheClient(cfg.CacheClient)
	orgParamCtrl := controllers.NewOrganizationParametersController(orgParamRepo).WithUseCases(
		orgModule.OrgParamFindByKeyUC,
		orgModule.OrgParamCreateOrUpdateUC,
		orgModule.GetCockpitMetricsVisUC,
		orgModule.GetLLMConfigStatusUC,
		orgModule.ListModelOverridesUC,
		orgModule.ClearModelOverridesUC,
		orgModule.DeleteBYOKConfigUC,
		orgModule.GetBYOKProvidersUC,
		orgModule.GetModelsByProviderUC,
		orgModule.GetModelCapabilitiesUC,
		orgModule.IgnoreBotsUC,
		orgModule.TestBYOKConnectionUC,
		orgModule.TestBYOKModelUC,
	)
	orgParamCtrl.SetCacheClient(cfg.CacheClient)
	integCtrl := controllers.NewIntegrationController(integRepo)
	integCtrl.SetCacheClient(cfg.CacheClient)
	permCtrl := controllers.NewPermissionsController(cfg.Repo)
	capsCtrl := controllers.NewCapabilitiesController(cfg.EntitlementResolver())
	capsCtrl.SetCacheClient(cfg.CacheClient)
	licCtrl := controllers.NewLicenseController(licRepo).
		WithVerifier(cfg.LicenseManager).
		WithResolver(cfg.EntitlementResolver()).
		WithMailer(cfg.Mailer, cfg.AppBaseURL)
	licCtrl.SetCacheClient(cfg.CacheClient)
	licCtrl.SetOnTierChanged(func(wsID uuid.UUID) {
		if tierLimiter != nil {
			tierLimiter.Invalidate(wsID)
		}
	})
	healthCtrl := controllers.NewWebhookHealthController(healthRepo)
	notifCtrl := controllers.NewNotificationController(notifRepo).WithDatabase(cfg.Repo)
	feedCtrl := controllers.NewFeedbackController(feedRepo)
	issuesCtrl := controllers.NewIssuesController(issuesRepo)
	automationCtrl := controllers.NewAutomationController(autoRepo)
	billingCtrl := controllers.NewBillingController(cfg.BillingService, billingRepo, cfg.BudgetLimiter, cfg.BillingWebhookSecret).
		WithCreditsRepo(cfg.Repo).
		WithLicenseResolver(cfg.EntitlementResolver())
	billingCtrl.SetCacheClient(cfg.CacheClient)
	billingCtrl.SetOnTierChanged(func(wsID uuid.UUID) {
		if tierLimiter != nil {
			tierLimiter.Invalidate(wsID)
		}
	})
	pmWebhookCtrl := webhookControllers.NewPMWebhooksController(cfg.Repo, cfg.JiraWebhookSecret, cfg.LinearWebhookSecret)
	botActionsCtrl := webhookControllers.NewBotActionsController(cfg.Repo, cfg.SlackSigningSecret, cfg.TeamsWebhookSecret)
	finetuningCtrl := controllers.NewFineTuningController(cfg.Repo)
	finetuningCtrl.SetMailer(cfg.Mailer, cfg.Repo, cfg.AppBaseURL)
	warehouseCtrl := controllers.NewWarehouseController(cfg.Repo)
	warehouseCtrl.SetMailer(cfg.Mailer, cfg.Repo, cfg.AppBaseURL)
	auditCtrl := controllers.NewAuditController(auditRepo)
	githubCtrl := controllers.NewGitHubController(ghRepo)
	githubCtrl.SetCacheClient(cfg.CacheClient)
	githubCtrl.SetAppIntegrationDeps(
		cfg.OAuthService,
		cfg.GitHubTokenRotator,
		cfg.GitHubAppClientID,
		cfg.GitHubAppClientSecret,
	)
	orgCtrl := controllers.NewOrganizationController(orgRepo).
		WithMailer(cfg.Mailer).
		WithUseCases(
			orgModule.GetOrganizationNameUC,
			orgModule.GetOrganizationLanguageUC,
			orgModule.UpdateInfosUC,
			orgModule.GetOrganizationsByDomainUC,
			orgModule.GetReleaseTrackUC,
		)
	orgCtrl.SetCacheClient(cfg.CacheClient)
	bootstrapCtrl := controllers.NewBootstrapController(controllers.BootstrapConfig{
		Teams:        teamCtrl,
		Parameters:   paramCtrl,
		OrgParams:    orgParamCtrl,
		Organization: orgCtrl,
		Permissions:  permCtrl,
		Capabilities: capsCtrl,
		License:      licCtrl,
		Billing:      billingCtrl,
	})

	// PR Dashboard & Management Controllers
	prCtrl := controllers.NewPullRequestController(cfg.Repo, cfg.StreamHub)
	prCtrl.SetCacheClient(cfg.CacheClient)

	// Live diff reads. Without this the /files endpoint reports only the paths a
	// review touched and names every diff field unavailable, rather than
	// inventing line counts.
	if cfg.Repo != nil && len(cfg.SCMProviders) > 0 {
		// Narrow the full adapters to the one method the bridge uses.
		filesProviders := make(map[models.SCMProvider]apiservices.PullRequestFilesProvider, len(cfg.SCMProviders))
		for provider, adapter := range cfg.SCMProviders {
			if adapter != nil {
				filesProviders[provider] = adapter
			}
		}
		prCtrl = prCtrl.WithPullRequestFileFetcher(
			apiservices.NewSCMPullRequestFileFetcher(cfg.Repo, filesProviders).
				WithTokenRotator(cfg.GitHubTokenRotator),
		)
	}
	if cfg.Repo != nil && cfg.Repo.Client() != nil && cfg.Repo.Client().Pool != nil {
		platformPRRepo := platformRepo.NewPostgresPullRequestsRepository(cfg.Repo.Client().Pool)
		backfillUC := usecases.NewBackfillHistoricalPRsUseCase(platformPRRepo, nil, nil)
		prCtrl = prCtrl.WithBackfillUseCase(backfillUC)
	}
	prMessagesCtrl := controllers.NewPullRequestMessagesController(cfg.Repo)
	pgAnalytics := database.NewPostgresAnalyticsRepository(dbClient).WithCache(cfg.CacheClient)
	cockpitCtrl := controllers.NewCockpitController(cfg.Repo).
		// Analytics reads the same client as the rest of the data access layer, so
		// every metric it returns is the workspace's own rows.
		WithAnalytics(pgAnalytics).
		WithEntitlements(cfg.EntitlementResolver())
	scmResolver := apiservices.NewSCMContextResolver(cfg.Repo, cfg.SCMProviders, cfg.GitHubTokenRotator)
	codeCtrl.SetSCMResolver(scmResolver)
	codeCtrl.SetReviewTrigger(reviewCtrl.TriggerOnboardingReview)
	drixyRulesCtrl.WithSCMContext(cfg.Repo, scmResolver).WithEntitlements(cfg.EntitlementResolver())
	secScanCtrl := controllers.NewSecurityScanController(cfg.Repo, scmResolver).WithLLMGateway(llmGw)
	customAgentsCtrl := controllers.NewCustomAgentsController(cfg.Repo, scmResolver, llmGw)
	riskCtrl := controllers.NewRiskAssessmentController(scmResolver)
	bizLogicCtrl := controllers.NewBusinessLogicController(cfg.Repo, pgAnalytics, scmResolver).WithLLMGateway(llmGw)
	spendLimitCtrl := controllers.NewSpendLimitController(cfg.Repo).WithSpendLimitServices(
		spendLimitCfgSvc,
		configureSpendLimitUC,
		getSpendLimitConfigUC,
	)
	systemCtrl := controllers.NewSystemController(cfg.Repo).WithAuth(authCtrl)
	skillsCtrl := controllers.NewSkillsController()
	userLogCtrl := controllers.NewUserLogController(cfg.Repo)
	userCtrl := controllers.NewUserController(authCtrl, authRepo).
		WithJoinOrganizationUseCase(orgModule.JoinOrganizationUC).
		WithMailer(cfg.Mailer, cfg.AppBaseURL)
	workflowQueueCtrl := controllers.NewWorkflowQueueController(cfg.Repo)
	ssoConfigCtrl := controllers.NewSSOConfigController(authCtrl, cfg.Repo).WithMailer(cfg.Mailer, cfg.AppBaseURL)

	// CLI Review Execution & History Dashboard Controllers
	cliEngine := cfg.CliEngine
	if cliEngine == nil {
		cliEngine = clireview.NewEngine(cfg.Evaluator, nil)
	}
	cliDashboard := cfg.CliDashboard
	if cliDashboard == nil {
		cliDashboard = clireview.NewPostgresDashboardStore(dbClient)
	}
	cliEngine.SetCompletionRecorder(cliDashboard.RecordReview)
	cliSessionStore := clireview.NewPostgresSessionStore(dbClient)
	keyValidator := clireview.NewKeyValidator(cfg.JWTSecret, nil).WithAuthenticator(cfg.AuthService)
	cliReviewCtrl := controllers.NewCliReviewController(cliEngine, keyValidator, nil, nil, cliSessionStore).
		WithDashboardStore(cliDashboard)
	cliReviewsCtrl := controllers.NewCliReviewsController(cliDashboard)

	// Agent Harness & Conversational Controller
	var convStore contracts.ConversationStore
	if cfg.Repo != nil && cfg.Repo.Client() != nil && cfg.Repo.Client().Pool != nil {
		pgStore := persistence.NewPostgresConversationStoreWithClient(cfg.Repo.Client())
		_ = pgStore.AutoMigrate(context.Background())
		convStore = pgStore
	} else {
		convStore = persistence.NewInMemoryConversationStore()
	}

	var agentRunner contracts.AgentRunner
	if llmGw != nil && llmGw.Engine() != nil {
		defaultSlot := llmGw.ResolveDefaultSlot()
		if defaultSlot != nil {
			agentRunner, _ = llmGw.Engine().BuildAgentRunner(*defaultSlot)
		} else {
			agentRunner, _ = llmGw.Engine().BuildAgentRunner(byok.NormalizedModel{
				Provider: byok.ProviderOpenAI,
				Model:    "gpt-4o",
			})
		}
	}
	if agentRunner == nil {
		agentRunner = runner.NewGoAgentRunner(func(ctx context.Context, req runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
			return nil, errors.New("no LLM runner configured: provider credentials missing or unconfigured")
		})
	}

	convProvider := conversation.NewConversationAgentProvider(agentRunner, convStore)
	brvProvider := businessrules.NewBusinessRulesValidationAgentProvider(agentRunner)
	agentCtrl := controllers.NewAgentController(convProvider, brvProvider)

	// SCM Webhook Ingestion Engine
	secretsMap := map[string]string{
		"github":    cfg.GitHubWebhookSecret,
		"gitlab":    cfg.GitLabWebhookSecret,
		"bitbucket": cfg.BitbucketWebhookSecret,
		"azure":     cfg.AzureDevOpsWebhookSecret,
		"forgejo":   cfg.ForgejoWebhookSecret,
	}
	webhookResolver := ingestion.NewDynamicSecretResolver(cfg.Repo, secretsMap)
	gitWebhookHandler := ingestion.NewIngestionHandler(webhookResolver, relay.NewOutboxStore(), cfg.Repo)

	// ═══════════════════════════════════════════════════════════════
	// 6. PUBLIC API & OAUTH ENDPOINTS (CLI auth, SSO, GitHub app & webhooks)
	// ═══════════════════════════════════════════════════════════════

	mountAPIRoutes := func(target chi.Router) {
		// Public Ed25519 JSON Web Key Set for edge/dashboard and external verifiers
		target.Get("/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
			cfg.AuthService.HandleJWKS(w, r)
		})

		// Root and API-level CLI device authorization web page
		target.Get("/cli/authorize", authCtrl.HandleCLIAuthorizePage)

		// CLI key validation & health check (matching ScanDrix AI /cli/validate-key)
		target.Get("/cli/validate-key", authCtrl.HandleValidateCLIKey)
		target.Post("/cli/validate-key", authCtrl.HandleValidateCLIKey)

		// CLI auth session info for confirmation UI (matching ScanDrix AI /cli/auth/login-info)
		target.Get("/cli/auth/login-info", authCtrl.HandleCLILoginInfo)
		target.Get("/cli/login-info", authCtrl.HandleCLILoginInfo)

		// CLI rules endpoints (authenticated via X-Team-Key or Bearer token)
		target.Mount("/cli/drixy-rules", cliDrixyRulesCtrl.Routes())
		target.Mount("/cli/rules", cliDrixyRulesCtrl.Routes())

		// Public CLI trial and featured showcase endpoints (rate-limited by client IP)
		target.Mount("/cli/trial", cliReviewCtrl.TrialRoutes())
		target.Mount("/cli/public", cliReviewCtrl.PublicRoutes())

		// Rate-limited public authentication & verification endpoints (Master Rule 4.5, ASVS V2.2.1)
		target.Group(func(authLim chi.Router) {
			authLim.Use(authCtrl.RateLimitMiddleware())
			authLim.Post("/cli/authorize/approve", authCtrl.HandleCLIAuthorizeApprove)
			authLim.Post("/cli/auth/login-init", authCtrl.HandleCLILoginInit)
			authLim.Post("/cli/auth/device-init", authCtrl.HandleCLIDeviceInit)
			authLim.Get("/cli/auth/login-poll", authCtrl.HandleCLILoginPoll)
			authLim.Get("/sso/check", authCtrl.HandleSSOCheck)
			authLim.Get("/auth/sso/check", authCtrl.HandleSSOCheck)
		})

		target.Get("/sso/login/{organizationId}", authCtrl.HandleSAMLLogin)
		target.Post("/sso/saml/callback/{organizationId}", authCtrl.HandleSAMLACS)

		// Public auth endpoints
		target.Mount("/auth", authCtrl.Routes())

		// Public billing webhook receiver (authenticates via HMAC signature)
		target.Post("/webhooks/billing/webhook", billingCtrl.HandleWebhook)
		target.Post("/webhooks/billing/webhook/", billingCtrl.HandleWebhook)
		target.Post("/webhooks/billing", billingCtrl.HandleWebhook)
		target.Post("/webhooks/billing/", billingCtrl.HandleWebhook)
		target.Post("/billing/webhook", billingCtrl.HandleWebhook)
		target.Post("/billing/webhook/", billingCtrl.HandleWebhook)
		target.Mount("/webhooks/billing", billingCtrl.WebhookRoutes())
		target.Mount("/webhooks/billing/webhook", billingCtrl.WebhookRoutes())
		target.Mount("/billing/webhook", billingCtrl.WebhookRoutes())
		target.Mount("/webhooks/razorpay", billingCtrl.WebhookRoutes())
		target.Mount("/api/webhooks/razorpay", billingCtrl.WebhookRoutes())
		target.Get("/billing/plans", billingCtrl.HandleListPlans)
		target.Get("/billing/trial-terms", billingCtrl.HandleGetTrialTerms)
		target.Get("/billing/trial/terms", billingCtrl.HandleGetTrialTerms)

		// Public SCM webhook receivers (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
		target.Post("/webhooks/github", gitWebhookHandler.ServeHTTP)
		target.Post("/webhooks/gitlab", gitWebhookHandler.ServeHTTP)
		target.Post("/webhooks/bitbucket", gitWebhookHandler.ServeHTTP)
		target.Post("/webhooks/azure-repos", gitWebhookHandler.ServeHTTP)
		target.Post("/webhooks/azure", gitWebhookHandler.ServeHTTP)
		target.Post("/webhooks/forgejo", gitWebhookHandler.ServeHTTP)
		target.Post("/webhooks/ingest", gitWebhookHandler.ServeHTTP)
		target.Post("/webhooks/{provider}", gitWebhookHandler.ServeHTTP)

		// ScanDrix SCM webhook root paths
		target.Post("/github/webhook", gitWebhookHandler.ServeHTTP)
		target.Post("/gitlab/webhook", gitWebhookHandler.ServeHTTP)
		target.Post("/bitbucket/webhook", gitWebhookHandler.ServeHTTP)
		target.Post("/azure-repos/webhook", gitWebhookHandler.ServeHTTP)
		target.Post("/forgejo/webhook", gitWebhookHandler.ServeHTTP)

		// Project Management Status Webhook endpoints (Jira & Linear)
		target.Post("/webhooks/jira", pmWebhookCtrl.HandleJiraWebhook)
		target.Post("/webhooks/jira/webhook", pmWebhookCtrl.HandleJiraWebhook)
		target.Post("/jira/webhook", pmWebhookCtrl.HandleJiraWebhook)
		target.Post("/webhooks/linear", pmWebhookCtrl.HandleLinearWebhook)
		target.Post("/webhooks/linear/webhook", pmWebhookCtrl.HandleLinearWebhook)
		target.Post("/linear/webhook", pmWebhookCtrl.HandleLinearWebhook)

		// Interactive Bot Action Webhook endpoints (Slack Block Kit & MS Teams Adaptive Cards)
		target.Post("/webhooks/slack/actions", botActionsCtrl.HandleSlackActions)
		target.Post("/notifications/slack/actions", botActionsCtrl.HandleSlackActions)
		target.Post("/slack/actions", botActionsCtrl.HandleSlackActions)
		target.Post("/webhooks/teams/actions", botActionsCtrl.HandleTeamsActions)
		target.Post("/notifications/teams/actions", botActionsCtrl.HandleTeamsActions)
		target.Post("/teams/actions", botActionsCtrl.HandleTeamsActions)


		// ScanDrix Model Context Protocol (MCP) Streamable HTTP Server
		//
		// MCP is disabled by default (SCANDRIX_MCP_SERVER_ENABLED must be set
		// to true) and requires a valid session, so it cannot be reached
		// anonymously with a self-asserted organizationId.
		// See AUDIT_REMEDIATION.md F-15f.
		mcpServer := mcp.NewServer()
		target.Mount("/mcp", mcp.NewHTTPServer(mcpServer, cfg.AuthService))

		// System Introspection & Public Probes
		target.Mount("/system", systemCtrl.Routes())
		target.Mount("/skills", skillsCtrl.Routes())
		target.Mount("/user", userCtrl.Routes())
		target.With(authCtrl.RateLimitMiddleware()).Get("/email/unsubscribe", userCtrl.HandlePublicUnsubscribe)
		target.With(authCtrl.RateLimitMiddleware()).Post("/email/unsubscribe", userCtrl.HandlePublicUnsubscribe)

		// ═══════════════════════════════════════════════════════════════
		// 7. RBAC-PROTECTED DOMAIN ROUTES (Reviews, rules, teams & billing)
		// ═══════════════════════════════════════════════════════════════

		// Authenticated routes with RBAC Policy Guards (@CheckPolicies)
		target.Group(func(authGroup chi.Router) {
			authGroup.Use(cfg.AuthService.Middleware)
			if tierLimiter != nil && cfg.Repo != nil {
				authGroup.Use(scandrixMiddleware.TierRateLimit(tierLimiter, cfg.Repo))
			}

			// CLI auth completion for logged-in web user (matching ScanDrix AI /cli/auth/login-complete)
			authGroup.Post("/cli/auth/login-complete", authCtrl.HandleCLILoginComplete)
			authGroup.Mount("/invitations", teamCtrl.InvitationRoutes())

			// CLI Review execution history dashboard (matching /cli-reviews/executions)
			// Entitlement payload for every gate in the client. Readable by any
			// authenticated member: the protected routes enforce entitlement, this
			// only reports it.
			authGroup.Mount("/capabilities", capsCtrl.Routes())

			// Workspace-scoped CLI key listing. The key material is never returned
			// here; only the prefix and metadata, since the plaintext key is shown
			// once at creation time.
			//
			// Listing and revoking CI credentials is a member-management action.
			// These routes previously sat directly on authGroup with no policy
			// guard, so any viewer or member could enumerate and revoke a
			// workspace's CI keys (AUDIT_REMEDIATION.md F-15e).
			authGroup.Group(func(cliKeyGroup chi.Router) {
				cliKeyGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceMembers))
				cliKeyGroup.Get("/cli/tokens", teamCtrl.HandleListWorkspaceCLIKeys)
				cliKeyGroup.Delete("/cli/tokens/{keyId}", teamCtrl.HandleRevokeWorkspaceCLIKey)
			})

			// Previously mounted in the unauthenticated block: the workspace context
			// was never populated, so every execution listing, digest, facet and
			// author endpoint returned 401 to all callers. The middleware accepts both
			// a session JWT and a scandrix_-prefixed team key, so the CLI-key path
			// that handleGetSuggestions falls back to keeps working.
			authGroup.Mount("/pull-requests", prCtrl.Routes())

			// Previously mounted in the unauthenticated block, where no auth
			// middleware ran: the workspace context was never populated, so these
			// routes rejected every caller. Mounted here so authentication and
			// revocation are enforced by the shared middleware.
			requireReadWritePolicy := func(readAction rbac.Action, readRes rbac.Resource, writeAction rbac.Action, writeRes rbac.Resource) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					readGuard := rbac.RequirePolicy(policyEngine, readAction, readRes)(next)
					writeGuard := rbac.RequirePolicy(policyEngine, writeAction, writeRes)(next)
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodGet || r.Method == http.MethodHead {
							readGuard.ServeHTTP(w, r)
							return
						}
						writeGuard.ServeHTTP(w, r)
					})
				}
			}

			authGroup.Group(func(userLogGroup chi.Router) {
				userLogGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceAuditLogs, rbac.ActionUpdate, rbac.ResourceWorkspace))
				userLogGroup.Mount("/user-log", userLogCtrl.Routes())
			})
			authGroup.Group(func(ssoGroup chi.Router) {
				ssoGroup.Use(requireReadWritePolicy(rbac.ActionUpdate, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceWorkspace))
				ssoGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureSSOSAML))
				ssoGroup.Mount("/sso-config", ssoConfigCtrl.Routes())
			})

			// SCIM token administration. Behind both strict Owner write RBAC and
			// the FeatureSCIM entitlement gate so non-owners cannot view or mint
			// directory-provisioning credentials.
			authGroup.Group(func(scimGroup chi.Router) {
				scimGroup.Use(requireReadWritePolicy(rbac.ActionUpdate, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceWorkspace))
				scimGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureSCIM))
				scimGroup.Mount("/scim-config", controllers.NewSCIMTokenController(cfg.SCIMService).Routes())
			})

			authGroup.Mount("/cli/review", cliReviewCtrl.ReviewRoutes())
			authGroup.Mount("/cli/sessions", cliReviewCtrl.SessionsRoutes())
			authGroup.Mount("/cli/memory", cliReviewCtrl.MemoryRoutes())
			authGroup.Mount("/cli-reviews", cliReviewsCtrl.Routes())
			authGroup.Mount("/cli/reviews", cliReviewsCtrl.Routes())
			authGroup.Mount("/rule-like", ruleLikeCtrl.Routes())
			authGroup.Group(func(cliConfigGroup chi.Router) {
				cliConfigGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceRepository, rbac.ActionManage, rbac.ResourceRepository))
				cliConfigGroup.Mount("/cli/config/repositories", codeCtrl.CLIRepositoriesConfigRoutes(paramCtrl))
			})
			authGroup.Group(func(centralizedGroup chi.Router) {
				centralizedGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
				centralizedGroup.Mount("/cli/config/centralized", paramCtrl.CentralizedConfigRoutes())
				centralizedGroup.Mount("/config/centralized", paramCtrl.CentralizedConfigRoutes())
			})

			authGroup.Mount("/reviews", reviewCtrl.Routes())
			authGroup.Mount("/usage", usageCtrl.Routes())
			// Spend limits are budget configuration. Reads are visible to any
			// role granted billing read (owner/admin); writing the cap is a
			// full-authority billing action and stays owner-only, matching the
			// /billing mount below and PermBillingManage in the role matrix.
			// This mount previously carried no policy guard at all, so any
			// authenticated viewer or member could raise or remove the
			// workspace's spend ceiling.
			// Spend limits are budget configuration. Reads are visible to any role
			// granted billing read (owner/admin); writing the cap is a
			// full-authority billing action and stays owner-only, matching the
			// /billing mount below and PermBillingManage in the role matrix.
			// This mount previously carried no policy guard at all, so any
			// authenticated viewer or member could raise or remove the
			// workspace's spend ceiling.
			//
			// Read routes are mounted from their own router; the write routes are
			// registered directly on this group because chi refuses to mount a
			// second router at an already-mounted path, and the two verbs need
			// different policies.
			authGroup.Group(func(spendGroup chi.Router) {
				spendGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceBilling))
				spendGroup.Mount("/spend-limit", spendLimitCtrl.ReadRoutes())
				// Reads are already authorised above. Writes additionally require
				// full billing authority, applied per-route because chi cannot
				// mount a second router at the same path.
				manageBilling := rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceBilling)
				for _, route := range spendLimitCtrl.WriteRoutePatterns() {
					spendGroup.Method(route.Method, "/spend-limit"+route.Pattern, manageBilling(route.Handler))
				}
			})
			authGroup.Group(func(cockpitGroup chi.Router) {
				doraGate := scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureDORAMetrics)
				wsReadGuard := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)
				reviewReadGuard := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceReviews)
				cockpitGroup.Use(func(next http.Handler) http.Handler {
					accessHandler := wsReadGuard(next)
					gatedHandler := reviewReadGuard(doraGate(next))
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						cleanPath := strings.TrimSuffix(r.URL.Path, "/")
						if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasSuffix(cleanPath, "/cockpit/access") {
							accessHandler.ServeHTTP(w, r)
							return
						}
						gatedHandler.ServeHTTP(w, r)
					})
				})
				cockpitGroup.Mount("/cockpit", cockpitCtrl.Routes())
			})
			authGroup.Group(func(doraGroup chi.Router) {
				doraGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceReviews))
				doraGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureDORAMetrics))
				cockpitCtrl.MountExtendedRoutes(doraGroup)
				doraGroup.Mount("/code-health", cockpitCtrl.CodeHealthRoutes())
				doraGroup.Mount("/productivity", cockpitCtrl.ProductivityRoutes())
			})
			authGroup.Group(func(prMsgGroup chi.Router) {
				prMsgGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
				prMsgGroup.Mount("/pull-request-messages", prMessagesCtrl.Routes())
			})
			authGroup.Group(func(secScanGroup chi.Router) {
				secScanGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceReviews, rbac.ActionUpdate, rbac.ResourceReviews))
				secScanGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureMultiAgentDeliberation))
				secScanGroup.Mount("/security-scans", secScanCtrl.Routes())
			})
			authGroup.Group(func(codeReviewFeatureGroup chi.Router) {
				codeReviewFeatureGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
				codeReviewFeatureGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureMultiAgentDeliberation))
				codeReviewFeatureGroup.Mount("/code-review/custom-agents", customAgentsCtrl.Routes())
				codeReviewFeatureGroup.Mount("/code-review/risk", riskCtrl.Routes())
				codeReviewFeatureGroup.Mount("/business-logic", bizLogicCtrl.Routes())
			})
			authGroup.Group(func(reposGroup chi.Router) {
				reposGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceRepository, rbac.ActionManage, rbac.ResourceRepository))
				reposGroup.Mount("/repos", codeCtrl.Routes())
				reposGroup.Mount("/code-management", codeCtrl.Routes())
			})
			// Assigning and revoking per-user repository access is a
			// member-management action. This mount previously carried no policy
			// guard, so any authenticated viewer or member could grant themselves
			// access to a repository an admin had deliberately restricted
			// (AUDIT_REMEDIATION.md F-15a).
			authGroup.Group(func(permGroup chi.Router) {
				permGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceMembers))
				permGroup.Mount("/permissions", permCtrl.Routes())
			})
			authGroup.Group(func(healthGroup chi.Router) {
				healthGroup.Use(func(next http.Handler) http.Handler {
					readGuard := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)(next)
					writeGuard := rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace)(next)
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodGet || r.Method == http.MethodHead {
							readGuard.ServeHTTP(w, r)
							return
						}
						writeGuard.ServeHTTP(w, r)
					})
				})
				healthGroup.Mount("/health", healthCtrl.Routes())
			})
			authGroup.Group(func(reviewWorkGroup chi.Router) {
				reviewWorkGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceReviews, rbac.ActionUpdate, rbac.ResourceReviews))
				reviewWorkGroup.Mount("/findings", feedCtrl.Routes())
				reviewWorkGroup.Mount("/issues", issuesCtrl.Routes())
			})
			authGroup.With(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)).
				Mount("/workspace", bootstrapCtrl.Routes())
			authGroup.With(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)).
				Get("/onboarding/checklist-status", workspaceCtrl.HandleGetChecklistStatus)
			authGroup.With(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace)).
				Post("/onboarding/checklist-dismiss", workspaceCtrl.HandleDismissChecklist)
			authGroup.Group(func(integReadWriteGroup chi.Router) {
				integReadWriteGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceIntegrations))
				integReadWriteGroup.Mount("/integration", integCtrl.Routes())
				integReadWriteGroup.Mount("/integration-config", integCtrl.ConfigRoutes())
			})
			authGroup.Group(func(orgGroup chi.Router) {
				orgGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
				orgGroup.Mount("/organization", orgCtrl.Routes())
			})
			authGroup.Group(func(tmGroup chi.Router) {
				tmGroup.Use(func(next http.Handler) http.Handler {
					guarded := rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceMembers)(next)
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodGet || r.Method == http.MethodHead {
							next.ServeHTTP(w, r)
							return
						}
						guarded.ServeHTTP(w, r)
					})
				})
				tmGroup.Mount("/team-members", teamCtrl.TeamMembersRoutes())
			})
			authGroup.Group(func(agentGroup chi.Router) {
				agentGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionCreate, rbac.ResourceReviews))
				agentGroup.Mount("/agent", agentCtrl.Routes())
			})
			authGroup.Group(func(wqGroup chi.Router) {
				wqGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceReviews))
				wqGroup.Mount("/workflow-queue", workflowQueueCtrl.Routes())
			})
			authGroup.Group(func(ftGroup chi.Router) {
				ftGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace))
				ftGroup.Route("/finetuning", finetuningCtrl.RegisterRoutes)
			})
			authGroup.Group(func(warehouseGroup chi.Router) {
				warehouseGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace))
				warehouseGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureAuditWarehouse))
				warehouseGroup.Route("/analytics/warehouse", warehouseCtrl.RegisterRoutes)
			})

			// RBAC-protected routes: all workspace roles may list teams; mutations require member management policy
			authGroup.Group(func(teamGroup chi.Router) {
				teamGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceMembers))
				teamGroup.Mount("/teams", teamCtrl.Routes())
				teamGroup.Mount("/team", teamCtrl.Routes())
			})

			// GitHub App handshake read-back. These disclose which GitHub account
			// the caller's workspace is connected as, so they require a session:
			// mounted publicly they were an account-identity oracle, and their
			// previous env/token fallbacks disclosed the platform's own GitHub
			// account to every tenant (AUDIT_REMEDIATION.md F-44). The actual App
			// callback lives at /auth/oauth/github/callback and is unaffected.
			authGroup.Group(func(ghGroup chi.Router) {
				ghGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionManage, rbac.ResourceIntegrations))
				ghGroup.Mount("/github", githubCtrl.Routes())
			})

			authGroup.Group(func(paramGroup chi.Router) {
				readParam := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace)
				writeParam := rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace)
				paramGroup.Use(func(next http.Handler) http.Handler {
					readGuard := readParam(next)
					writeGuard := writeParam(next)
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						isLegacyWrite := strings.HasSuffix(r.URL.Path, "/centralized-config-init") ||
							strings.HasSuffix(r.URL.Path, "/centralized-config-sync")
						if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !isLegacyWrite {
							readGuard.ServeHTTP(w, r)
							return
						}
						writeGuard.ServeHTTP(w, r)
					})
				})
				paramGroup.Mount("/parameters", paramCtrl.Routes())
			})
			// Workspace-level provider configuration holds BYOK credentials and
			// model routing. Repointing it sends every subsequent review's source
			// code to whatever endpoint is configured here, so writes require
			// workspace update authority (owner/admin). Reads are visible to any
			// role holding workspace read, because every member legitimately needs
			// to know which model the workspace uses.
			//
			// This mount previously carried no policy guard, so any authenticated
			// viewer or member could replace the workspace's LLM credentials.
			authGroup.Group(func(orgParamGroup chi.Router) {
				orgParamGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceWorkspace))
				orgParamGroup.Mount("/organization-parameters", orgParamCtrl.ReadRoutes())
				// Reads are already authorised above. Mutations additionally require
				// workspace update authority, applied per-route because chi
				// cannot mount a second router at the same path.
				updateWorkspace := rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace)
				for _, route := range orgParamCtrl.WriteRoutePatterns() {
					orgParamGroup.Method(route.Method, "/organization-parameters"+route.Pattern, updateWorkspace(route.Handler))
				}
			})
			authGroup.Group(func(notifGroup chi.Router) {
				notifGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceWorkspace, rbac.ActionUpdate, rbac.ResourceWorkspace))
				notifGroup.Mount("/notifications", notifCtrl.Routes())
			})

			// RBAC-protected routes: readers (Member/Viewer) may list/browse rules and
			// automations, while mutating actions (create, delete, toggle, status changes,
			// regex/batch dry-run tests) require rule management authority (Admin/Owner).
			// Authoring custom rules and automations additionally requires FeatureCustomRules.
			authGroup.Group(func(rulesGroup chi.Router) {
				rulesGroup.Use(requireReadWritePolicy(rbac.ActionRead, rbac.ResourceRules, rbac.ActionManage, rbac.ResourceRules))
				customRulesGate := scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureCustomRules)
				rulesGroup.Use(func(next http.Handler) http.Handler {
					gated := customRulesGate(next)
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodGet || r.Method == http.MethodHead ||
							strings.HasSuffix(r.URL.Path, "/rules/test") ||
							strings.HasSuffix(r.URL.Path, "/rules/test/batch") {
							next.ServeHTTP(w, r)
							return
						}
						gated.ServeHTTP(w, r)
					})
				})
				rulesGroup.Mount("/rules", rulesCtrl.Routes())
				rulesGroup.Mount("/drixy-rules", drixyRulesCtrl.Routes())
				rulesGroup.Mount("/automations", automationCtrl.Routes())
			})

			// RBAC-protected routes: workspace management requires update permission
			authGroup.Group(func(wsGroup chi.Router) {
				wsGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionUpdate, rbac.ResourceWorkspace))
				wsGroup.Mount("/workspaces", workspaceCtrl.Routes())
				wsGroup.Group(func(auditGroup chi.Router) {
					auditGroup.Use(scandrixMiddleware.RequireFeature(cfg.EntitlementResolver(), license.FeatureAuditWarehouse))
					auditGroup.Mount("/workspaces/{workspaceId}/audit-logs", auditCtrl.Routes())
				})
			})

			// RBAC-protected routes: integrations require manage permission
			authGroup.Group(func(integGroup chi.Router) {
				integGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceIntegrations))
				integGroup.Mount("/integrations", integCtrl.Routes())
			})

			// RBAC-protected routes: license seat allocation allows Owner & Admin
			// (matching RoleGuard and UI delegation), while billing mutations remain Owner-only.
			authGroup.Group(func(seatGroup chi.Router) {
				seatGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceMembers))
				seatGroup.Mount("/license", licCtrl.Routes())
			})
			authGroup.Group(func(billingGroup chi.Router) {
				readBilling := rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceBilling)
				manageBilling := rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceBilling)
				billingGroup.Use(func(next http.Handler) http.Handler {
					readGuard := readBilling(next)
					manageGuard := manageBilling(next)
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						isReadOnly := r.Method == http.MethodGet ||
							r.Method == http.MethodHead ||
							strings.HasSuffix(r.URL.Path, "/trial/start")
						if isReadOnly {
							readGuard.ServeHTTP(w, r)
							return
						}
						manageGuard.ServeHTTP(w, r)
					})
				})
				billingGroup.Mount("/billing", billingCtrl.ProtectedRoutes())
			})
			authGroup.Group(func(creditsGroup chi.Router) {
				creditsGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionRead, rbac.ResourceBilling))
				creditsGroup.Get("/credits/balance", billingCtrl.HandleGetCreditBalance)
				creditsGroup.Get("/credits/charges", billingCtrl.HandleGetCreditCharges)
				creditsGroup.Get("/credits/auto-topup", billingCtrl.HandleGetCreditAutoTopUp)
			})
			authGroup.Group(func(creditsManageGroup chi.Router) {
				creditsManageGroup.Use(rbac.RequirePolicy(policyEngine, rbac.ActionManage, rbac.ResourceBilling))
				creditsManageGroup.Post("/credits/checkout", billingCtrl.HandleCreateCreditCheckout)
				creditsManageGroup.Post("/credits/verify", billingCtrl.HandleVerifyCreditCheckout)
				creditsManageGroup.Put("/credits/auto-topup", billingCtrl.HandleUpdateCreditAutoTopUp)
				creditsManageGroup.Post("/credits/payment-method/checkout", billingCtrl.HandleCreateCreditPaymentMethodCheckout)
				creditsManageGroup.Delete("/credits/payment-method", billingCtrl.HandleRemoveCreditPaymentMethod)
			})
		})
	}

	// ═══════════════════════════════════════════════════════════════
	// 8. REST V1 & ROOT COMPATIBILITY MOUNT (Dual-route path binding)
	// ═══════════════════════════════════════════════════════════════

	// Mount on /api/v1 (standard REST spec) and root / (for Next.js frontend dashboard proxy compatibility)
	r.Route("/api/v1", mountAPIRoutes)
	mountAPIRoutes(r)

	return r
}
