package main

import (
	"context"
	"fmt"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/scandrix/backend/internal/api"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/core/observability"
	"github.com/scandrix/backend/internal/cron"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/retention"
	"github.com/scandrix/backend/internal/enterprise/scim"
	"github.com/scandrix/backend/internal/ide"
	"github.com/scandrix/backend/internal/integrations/pm"
	"github.com/scandrix/backend/internal/integrations/zoho"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/notifications"
	azuredevops "github.com/scandrix/backend/internal/platform/azuredevops"
	bitbucket "github.com/scandrix/backend/internal/platform/bitbucket"
	contracts "github.com/scandrix/backend/internal/platform/domain/contracts"
	forgejo "github.com/scandrix/backend/internal/platform/forgejo"
	github "github.com/scandrix/backend/internal/platform/github"
	gitlab "github.com/scandrix/backend/internal/platform/gitlab"
	"github.com/scandrix/backend/internal/platform/ipintel"
	"github.com/scandrix/backend/internal/realtime"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/internal/telemetry"
	"github.com/scandrix/backend/internal/try"
	"github.com/scandrix/backend/internal/workflows"
	"github.com/scandrix/backend/pkg/models"
)

func main() {
	// Load local .env cascade before initializing Axiom/OTLP loggers and tracers.
	config.LoadEnvFiles()

	// ═══════════════════════════════════════════════════════════════
	// 1. LOGGING & INITIALIZATION (Monolithic server bootstrap)
	// ═══════════════════════════════════════════════════════════════
	logger, shutdownLogs := telemetry.NewConfiguredJSONLogger("scandrix-server", &slog.HandlerOptions{Level: slog.LevelInfo})
	slog.SetDefault(logger)

	slog.Info("Starting Scandrix Unified Enterprise Server (Monolithic mode)")
	batchSpanProc := observability.InitGlobalTracerFromEnv("scandrix-server")

	// ═══════════════════════════════════════════════════════════════
	// 2. CONFIGURATION & RUNTIME CONTEXT (Environment loading & context)
	// ═══════════════════════════════════════════════════════════════
	cfg, err := config.Load()
	if err != nil {
		slog.Error("Configuration error", "error", err)
		os.Exit(1)
	}
	if err := apiservices.ValidateSecurityBootstrap(cfg); err != nil {
		slog.Error("Startup security configuration error", "error", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	telemetry.StartHeartbeatLoop(ctx, "server", os.Getenv("API_BETTERSTACK_HEARTBEAT_ERROR_RATE_URL"), 60*time.Second)
	shutdownMetrics := telemetry.StartGrafanaMetricsPusher(ctx, "scandrix-server", 60*time.Second)

	// ═══════════════════════════════════════════════════════════════
	// 3. PERSISTENCE & REPOSITORY (Database connection & repository)
	// ═══════════════════════════════════════════════════════════════
	dbClient, err := database.NewClient(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("Database connection failed", "error", err)
		os.Exit(1)
	}
	defer dbClient.Close()
	repo := database.NewRepository(dbClient)

	// ═══════════════════════════════════════════════════════════════
	// 4. DISTRIBUTED CACHING & REDIS (Locking, session cache & rate limiting)
	// ═══════════════════════════════════════════════════════════════
	var cacheClient *cache.Client
	if cfg.RedisURL != "" {
		rc, err := cache.NewClient(ctx, cfg.RedisURL)
		if err != nil {
			slog.Warn("Redis connection deferred", "error", err)
		} else {
			defer rc.Close()
			cacheClient = rc
			slog.Info("Redis connection pool initialized for distributed caching & rate limiting")
		}
	}

	// ═══════════════════════════════════════════════════════════════
	// 5. ENTERPRISE DOMAIN SERVICES (Auth, Review, LLM, Rules & SCIM)
	// ═══════════════════════════════════════════════════════════════
	authenticator, authErr := auth.NewAuthenticatorWithConfig(auth.AuthenticatorConfig{
		JWTSecret:          cfg.JWTSecret,
		PrivateKeyPEMOrRaw: cfg.JWTPrivateKey,
		KeyID:              cfg.JWTKeyID,
		PublicKeysRaw:      cfg.JWTPublicKeys,
		AllowLegacyHS256:   cfg.JWTAllowLegacyHS256,
	})
	if authErr != nil {
		slog.Error("Invalid JWT signing configuration; refusing to start", "error", authErr)
		os.Exit(1)
	}
	streamHub := review.NewStreamHub()
	if cacheClient != nil {
		streamHub.SetRedisClient(cacheClient)
	}
	if rtMirror := realtime.NewNeonReviewMirror(cfg.NeonRealtimeURL, realtime.NewPgReviewEventWriter(dbClient)); rtMirror != nil {
		streamHub.SetRealtimeMirror(rtMirror)
		defer rtMirror.Close()
		slog.Info("Neon Realtime stream mirror attached to unified server")
	}
	artifactStorage, storageErr := storage.BuildS3Storage(storage.S3Config{
		Endpoint:        cfg.S3Endpoint,
		Region:          cfg.S3Region,
		Bucket:          cfg.S3Bucket,
		AccessKeyID:     cfg.S3AccessKeyID,
		SecretAccessKey: cfg.S3SecretAccessKey,
		ForcePathStyle:  cfg.S3ForcePathStyle,
	})
	if storageErr != nil {
		slog.Error("Artifact S3 storage initialization warning", "error", storageErr)
	}

	avatarStorage := storage.BuildAvatarStorage(storage.AvatarStorageConfig{
		NeonStorageBucket:          cfg.NeonStorageBucket,
		NeonStorageEndpoint:        cfg.NeonStorageEndpoint,
		NeonStorageRegion:          cfg.NeonStorageRegion,
		NeonStorageAccessKeyID:     cfg.NeonStorageAccessKeyID,
		NeonStorageSecretAccessKey: cfg.NeonStorageSecretAccessKey,
		NeonStorageUseCase:         cfg.NeonStorageUseCase,
	})
	var shutdownHooks []func(context.Context) error
	if closer, ok := avatarStorage.(interface{ Close(context.Context) error }); ok {
		shutdownHooks = append(shutdownHooks, closer.Close)
	}
	aiGateway := apiservices.BuildLLMGatewayFromConfig(cfg)
	evaluator, _ := rules.NewEvaluator(rules.DefaultCatalog())
	orchestrator := review.NewOrchestrator(repo, aiGateway, artifactStorage, evaluator)
	if cfSearchProv, cfErr := docdiscovery.NewCloudflareAISearchProvider(docdiscovery.CloudflareAISearchConfig{
		AccountID: cfg.CloudflareAIAccountID,
		Zone:      cfg.CloudflareAISearchZone,
		Namespace: cfg.CloudflareAISearchNamespace,
		Instance:  cfg.CloudflareAISearchInstance,
		APIToken:  cfg.CloudflareAISearchAPIToken,
	}); cfErr == nil && cfSearchProv != nil {
		docCache := docdiscovery.NewDocSearchCache(0)
		docCache.PreloadStandardLibraryDocs()
		orchestrator.SetDocSearchService(docdiscovery.NewDocumentationSearchService(cfSearchProv, docCache, nil))
		slog.Info("Cloudflare AI Search documentation provider attached to unified server")
	}
	if wfClient, wfErr := workflows.NewCloudflareClient(workflows.Config{
		AccountID:      cfg.CloudflareAIAccountID,
		WorkflowName:   cfg.CloudflareWorkflowName,
		APIToken:       workflows.SelectAPIToken(cfg.CloudflareAISearchAPIToken, cfg.CloudflareAIAPIToken, cfg.CloudflareQueuesToken),
		CallbackSecret: cfg.CloudflareWorkflowCallbackSecret,
	}); wfErr == nil && wfClient != nil {
		orchestrator.SetWorkflowClient(wfClient)
		slog.Info("Cloudflare Workflows durable client attached to unified server", "workflow", cfg.CloudflareWorkflowName)
	}
	orchestrator.SetStreamHub(streamHub)
	orchestrator.SetSkillsDir(review.ResolveDefaultSkillsDir())
	orchestrator.SetAgentRunnerFactory(review.NewSlotAgentRunnerFactory(aiGateway))

	// Initialize Sandbox Subsystem & MicroVM Pool
	var semRedis redis.UniversalClient
	if cacheClient != nil && cacheClient.Raw() != nil {
		semRedis = cacheClient.Raw()
	}
	sandboxKillSwitch := e2b.NewKillSwitchController(semRedis, string(cfg.Environment))
	sandboxProvider := sandbox.NewSandboxProviderFromConfigWithKillSwitch(cfg, sandboxKillSwitch)
	// The repository takes the Client, not the raw Pool: sandbox lease work runs
	// as a background job with no tenant, so every query must go through
	// ExecAsSystem and carry the RLS system-worker flag.
	sandboxRepo := lease.NewPgSandboxLeaseRepository(dbClient)
	sandboxLeaseMgr := lease.NewSandboxLeaseManager(sandboxProvider, sandboxRepo, cfg)
	sandboxLeaseMgr.SetSemaphore(lease.NewRedisSandboxSemaphore(semRedis, lease.SemaphoreConfigFromConfig(cfg)))
	sandboxReaper := lease.NewSandboxLeaseReaper(sandboxRepo, cfg)
	sandbox.AttachLeaseReaperHooks(sandboxReaper, sandboxProvider)
	orchestrator.SetSandboxLeaseManager(sandboxLeaseMgr)

	autoTicketMgr := pm.NewAutoTicketManager(repo, nil)
	orchestrator.SetAutoTicketManager(autoTicketMgr)
	scimService := scim.NewSCIMService(repo)
	// A dedicated SCIM token, never the application's JWT signing secret. The
	// secret signs sessions for every tenant, so using it as a provisioning
	// credential would hand SCIM access to anyone who could read the config.
	//
	// This is only the single-tenant self-hosted fallback. The per-workspace
	// token issued through IssueToken is authoritative and is what a
	// multi-tenant deployment resolves against.
	if cfg.SCIMBearerToken != "" {
		scimService.SetBearerToken(cfg.SCIMBearerToken)
	} else {
		slog.Warn("SCIM_BEARER_TOKEN is not set; only per-workspace SCIM tokens will be accepted")
	}

	// ═══════════════════════════════════════════════════════════════
	// 6. INTEGRATIONS & OUTBOUND SERVICES (OAuth, Mailer & Billing)
	// ═══════════════════════════════════════════════════════════════
	googleRedirect := cfg.GoogleOAuthRedirectURI
	if googleRedirect == "" && cfg.APIPublicURL != "" {
		googleRedirect = strings.TrimRight(cfg.APIPublicURL, "/") + "/api/v1/auth/oauth/google/callback"
	}
	oauthService := oauth.NewOAuthService(
		oauth.ProviderConfig{
			ClientID:     cfg.GitHubOAuthClientID,
			ClientSecret: cfg.GitHubOAuthClientSecret,
			RedirectURI:  cfg.GitHubOAuthRedirectURI,
		},
		oauth.ProviderConfig{
			ClientID:     cfg.GitLabOAuthClientID,
			ClientSecret: cfg.GitLabOAuthClientSecret,
			RedirectURI:  cfg.GitLabOAuthRedirectURI,
		},
		oauth.ProviderConfig{
			ClientID:     cfg.BitbucketOAuthClientID,
			ClientSecret: cfg.BitbucketOAuthClientSecret,
			RedirectURI:  cfg.BitbucketOAuthRedirectURI,
		},
	).WithGoogle(oauth.ProviderConfig{
		ClientID:     cfg.GoogleOAuthClientID,
		ClientSecret: cfg.GoogleOAuthClientSecret,
		RedirectURI:  googleRedirect,
	})
	emailSender := mailer.NewSenderFromConfig(cfg)
	if smtpSender, ok := emailSender.(*mailer.SMTPSender); ok {
		pubURL := cfg.APIPublicURL
		if pubURL == "" {
			pubURL = cfg.AppBaseURL
		}
		smtpSender.ConfigureUnsubscribe(repo, cfg.JWTSecret, pubURL)
		smtpSender.ConfigureDeadLetter(repo)
	}

	notifEngine := notifications.BuildConfiguredEngineForRepo(cfg, repo, cacheClient.RawClient(), nil)
	if notifEngine != nil {
		orchestrator.SetNotificationService(notifEngine.Service)
	}

	budgetLimiter := llm.NewTokenBudgetLimiter()
	budgetLimiter.SetFailClosed(cfg.Environment == config.EnvProduction)
	if cacheClient != nil {
		budgetLimiter.SetRedisClient(cacheClient.RawClient(), cfg.Environment == config.EnvProduction)
	}
	billingService := razorpay.NewBillingService(repo, budgetLimiter, emailSender, cfg.AppBaseURL, cfg.RazorpayKeyID, cfg.RazorpayKeySecret, cfg.RazorpayWebhookSecret)

	helpdeskEnabled := cfg.ZohoDeskOrgID != "" || cfg.ZohoDeskClientID != "" || strings.EqualFold(strings.TrimSpace(os.Getenv("HELPDESK_SSO_ENABLED")), "true")
	helpdeskService, err := auth.ResolveHelpdeskTokenService(
		cfg.Environment == config.EnvProduction,
		cfg.Environment == config.EnvStaging,
		cfg.HelpdeskJWTPrivateKeyPEM,
		helpdeskEnabled,
		"scandrix-server",
	)
	if err != nil {
		slog.Error("Failed initializing Helpdesk SSO service", "error", err)
		os.Exit(1)
	}

	// ═══════════════════════════════════════════════════════════════
	// 7. MASTER ROUTER & HTTP SERVER BINDING (API routes & port listener)
	// ═══════════════════════════════════════════════════════════════
	// The monolithic server is the default container entrypoint, so it must
	// enforce licensing exactly like cmd/api does. A malformed public key or an
	// unverifiable token fails boot here rather than letting the default image
	// run unlicensed behind its gates.
	licenseManager, err := license.NewManagerFromEnv()
	if err != nil {
		slog.Error("Enterprise license configuration is invalid; refusing to start", "error", err)
		os.Exit(1)
	}
	if ent := licenseManager.Entitlement(); ent.Tier != license.TierCommunity {
		slog.Info("Enterprise license loaded",
			"tier", string(ent.Tier),
			"seats", ent.SeatLimit(),
			"repos", ent.RepoLimit(),
			"expires_at", ent.ExpiresAt.UTC().Format(time.RFC3339),
			"key_id", entKeyID(licenseManager),
			"rotation_ring", licenseManager.VerificationKeyIDs())
	}

	// Same tenant binding as cmd/api: without it the SCIM seat-quota check is
	// skipped and provisioning runs past the licensed seat count.
	scimResolver := license.NewResolver(licenseManager, database.NewLicenseStore(repo), repo)
	scimService.SetEntitlementResolver(scimResolver)
	if scimWS := scim.BindTenant(ctx, repo, scimService, scimResolver); scimWS != uuid.Nil {
		slog.Info("SCIM single-tenant fallback bound to workspace", "workspace_id", scimWS.String())
	}

	/**
	 * Code-management adapters for live pull request diffs.
	 *
	 * These are stateless: credentials are supplied per request from the stored
	 * integration connection, so one instance per provider serves every workspace.
	 * Without them GET /pull-requests/files can only report which paths a review
	 * touched and must mark every diff field unavailable.
	 */
	ghTokenRotator, err := github.InitAppTokenRotator(cfg.GitHubAppID, cfg.GitHubAppPrivateKey)
	if err != nil {
		slog.Warn("Failed initializing GitHub App token rotator", "error", err)
	} else if ghTokenRotator != nil {
		slog.Info("GitHub App token rotator initialized", "app_id", cfg.GitHubAppID)
	}

	scmHTTPClient := &http.Client{Timeout: 30 * time.Second}
	scmProviders := map[models.SCMProvider]contracts.ICodeManagementService{
		models.ProviderGitHub: github.NewGitHubService(github.GitHubServiceConfig{
			HTTPClient:     scmHTTPClient,
			TokenRotator:   ghTokenRotator,
			DefaultTimeout: 30 * time.Second,
		}),
		models.ProviderGitLab: gitlab.NewGitLabService(gitlab.GitLabServiceConfig{
			HTTPClient:     scmHTTPClient,
			DefaultTimeout: 30 * time.Second,
		}),
		models.ProviderBitbucket: bitbucket.NewBitbucketService(nil, nil),
		models.ProviderAzure: azuredevops.NewAzureDevOpsService(azuredevops.AzureDevOpsServiceConfig{
			DefaultTimeout: 30 * time.Second,
		}),
		models.ProviderForgejo: forgejo.NewForgejoService(forgejo.ForgejoServiceConfig{
			BaseURL:        cfg.ForgejoBaseURL,
			DefaultTimeout: 30 * time.Second,
		}),
	}

	publicTrySvc := try.NewPublicReviewService(try.NewRateLimiter(2, 1*time.Hour), try.NewFeaturedRegistry(), evaluator)

	r := api.BuildRouter(api.RouterConfig{
		Repo:                     repo,
		AuthService:              authenticator,
		Orchestrator:             orchestrator,
		StreamHub:                streamHub,
		Evaluator:                evaluator,
		PublicTryService:         publicTrySvc,
		SCIMService:              scimService,
		LicenseManager:           licenseManager,
		OAuthService:             oauthService,
		Mailer:                   emailSender,
		BillingService:           billingService,
		BudgetLimiter:            budgetLimiter,
		CacheClient:              cacheClient,
		AvatarStorage:            avatarStorage,
		AvatarBucket:             cfg.AvatarBucket,
		MediaStorage:             artifactStorage,
		AppBaseURL:               cfg.AppBaseURL,
		Environment:              string(cfg.Environment),
		JWTSecret:                cfg.JWTSecret,
		HelpdeskService:          helpdeskService,
		GitHubTokenRotator:       ghTokenRotator,
		GitHubAppClientID:        cfg.GitHubAppClientID,
		GitHubAppClientSecret:    cfg.GitHubAppClientSecret,
		WebhookPublicURL:         cfg.WebhookPublicURL,
		RequireEmailVerification: cfg.RequireEmailVerification,
		BlockedEmailDomains:      cfg.BlockedEmailDomains,
		TurnstileSecretKey:       cfg.TurnstileSecretKey,
		IPInspector: func() *ipintel.BigDataCloudClient {
			bdc := ipintel.NewBigDataCloudClient(ipintel.BigDataCloudConfig{
				APIKey:       cfg.BigDataCloudAPIKey,
				BaseURL:      cfg.BigDataCloudAPIURL,
				BlockTor:     cfg.BigDataCloudBlockTor,
				BlockHosting: cfg.BigDataCloudBlockHosting,
			})
			bdc.SetCacheClient(cacheClient)
			return bdc
		}(),
		ZohoDeskClient: zoho.NewDeskClient(zoho.DeskConfig{
			OrgID:        cfg.ZohoDeskOrgID,
			DepartmentID: cfg.ZohoDeskDepartmentID,
			ClientID:     cfg.ZohoDeskClientID,
			ClientSecret: cfg.ZohoDeskClientSecret,
			RefreshToken: cfg.ZohoDeskRefreshToken,
			AccountsURL:  cfg.ZohoDeskAccountsURL,
			APIDomain:    cfg.ZohoDeskAPIDomain,
		}),
		BillingWebhookSecret:             cfg.BillingWebhookSecret,
		GitHubWebhookSecret:              cfg.GitHubWebhookSecret,
		GitLabWebhookSecret:              cfg.GitLabWebhookSecret,
		BitbucketWebhookSecret:           cfg.BitbucketWebhookSecret,
		AzureDevOpsWebhookSecret:         cfg.AzureDevOpsWebhookSecret,
		ForgejoWebhookSecret:             cfg.ForgejoWebhookSecret,
		JiraWebhookSecret:                cfg.JiraWebhookSecret,
		LinearWebhookSecret:              cfg.LinearWebhookSecret,
		SlackSigningSecret:               cfg.SlackSigningSecret,
		TeamsWebhookSecret:               cfg.TeamsWebhookSecret,
		CodeManagementSecret:             cfg.CodeManagementSecret,
		CodeManagementWebhookToken:       cfg.CodeManagementWebhookToken,
		CloudflareWorkflowCallbackSecret: cfg.CloudflareWorkflowCallbackSecret,
		QStashCurrentSigningKey:          cfg.QStashCurrentSigningKey,
		QStashNextSigningKey:             cfg.QStashNextSigningKey,
		QStashCallbackURL:                cfg.QStashCallbackURL,
		WorkerQStashDispatchURL:          cfg.WorkerQStashDispatchURL,
		SCMProviders:                     scmProviders,
		SandboxProvider:                  sandboxProvider,
		RegisterShutdown: func(hook func(context.Context) error) {
			if hook != nil {
				shutdownHooks = append(shutdownHooks, hook)
			}
		},
	})

	server := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.APIPort),
		Handler:           r,
		ReadTimeout:       15 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		slog.Info("Core REST & SSE API Server listening", "port", cfg.APIPort)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("Server crashed", "error", err)
			os.Exit(1)
		}
	}()

	// ═══════════════════════════════════════════════════════════════
	// 7. BACKGROUND CRON SCHEDULER (Watchdogs, pruners & reporting crons)
	// ═══════════════════════════════════════════════════════════════
	cronScheduler := cron.NewScheduler()
	if cacheClient != nil {
		cronScheduler.WithLockCoordinator(limiter.NewRedisDistributedLock(cacheClient.Raw()))
	}
	cronScheduler.Register(cron.NewStaleReviewWatchdog(repo, 15*time.Minute, 30))
	cronScheduler.Register(cron.NewLicenseSeatPruner(repo, 24*time.Hour, 30).WithMailer(emailSender, cfg.AppBaseURL))
	cronScheduler.Register(cron.NewTrialLifecycleCron(repo, 1*time.Hour).WithMailer(emailSender, cfg.AppBaseURL))
	cronScheduler.Register(cron.NewSSOSessionCleanup(repo, 1*time.Hour))
	cronScheduler.Register(cron.NewDORAAggregatorCron(repo, 6*time.Hour))
	cronScheduler.Register(cron.NewCheckPRApprovalCron(repo, 5*time.Minute, 25))
	cronScheduler.Register(cron.NewRuleLearningCron(repo, 30*time.Minute))
	cronScheduler.Register(cron.NewReviewFeedbackCron(repo, 10*time.Minute))
	cronScheduler.Register(cron.NewSpendLimitAlertCron(repo, 1*time.Hour))
	var retentionArtifactDeleter retention.RetentionArtifactDeleter
	if artifactStorage != nil {
		retentionArtifactDeleter = artifactStorage
	}
	cronScheduler.Register(retention.NewPurgeCronJob(retention.NewPurger(dbClient, nil).WithArtifactStore(retentionArtifactDeleter).WithCacheFlusher(repo), 1*time.Hour))
	cronScheduler.Register(cron.NewRepoReportCron(repo, 24*time.Hour, 15))
	scmResolverForCron := apiservices.NewSCMContextResolver(repo, scmProviders, ghTokenRotator)
	cronScheduler.Register(cron.NewSecurityScanScheduler(repo, 5*time.Minute, func(sCtx context.Context, wsID, repoID, scanID uuid.UUID, mode string, modelID *string, maxUsd *float64, maxTokens *int64) {
		apiservices.ExecuteDeepSecurityScan(sCtx, repo, scmResolverForCron, orchestrator.LLMGateway(), wsID, repoID, scanID, mode, modelID, maxUsd, maxTokens)
	}))
	// Background sandbox lease sweeper & idle-kill daemons
	cronScheduler.Register(lease.NewReaperCronJob(sandboxReaper))
	cronScheduler.Register(lease.NewIdleKillCronJob(sandboxReaper))
	cronScheduler.Start(ctx)

	ideExecutor := ide.NewWorkerExecutor(repo, cacheClient, aiGateway, evaluator, ide.ConfigFromEnv()).
		WithExecutionGate(license.NewExecutionGate(scimResolver))
	go ideExecutor.StartLocalOutboxLoop(ctx)

	// ═══════════════════════════════════════════════════════════════
	// 8. GRACEFUL TERMINATION & TEARDOWN (Signal interceptor & clean stop)
	// ═══════════════════════════════════════════════════════════════
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	slog.Info("Shutting down API server gracefully...")
	publicTrySvc.Stop()
	cronScheduler.Stop()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	_ = server.Shutdown(shutdownCtx)
	if orchestrator != nil {
		_ = orchestrator.Drain(shutdownCtx)
	}
	for _, hook := range shutdownHooks {
		_ = hook(shutdownCtx)
	}
	if batchSpanProc != nil {
		_ = batchSpanProc.Shutdown(shutdownCtx)
	}
	shutdownMetrics(shutdownCtx)
	shutdownLogs(shutdownCtx)
}

// entKeyID reports the signing key ID of the active license for the startup
// log, so an operator can confirm which key of a rotation ring is in force
// without inspecting the token. It never logs key material.
func entKeyID(m *license.LicenseManager) string {
	if m == nil {
		return ""
	}
	active := m.GetActiveLicense()
	if active == nil {
		return ""
	}
	return active.KeyID
}
