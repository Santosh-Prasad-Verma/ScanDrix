package main

import (
	"context"
	"fmt"
	"github.com/google/uuid"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/scandrix/backend/internal/api"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/config"
	coreconfig "github.com/scandrix/backend/internal/core/infrastructure/config"
	"github.com/scandrix/backend/internal/core/observability"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/scim"
	"github.com/scandrix/backend/internal/integrations/zoho"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/notifications"
	platformbitbucket "github.com/scandrix/backend/internal/platform/bitbucket"
	platformcontracts "github.com/scandrix/backend/internal/platform/domain/contracts"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	platformgitlab "github.com/scandrix/backend/internal/platform/gitlab"
	"github.com/scandrix/backend/internal/platform/ipintel"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/realtime"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/sandbox"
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
	// 1. LOGGING & INITIALIZATION (slog JSON handler & startup log)
	// ═══════════════════════════════════════════════════════════════
	logger, shutdownLogs := telemetry.NewConfiguredJSONLogger("scandrix-api", &slog.HandlerOptions{Level: slog.LevelInfo})
	slog.SetDefault(logger)

	slog.Info("Starting ScanDrix Primary REST & Streaming API")

	// Wire OpenTelemetry tracer (with optional OTLP HTTP exporter when configured).
	batchSpanProc := observability.InitGlobalTracerFromEnv("scandrix-api")

	// ═══════════════════════════════════════════════════════════════
	// 2. RUNTIME CONFIGURATION (.env loading and validation)
	// ═══════════════════════════════════════════════════════════════
	cfg, err := config.Load()
	if err != nil {
		slog.Error("Configuration error", "error", err)
		os.Exit(1)
	}

	if err := database.ValidateStartupEncryption(cfg.Environment == config.EnvDevelopment); err != nil {
		slog.Error("Integration encryption configuration error", "error", err)
		os.Exit(1)
	}
	if err := byok.ValidateEncryptionConfig(); err != nil {
		slog.Error("BYOK encryption configuration error", "error", err)
		os.Exit(1)
	}
	if err := intoto.ValidateDurableSigningConfig(string(cfg.Environment)); err != nil {
		slog.Error("Provenance signing key configuration error", "error", err)
		os.Exit(1)
	}

	if coreconfig.SetupSentry("api") {
		defer coreconfig.FlushSentry(2 * time.Second)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	telemetry.StartHeartbeatLoop(ctx, "api-error-rate", os.Getenv("API_BETTERSTACK_HEARTBEAT_ERROR_RATE_URL"), 60*time.Second)
	shutdownMetrics := telemetry.StartGrafanaMetricsPusher(ctx, "scandrix-api", 60*time.Second)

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
	// 4. DISTRIBUTED CACHING & REDIS (Locking and ephemeral cache)
	// ═══════════════════════════════════════════════════════════════
	var cacheClient *cache.Client
	if cfg.RedisURL != "" {
		rc, err := cache.NewClient(ctx, cfg.RedisURL)
		if err != nil {
			slog.Warn("Redis connection deferred", "error", err)
		} else {
			defer rc.Close()
			cacheClient = rc
			slog.Info("Redis connection pool initialized for distributed caching")
		}
	}

	// ═══════════════════════════════════════════════════════════════
	// 5. DOMAIN SERVICE REGISTRATIONS (Auth, Storage, LLM Gateway, Rules & SCIM)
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
		slog.Info("Neon Realtime stream mirror attached to API server")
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
		SupabaseURL:                cfg.SupabaseURL,
		SupabaseServiceKey:         cfg.SupabaseServiceKey,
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

	aiGatewayOpts := make([]llm.GatewayOption, 0)
	if cfg.OpenAIBaseURL != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithOpenAIBaseURL(cfg.OpenAIBaseURL))
	}
	aiGatewayOpts = append(aiGatewayOpts, llm.WithOpenAIModels(
		cfg.AIModelDefault,
		cfg.AIModelFallback,
		cfg.AIModelSecurity,
		cfg.AIModelLogic,
		cfg.AIModelTriage,
		cfg.AIModelThreatModel,
		cfg.AIModelArbiter,
		cfg.AIModelSynthesizer,
	))

	if len(cfg.OpenRouterAPIKeys) > 0 || cfg.OpenRouterAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts,
			llm.WithOpenRouterKeys(append(append([]string{}, cfg.OpenRouterAPIKeys...), cfg.OpenRouterAPIKey)...),
			llm.WithOpenRouterModels(
				cfg.AIModelDefault,
				cfg.AIModelFallback,
				cfg.AIModelSecurity,
				cfg.AIModelLogic,
				cfg.AIModelTriage,
				cfg.AIModelThreatModel,
				cfg.AIModelArbiter,
				cfg.AIModelSynthesizer,
			),
		)
		slog.Info("AI primary & fallback multi-model chain attached to API",
			"default", cfg.AIModelDefault,
			"fallback", cfg.AIModelFallback,
			"security", cfg.AIModelSecurity,
			"logic", cfg.AIModelLogic,
			"triage", cfg.AIModelTriage,
		)
	}

	if cfg.NovitaAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithNovita(cfg.NovitaAPIKey))
		slog.Info("Novita AI provider attached to API gateway")
	}
	if len(cfg.MistralAPIKeys) > 0 || cfg.MistralAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithMistralKeys(append(append([]string{}, cfg.MistralAPIKeys...), cfg.MistralAPIKey)...))
		slog.Info("Mistral AI provider attached to API gateway", "key_count", len(cfg.MistralAPIKeys))
	}
	if len(cfg.GeminiAPIKeys) > 0 {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithGeminiKeys(cfg.GeminiAPIKeys...))
		slog.Info("Gemini AI multi-key pool attached to API gateway", "key_count", len(cfg.GeminiAPIKeys))
	}
	if len(cfg.GroqAPIKeys) > 0 || cfg.GroqAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithGroqKeys(append(append([]string{}, cfg.GroqAPIKeys...), cfg.GroqAPIKey)...))
		slog.Info("Groq Cloud provider attached to API gateway", "key_count", len(cfg.GroqAPIKeys))
	}
	if len(cfg.CohereAPIKeys) > 0 || cfg.CohereAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithCohereKeys(append(append([]string{}, cfg.CohereAPIKeys...), cfg.CohereAPIKey)...))
		slog.Info("Cohere AI provider attached to API gateway")
	}
	if len(cfg.RequestyAPIKeys) > 0 || cfg.RequestyAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithRequestyKeys(append(append([]string{}, cfg.RequestyAPIKeys...), cfg.RequestyAPIKey)...))
		slog.Info("Requesty AI router attached to API gateway")
	}
	if len(cfg.CloudflareAIAPITokens) > 0 || cfg.CloudflareAIAPIToken != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithCloudflareAI(cfg.CloudflareAIAccountID, append(append([]string{}, cfg.CloudflareAIAPITokens...), cfg.CloudflareAIAPIToken)...))
		slog.Info("Cloudflare Workers AI attached to API gateway")
	}
	if cfg.XAIAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithXAI(cfg.XAIAPIKey))
		slog.Info("xAI Grok provider attached to API gateway")
	}
	if cfg.MiniMaxAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithMiniMax(cfg.MiniMaxAPIKey))
		slog.Info("MiniMax provider attached to API gateway")
	}
	if cfg.MoonshotAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithMoonshot(cfg.MoonshotAPIKey))
		slog.Info("Moonshot Kimi provider attached to API gateway")
	}
	if cfg.AlibabaAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithAlibaba(cfg.AlibabaAPIKey))
		slog.Info("Alibaba Qwen provider attached to API gateway")
	}
	if cfg.VLLMEndpoint != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithVLLM(cfg.VLLMEndpoint))
	}
	if cfg.BedrockToken != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithBedrock(cfg.BedrockRegion, cfg.BedrockToken))
		slog.Info("AWS Bedrock AI provider attached to API gateway", "region", cfg.BedrockRegion)
	}
	if cfg.VertexToken != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithVertex(cfg.VertexProject, cfg.VertexLocation, cfg.VertexToken))
		slog.Info("Google Cloud Vertex AI provider attached to API gateway", "project", cfg.VertexProject, "location", cfg.VertexLocation)
	}
	if cfg.NeonAIGatewayBaseURL != "" && cfg.NeonAIGatewayToken != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithNeonAIGateway(cfg.NeonAIGatewayBaseURL, cfg.NeonAIGatewayToken, cfg.NeonAIGatewayModel))
		slog.Info("Neon AI Gateway overflow tier attached to API gateway", "model", cfg.NeonAIGatewayModel)
	}

	aiGateway := llm.NewGateway(cfg.AnthropicAPIKey, cfg.OpenAIAPIKey, cfg.GeminiAPIKey, cfg.LocalLLMEndpoint, aiGatewayOpts...)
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
		slog.Info("Cloudflare AI Search documentation provider attached to API server")
	}
	if wfClient, wfErr := workflows.NewCloudflareClient(workflows.Config{
		AccountID:      cfg.CloudflareAIAccountID,
		WorkflowName:   cfg.CloudflareWorkflowName,
		APIToken:       workflows.SelectAPIToken(cfg.CloudflareAISearchAPIToken, cfg.CloudflareAIAPIToken, cfg.CloudflareQueuesToken),
		CallbackSecret: cfg.CloudflareWorkflowCallbackSecret,
	}); wfErr == nil && wfClient != nil {
		orchestrator.SetWorkflowClient(wfClient)
		slog.Info("Cloudflare Workflows durable client attached to API server", "workflow", cfg.CloudflareWorkflowName)
	}
	orchestrator.SetStreamHub(streamHub)
	orchestrator.SetSkillsDir(review.ResolveDefaultSkillsDir())
	orchestrator.SetAgentRunnerFactory(review.NewSlotAgentRunnerFactory(aiGateway))
	scimService := scim.NewSCIMService(repo)
	if cfg.SCIMBearerToken != "" {
		scimService.SetBearerToken(cfg.SCIMBearerToken)
		slog.Info("SCIM 2.0 provisioning service enabled with dedicated bearer authentication")
	} else {
		slog.Warn("SCIM_BEARER_TOKEN is not configured; SCIM 2.0 endpoints will reject unauthenticated requests")
	}

	// ═══════════════════════════════════════════════════════════════
	// 6. INTEGRATION SERVICES (OAuth, Transactional Mailer & Billing)
	// ═══════════════════════════════════════════════════════════════
	// Use explicitly configured OAuth redirect URIs from .env if provided.
	// When left empty, OAuth providers (such as GitHub) use their registered default callback URL,
	// preventing "The redirect_uri is not associated with this application" misconfiguration warnings.
	githubRedirect := cfg.GitHubOAuthRedirectURI
	gitlabRedirect := cfg.GitLabOAuthRedirectURI
	bitbucketRedirect := cfg.BitbucketOAuthRedirectURI

	googleRedirect := cfg.GoogleOAuthRedirectURI
	if googleRedirect == "" && cfg.APIPublicURL != "" {
		googleRedirect = strings.TrimRight(cfg.APIPublicURL, "/") + "/api/v1/auth/oauth/google/callback"
	}

	oauthService := oauth.NewOAuthService(
		oauth.ProviderConfig{
			ClientID:     cfg.GitHubOAuthClientID,
			ClientSecret: cfg.GitHubOAuthClientSecret,
			RedirectURI:  githubRedirect,
		},
		oauth.ProviderConfig{
			ClientID:     cfg.GitLabOAuthClientID,
			ClientSecret: cfg.GitLabOAuthClientSecret,
			RedirectURI:  gitlabRedirect,
		},
		oauth.ProviderConfig{
			ClientID:     cfg.BitbucketOAuthClientID,
			ClientSecret: cfg.BitbucketOAuthClientSecret,
			RedirectURI:  bitbucketRedirect,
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

	var rdbRaw = cacheClient.RawClient()
	notifEngine := notifications.BuildConfiguredEngineForRepo(cfg, repo, rdbRaw, nil)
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
		"scandrix-api",
	)
	if err != nil {
		slog.Error("Failed initializing Helpdesk SSO service", "error", err)
		os.Exit(1)
	}
	if helpdeskService != nil && cfg.HelpdeskJWTPrivateKeyPEM != "" {
		slog.Info("Helpdesk SSO service initialized with static RSA private key")
	}

	// ═══════════════════════════════════════════════════════════════
	// 7. MASTER ROUTER & HTTP SERVER BINDING (REST & SSE endpoints)
	// ═══════════════════════════════════════════════════════════════
	licenseManager, err := license.NewManagerFromEnv()
	if err != nil {
		slog.Error("Enterprise license configuration is invalid; refusing to start", "error", err)
		os.Exit(1)
	}
	if ent := licenseManager.Entitlement(); ent.Tier != license.TierCommunity {
		slog.Info("Enterprise license loaded",
			"tier", string(ent.Tier),
			"seats", ent.SeatLimit(),
			"expires_at", ent.ExpiresAt.UTC().Format(time.RFC3339))
	}

	// SCIM is a single-tenant integration: an IdP holds one bearer token and
	// provisions into one workspace. Binding the tenant and the resolver is what
	// makes the seat-quota check in handleCreateUser actually run; without it SCIM
	// provisions seats for free past the licensed limit.
	scimResolver := license.NewResolver(licenseManager, database.NewLicenseStore(repo), repo)
	scimService.SetEntitlementResolver(scimResolver)
	if scimWS := scim.BindTenant(ctx, repo, scimService, scimResolver); scimWS != uuid.Nil {
		slog.Info("SCIM single-tenant fallback bound to workspace", "workspace_id", scimWS.String())
	}

	ghTokenRotator, err := platformgithub.InitAppTokenRotator(cfg.GitHubAppID, cfg.GitHubAppPrivateKey)
	if err != nil {
		slog.Warn("Failed initializing GitHub App token rotator", "error", err)
	} else if ghTokenRotator != nil {
		slog.Info("GitHub App token rotator initialized", "app_id", cfg.GitHubAppID)
	}

	sandboxProvider := sandbox.NewSandboxProviderFromConfig(cfg)
	scmHTTPClient := &http.Client{Timeout: 30 * time.Second}
	scmProviders := map[models.SCMProvider]platformcontracts.ICodeManagementService{
		models.ProviderGitHub: platformgithub.NewGitHubService(platformgithub.GitHubServiceConfig{
			HTTPClient:     scmHTTPClient,
			TokenRotator:   ghTokenRotator,
			DefaultTimeout: 30 * time.Second,
		}),
		models.ProviderGitLab: platformgitlab.NewGitLabService(platformgitlab.GitLabServiceConfig{
			HTTPClient:     scmHTTPClient,
			DefaultTimeout: 30 * time.Second,
		}),
		models.ProviderBitbucket: platformbitbucket.NewBitbucketService(nil, nil),
	}

	ipInspector := ipintel.NewBigDataCloudClient(ipintel.BigDataCloudConfig{
		APIKey:       cfg.BigDataCloudAPIKey,
		BaseURL:      cfg.BigDataCloudAPIURL,
		BlockTor:     cfg.BigDataCloudBlockTor,
		BlockHosting: cfg.BigDataCloudBlockHosting,
	})
	ipInspector.SetCacheClient(cacheClient)
	zohoDeskClient := zoho.NewDeskClient(zoho.DeskConfig{
		OrgID:        cfg.ZohoDeskOrgID,
		DepartmentID: cfg.ZohoDeskDepartmentID,
		ClientID:     cfg.ZohoDeskClientID,
		ClientSecret: cfg.ZohoDeskClientSecret,
		RefreshToken: cfg.ZohoDeskRefreshToken,
		AccountsURL:  cfg.ZohoDeskAccountsURL,
		APIDomain:    cfg.ZohoDeskAPIDomain,
	})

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
		AvatarBucket:             cfg.SupabaseAvatarBucket,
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
		IPInspector:              ipInspector,
		ZohoDeskClient:           zohoDeskClient,
		BillingWebhookSecret:     cfg.BillingWebhookSecret,
		GitHubWebhookSecret:      cfg.GitHubWebhookSecret,
		GitLabWebhookSecret:      cfg.GitLabWebhookSecret,
		BitbucketWebhookSecret:   cfg.BitbucketWebhookSecret,
		AzureDevOpsWebhookSecret: cfg.AzureDevOpsWebhookSecret,
		ForgejoWebhookSecret:     cfg.ForgejoWebhookSecret,
		JiraWebhookSecret:        cfg.JiraWebhookSecret,
		LinearWebhookSecret:      cfg.LinearWebhookSecret,
		SlackSigningSecret:       cfg.SlackSigningSecret,
		TeamsWebhookSecret:       cfg.TeamsWebhookSecret,
		SCMProviders:             scmProviders,
		SandboxProvider:          sandboxProvider,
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
	// 8. GRACEFUL SHUTDOWN & SIGNAL HANDLING (SIGINT / SIGTERM)
	// ═══════════════════════════════════════════════════════════════
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	slog.Info("Shutting down API server gracefully...")
	publicTrySvc.Stop()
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
