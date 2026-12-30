package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"github.com/scandrix/backend/internal/analytics/pricing"
	analyticsRepo "github.com/scandrix/backend/internal/analytics/repository"
	"github.com/scandrix/backend/internal/analytics/spendlimit"
	"github.com/scandrix/backend/internal/analytics/usage"
	"github.com/scandrix/backend/internal/api/controllers"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"

	"github.com/scandrix/backend/internal/auth/oauth"

	"github.com/scandrix/backend/internal/cache/limiter"

	centinfra "github.com/scandrix/backend/internal/centralizedconfig/infrastructure"

	corelog "github.com/scandrix/backend/internal/core/log"
	"github.com/scandrix/backend/internal/database"

	"github.com/scandrix/backend/internal/enterprise/rbac"

	"github.com/scandrix/backend/internal/ide"
	"github.com/scandrix/backend/internal/integrations/zoho"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"

	"github.com/scandrix/backend/internal/organization"

	"github.com/scandrix/backend/internal/review/artifacts"

	"github.com/scandrix/backend/internal/review/gates"

	drixyModules "github.com/scandrix/backend/internal/rules/drixy/modules"

	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/security/kms"

	apiservices "github.com/scandrix/backend/internal/api/services"
	webhookControllers "github.com/scandrix/backend/internal/webhooks/controllers"
	"github.com/scandrix/backend/internal/webhooks/ingestion"

	"github.com/scandrix/backend/internal/platform/ipintel"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════

// routerDeps holds all wired controllers, handlers, and resolvers mounted by BuildRouter.
type routerDeps struct {
	authCtrl                  *controllers.AuthController
	publicTryCtrl             *controllers.PublicTryController
	ideAuthHandler            *ide.AuthHandler
	ideReviewHandler          *ide.ReviewHandler
	billingCtrl               *controllers.BillingController
	platformCtrl              *controllers.WorkspacePlatformController
	qstashCallbackHandler     http.HandlerFunc
	cfWorkflowCallbackHandler http.HandlerFunc
	gitWebhookHandler         *ingestion.IngestionHandler
	pmWebhookCtrl             *webhookControllers.PMWebhooksController
	botActionsCtrl            *webhookControllers.BotActionsController
	chatOpsCtrl               *controllers.ChatOpsController
	secV2Ctrl                 *controllers.SecurityV2Controller
	gateStore                 gates.GateStore
	artifactStore             artifacts.ArtifactStore
	scmResolver               *apiservices.SCMContextResolver
	drixyModule               *drixyModules.DrixyRulesModule
	secDispatcher             *apiservices.DeepScanDispatcher
	tunnelCtrl                *controllers.TunnelController
	systemCtrl                *controllers.SystemController
	skillsCtrl                *controllers.SkillsController
	userCtrl                  *controllers.UserController
	teamCtrl                  *controllers.TeamController
	capsCtrl                  *controllers.CapabilitiesController
	prCtrl                    *controllers.PullRequestController
	explainCtrl               *controllers.ExplainController
	planCtrl                  *controllers.PlanController
	triageCtrl                *controllers.TriageController
	verifyCtrl                *controllers.VerifyController
	reportsCtrl               *controllers.AnalyticsReportsController
	analyticsSuiteCtrl        *controllers.AnalyticsSuiteController
	userLogCtrl               *controllers.UserLogController
	ssoConfigCtrl             *controllers.SSOConfigController
	paramCtrl                 *controllers.ParametersController
	reviewCtrl                *controllers.ReviewController
	usageCtrl                 *controllers.UsageController
	spendLimitCtrl            *controllers.SpendLimitController
	cockpitCtrl               *controllers.CockpitController
	prMessagesCtrl            *controllers.PullRequestMessagesController
	secScanCtrl               *controllers.SecurityScanController
	customAgentsCtrl          *controllers.CustomAgentsController
	riskCtrl                  *controllers.RiskAssessmentController
	bizLogicCtrl              *controllers.BusinessLogicController
	codeCtrl                  *controllers.CodeManagementController
	permCtrl                  *controllers.PermissionsController
	healthCtrl                *controllers.WebhookHealthController
	feedCtrl                  *controllers.FeedbackController
	issuesCtrl                *controllers.IssuesController
	issuesIntelCtrl           *controllers.IssuesIntelController
	gatesAndRelCtrl           *controllers.GatesAndReleasesController
	fixCommitsCtrl            *controllers.FixCommitsController
	kmsCtrl                   *controllers.KMSController
	bootstrapCtrl             *controllers.BootstrapController
	workspaceCtrl             *controllers.WorkspaceController
	integCtrl                 *controllers.IntegrationController
	orgCtrl                   *controllers.OrganizationController
	agentCtrl                 *controllers.AgentController
	workflowQueueCtrl         *controllers.WorkflowQueueController
	finetuningCtrl            *controllers.FineTuningController
	warehouseCtrl             *controllers.WarehouseController
	apiKeysCtrl               *controllers.APIKeysController
	webhookSubsCtrl           *controllers.WebhookSubscriptionsController
	githubCtrl                *controllers.GitHubController
	orgParamCtrl              *controllers.OrganizationParametersController
	notifCtrl                 *controllers.NotificationController
	rulesCtrl                 *controllers.RulesController
	automationCtrl            *controllers.AutomationController
	auditCtrl                 *controllers.AuditController
	licCtrl                   *controllers.LicenseController
}

type routerWiringContext struct {
	authRepo              controllers.AuthRepository
	dbClient              *database.Client
	llmGw                 *llm.Gateway
	kmsStore              kms.BindingStore
	kmsRouter             *kms.TenantKMSRouter
	runtimeEnv            string
	orgModule             *organization.OrganizationModule
	spendLimitCfgSvc      *spendlimit.SpendLimitConfigService
	configureSpendLimitUC *spendlimit.ConfigureSpendLimitUseCase
	getSpendLimitConfigUC *spendlimit.GetSpendLimitConfigUseCase
}

func buildRouterDeps(cfg RouterConfig, corsCfg scandrixMiddleware.CORSConfig, policyEngine *rbac.PolicyEngine, tierLimiter *scandrixMiddleware.TierAwareRateLimiter) *routerDeps {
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
	// does not exhaust the PostgreSQL connection pool.
	revocationMemCache := limiter.NewBoundedCache(limiter.BoundedCacheConfig{MaxEntries: 16384})
	identityMemCache := limiter.NewBoundedCache(limiter.BoundedCacheConfig{MaxEntries: 8192})
	var (
		revocationSF singleflight.Group
		identitySF   singleflight.Group
	)
	if cfg.RegisterShutdown != nil {
		cfg.RegisterShutdown(func(context.Context) error {
			revocationMemCache.Stop()
			identityMemCache.Stop()
			return nil
		})
	}

	if cfg.AuthService != nil && authRepo != nil {
		cfg.AuthService.SetRevocationChecker(func(rctx context.Context, userID uuid.UUID, issuedAt int64) bool {
			cacheKey := userID.String() + ":" + strconv.FormatInt(issuedAt, 10)
			if item, ok := revocationMemCache.Get(rctx, cacheKey); ok {
				if revoked, valid := item.(bool); valid {
					return revoked
				}
				revocationMemCache.Delete(cacheKey)
			}

			// Singleflight coalesces concurrent revocation cache misses across dashboard widgets
			// so a cache expiry triggers one DB query instead of starving the pool.
			v, _, _ := revocationSF.Do(cacheKey, func() (any, error) {
				if item, ok := revocationMemCache.Get(rctx, cacheKey); ok {
					if revoked, valid := item.(bool); valid {
						return revoked, nil
					}
				}
				if cfg.CacheClient != nil {
					redisKey := "auth:revoked:" + cacheKey
					if val, err := cfg.CacheClient.Get(rctx, redisKey); err == nil {
						rev := val == "1"
						revocationMemCache.Set(rctx, cacheKey, rev, 15*time.Second)
						return rev, nil
					}
				}

				checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(rctx), 10*time.Second)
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
				revocationMemCache.Set(rctx, cacheKey, revoked, ttlMem)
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
			if item, ok := identityMemCache.Get(rctx, memKey); ok {
				if profile, valid := item.(*models.AccountProfile); valid && profile != nil {
					return profile, nil
				}
				identityMemCache.Delete(memKey)
			}

			v, err, _ := identitySF.Do(memKey, func() (any, error) {
				if item, ok := identityMemCache.Get(rctx, memKey); ok {
					if profile, valid := item.(*models.AccountProfile); valid && profile != nil {
						return profile, nil
					}
				}
				if cfg.CacheClient != nil {
					redisKey := "auth:identity:" + memKey
					if val, err := cfg.CacheClient.Get(rctx, redisKey); err == nil && val != "" {
						var prof models.AccountProfile
						if err := json.Unmarshal([]byte(val), &prof); err == nil && prof.ID != uuid.Nil {
							identityMemCache.Set(rctx, memKey, &prof, 15*time.Second)
							return &prof, nil
						}
					}
				}

				valCtx, valCancel := context.WithTimeout(context.WithoutCancel(rctx), 10*time.Second)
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
					if workspaceID == uuid.Nil {
						return nil, errors.New("user has no active workspace")
					}
				}

				targetWS := uuid.Nil
				targetRole := userRole
				if workspaceID != uuid.Nil && (userOrgID == nil || workspaceID != *userOrgID) {
					type workspaceMembershipReader interface {
						ListUserWorkspaces(ctx context.Context, userID uuid.UUID, email string) ([]database.UserWorkspaceOption, error)
					}
					mr, ok := authRepo.(workspaceMembershipReader)
					if !ok || mr == nil {
						return nil, errors.New("user does not belong to workspace")
					}
					mCtx, mCancel := context.WithTimeout(context.WithoutCancel(rctx), 5*time.Second)
					memberships, mErr := mr.ListUserWorkspaces(mCtx, userUUID, userEmail)
					mCancel()
					if mErr != nil {
						return nil, mErr
					}
					for _, m := range memberships {
						if m.ID == workspaceID {
							targetWS = m.ID
							targetRole = m.Role
							break
						}
					}
					if targetWS == uuid.Nil {
						return nil, errors.New("user does not belong to workspace")
					}
				} else {
					targetWS = *userOrgID
				}

				wsCtx, wsCancel := context.WithTimeout(context.WithoutCancel(rctx), 5*time.Second)
				ws, err := authRepo.GetWorkspaceByID(wsCtx, targetWS)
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
					WorkspaceID: targetWS,
					Email:       userEmail,
					Role:        rbac.MapDatabaseRole(targetRole),
				}

				identityMemCache.Set(rctx, memKey, profile, 15*time.Second)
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
		cfg.AuthService.SetAPIKeyValidator(func(rctx context.Context, hashedKey string) (*auth.APIKeyIdentity, error) {
			if cfg.Repo == nil {
				return nil, errors.New("API key store unavailable")
			}
			valCtx, cancel := context.WithTimeout(context.WithoutCancel(rctx), 5*time.Second)
			defer cancel()
			keyRec, kErr := cfg.Repo.VerifyTeamCLIKeyByHash(valCtx, hashedKey)
			if kErr != nil || keyRec == nil || keyRec.WorkspaceID == nil || *keyRec.WorkspaceID == uuid.Nil {
				return nil, errors.New("invalid or expired API key")
			}
			var scopes []string
			if len(keyRec.Config) > 0 {
				var keyCfg struct {
					Scopes []string `json:"scopes"`
				}
				if json.Unmarshal(keyRec.Config, &keyCfg) == nil && len(keyCfg.Scopes) > 0 {
					scopes = keyCfg.Scopes
				}
			}
			return &auth.APIKeyIdentity{
				KeyID:       keyRec.ID,
				WorkspaceID: *keyRec.WorkspaceID,
				Name:        keyRec.Name,
				KeyPrefix:   keyRec.KeyPrefix,
				Scopes:      scopes,
			}, nil
		})
	} else if cfg.AuthService != nil {
		slog.Warn("no repository available: access-token revocation cannot be enforced, tokens will be accepted without a revocation check")
	}

	authCtrl := controllers.NewAuthController(cfg.AuthService, authRepo)
	authCtrl.SetDomainVerificationStore(cfg.Repo)
	if cfg.CacheClient != nil {
		authCtrl.WithRedis(cfg.CacheClient.Raw())
	}
	authCtrl.SetAllowedOrigins(corsCfg.AllowedOrigins)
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
	if cfg.HelpdeskService != nil {
		authCtrl.SetHelpdeskTokenService(cfg.HelpdeskService)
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
	if cfg.IPInspector != nil {
		if bdc, ok := cfg.IPInspector.(*ipintel.BigDataCloudClient); ok && bdc != nil {
			bdc.SetCacheClient(cfg.CacheClient)
		}
		authCtrl.SetIPInspector(cfg.IPInspector)
	} else {
		bdc := ipintel.NewBigDataCloudClientFromEnv()
		bdc.SetCacheClient(cfg.CacheClient)
		if bdc.IsEnabled() {
			authCtrl.SetIPInspector(bdc)
		}
	}
	if cfg.CacheClient != nil {
		authCtrl.SetCacheClient(cfg.CacheClient)
	}
	if cfg.Repo != nil {
		authCtrl.SetTrialStarter(cfg.Repo)
		authCtrl.SetDomainVerificationStore(cfg.Repo)
	}
	authCtrl.WithSSOGuards(policyEngine, cfg.EntitlementResolver(), scandrixMiddleware.LoadStepUpMaxAgeFromEnv())

	reviewCtrl := controllers.NewReviewController(reviewRepo, cfg.Orchestrator, cfg.StreamHub)
	reviewCtrl.SetTokenRotator(cfg.GitHubTokenRotator)
	rulesCtrl := controllers.NewRulesController(cfg.Evaluator, rulesRepos...)
	ideCfg := ide.ConfigFromEnv()
	ideAuthHandler := ide.NewAuthHandler(cfg.Repo, cfg.AuthService, cfg.CacheClient, ideCfg)
	ideReviewHandler := ide.NewReviewHandler(cfg.Repo, cfg.CacheClient, ideCfg)

	var dbClient *database.Client
	if cfg.Repo != nil {
		dbClient = cfg.Repo.Client()
	}
	var llmGw *llm.Gateway
	if cfg.Orchestrator != nil {
		llmGw = cfg.Orchestrator.LLMGateway()
	}

	drixyModule := drixyModules.NewDrixyRulesModule(drixyModules.DrixyRulesModuleConfig{
		DatabaseClient: dbClient,
		LLMGateway:     llmGw,
	})
	_ = drixyModule.RulesController
	_ = drixyModule.RuleLikeController
	var pool *pgxpool.Pool
	if cfg.Repo != nil && cfg.Repo.Client() != nil {
		pool = cfg.Repo.Client().Pool
	}
	var (
		kmsStore  kms.BindingStore
		kmsRouter *kms.TenantKMSRouter
	)
	if cfg.Repo != nil && cfg.Repo.Client() != nil {
		kmsStore = database.NewPgKMSBindingStore(cfg.Repo.Client())
	}
	runtimeEnv := cfg.Environment
	if strings.TrimSpace(runtimeEnv) == "" {
		runtimeEnv = os.Getenv("APP_ENV")
	}
	kmsFallback, kmsErr := kms.NewFallbackMasterKeyFromEnv(runtimeEnv)
	if kmsErr != nil {
		slog.Warn("Platform KMS fallback unavailable", "error", kmsErr)
	}
	kmsRouter = kms.NewTenantKMSRouter(kmsStore, kmsFallback, kms.NewCloudProviderFromEnv)
	if cfg.Repo != nil {
		cfg.Repo.SetTenantKMSRouter(kmsRouter)
	}
	byok.SetTenantKMSRouter(kmsRouter)

	orgModule := organization.NewOrganizationModule(pool, nil, organization.ModuleConfig{
		EmailSender: cfg.Mailer,
		AppBaseURL:  cfg.AppBaseURL,
		KMSRouter:   kmsRouter,
	})

	// Token Analytics & Pricing Engine
	pricingCatalog := pricing.NewTokenPricingCatalog()
	pricingResolver := pricing.NewPricingResolver(pricingCatalog)
	modelCostCalc := pricing.NewModelCostCalculator(pricingResolver)

	tokenUsageRepo := analyticsRepo.NewTokenUsageRepository(pricingResolver).WithDatabase(dbClient)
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
		)
	teamCtrl.SetCacheClient(cfg.CacheClient)
	var apiKeyStore controllers.TeamCLIKeyStore
	var webhookSubStore controllers.OutboundWebhookSubscriptionStore
	if cfg.Repo != nil {
		apiKeyStore = cfg.Repo
		webhookSubStore = cfg.Repo
	}
	apiKeysCtrl := controllers.NewAPIKeysController(apiKeyStore)
	webhookSubsCtrl := controllers.NewWebhookSubscriptionsController(webhookSubStore)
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
	orgParamCtrl := controllers.NewOrganizationParametersController(orgParamRepo).WithKMSRouter(kmsRouter).WithUseCases(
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
	var sandboxKS *e2b.KillSwitchController
	if cfg.CacheClient != nil {
		sandboxKS = e2b.NewKillSwitchController(cfg.CacheClient.Raw(), cfg.Environment)
	}
	integCtrl := controllers.NewIntegrationController(integRepo)
	integCtrl.SetCacheClient(cfg.CacheClient)
	integCtrl.SetKillSwitchController(sandboxKS)
	permCtrl := controllers.NewPermissionsController(cfg.Repo)
	capsCtrl := controllers.NewCapabilitiesController(cfg.EntitlementResolver())
	capsCtrl.SetCacheClient(cfg.CacheClient)
	deskClient := cfg.ZohoDeskClient
	if deskClient == nil {
		deskClient = zoho.NewDeskClientFromEnv()
	}
	licCtrl := controllers.NewLicenseController(licRepo).
		WithVerifier(cfg.LicenseManager).
		WithResolver(cfg.EntitlementResolver()).
		WithMailer(cfg.Mailer, cfg.AppBaseURL).
		WithZohoDesk(deskClient)
	licCtrl.SetCacheClient(cfg.CacheClient)
	licCtrl.SetOnTierChanged(func(wsID uuid.UUID) {
		if tierLimiter != nil {
			tierLimiter.Invalidate(wsID)
		}
	})
	healthCtrl := controllers.NewWebhookHealthController(healthRepo)
	notifCtrl := controllers.NewNotificationController(notifRepo).WithDatabase(cfg.Repo).WithMailer(cfg.Mailer)
	if cfg.CacheClient != nil {
		notifCtrl.WithRedis(cfg.CacheClient.Raw())
	}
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
	platformCtrl := controllers.NewWorkspacePlatformController(cfg.Repo)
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
		WithKillSwitch(sandboxKS).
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

	d := &routerDeps{
		authCtrl:         authCtrl,
		ideAuthHandler:   ideAuthHandler,
		ideReviewHandler: ideReviewHandler,
		reviewCtrl:       reviewCtrl,
		rulesCtrl:        rulesCtrl,
		drixyModule:      drixyModule,
		workspaceCtrl:    workspaceCtrl,
		usageCtrl:        usageCtrl,
		teamCtrl:         teamCtrl,
		apiKeysCtrl:      apiKeysCtrl,
		webhookSubsCtrl:  webhookSubsCtrl,
		codeCtrl:         codeCtrl,
		paramCtrl:        paramCtrl,
		orgParamCtrl:     orgParamCtrl,
		integCtrl:        integCtrl,
		permCtrl:         permCtrl,
		capsCtrl:         capsCtrl,
		licCtrl:          licCtrl,
		healthCtrl:       healthCtrl,
		notifCtrl:        notifCtrl,
		feedCtrl:         feedCtrl,
		issuesCtrl:       issuesCtrl,
		automationCtrl:   automationCtrl,
		billingCtrl:      billingCtrl,
		platformCtrl:     platformCtrl,
		pmWebhookCtrl:    pmWebhookCtrl,
		botActionsCtrl:   botActionsCtrl,
		finetuningCtrl:   finetuningCtrl,
		warehouseCtrl:    warehouseCtrl,
		auditCtrl:        auditCtrl,
		githubCtrl:       githubCtrl,
		orgCtrl:          orgCtrl,
		bootstrapCtrl:    bootstrapCtrl,
	}
	wctx := &routerWiringContext{
		authRepo:              authRepo,
		dbClient:              dbClient,
		llmGw:                 llmGw,
		kmsStore:              kmsStore,
		kmsRouter:             kmsRouter,
		runtimeEnv:            runtimeEnv,
		orgModule:             orgModule,
		spendLimitCfgSvc:      spendLimitCfgSvc,
		configureSpendLimitUC: configureSpendLimitUC,
		getSpendLimitConfigUC: getSpendLimitConfigUC,
	}
	wireFeatureAndWebhookDeps(cfg, policyEngine, d, wctx)
	return d
}
