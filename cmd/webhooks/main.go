package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/config"
	coreconfig "github.com/scandrix/backend/internal/core/infrastructure/config"
	"github.com/scandrix/backend/internal/core/observability"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/internal/telemetry"
	"github.com/scandrix/backend/internal/webhooks/controllers"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
)

func main() {
	// Load local .env cascade before initializing Axiom/OTLP loggers and tracers.
	config.LoadEnvFiles()

	// ═══════════════════════════════════════════════════════════════
	// 1. LOGGING & INITIALIZATION (Webhook ingestion gateway bootstrap)
	// ═══════════════════════════════════════════════════════════════
	logger, shutdownLogs := telemetry.NewConfiguredJSONLogger("scandrix-webhooks", &slog.HandlerOptions{Level: slog.LevelInfo})
	slog.SetDefault(logger)

	slog.Info("Starting Scandrix Webhook Ingestion Service")
	batchSpanProc := observability.InitGlobalTracerFromEnv("scandrix-webhooks")

	// ═══════════════════════════════════════════════════════════════
	// 2. CONFIGURATION & DATABASE POOL (PostgreSQL connection setup)
	// ═══════════════════════════════════════════════════════════════
	cfg, err := config.Load()
	if err != nil {
		slog.Error("Configuration failure", "error", err)
		os.Exit(1)
	}

	if coreconfig.SetupSentry("webhooks") {
		defer coreconfig.FlushSentry(2 * time.Second)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	telemetry.StartHeartbeatLoop(ctx, "webhooks", os.Getenv("API_BETTERSTACK_HEARTBEAT_WEBHOOK_URL"), 60*time.Second)
	shutdownMetrics := telemetry.StartGrafanaMetricsPusher(ctx, "scandrix-webhooks", 60*time.Second)

	// Initialize database pool
	dbClient, err := database.NewClient(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("Database connection failed", "error", err)
		os.Exit(1)
	}
	defer dbClient.Close()

	repo := database.NewRepository(dbClient)
	kmsFallback, kmsErr := kms.NewFallbackMasterKeyFromEnv(string(cfg.Environment))
	if kmsErr != nil {
		slog.Error("Platform KMS fallback initialization failed", "error", kmsErr)
		os.Exit(1)
	}
	repo.SetTenantKMSRouter(kms.NewTenantKMSRouter(database.NewPgKMSBindingStore(dbClient), kmsFallback, kms.NewCloudProviderFromEnv))

	// ═══════════════════════════════════════════════════════════════
	// 3. SECRET RESOLVER & INGESTION HANDLER (Dynamic SCM signature verification)
	// ═══════════════════════════════════════════════════════════════
	secretsMap := map[string]string{
		"github":    cfg.GitHubWebhookSecret,
		"gitlab":    cfg.GitLabWebhookSecret,
		"bitbucket": cfg.BitbucketWebhookSecret,
		"azure":     cfg.AzureDevOpsWebhookSecret,
		"forgejo":   cfg.ForgejoWebhookSecret,
	}
	resolver := ingestion.NewDynamicSecretResolver(repo, secretsMap)
	outboxStore := relay.NewOutboxStore()
	multiIngestion := ingestion.NewIngestionHandler(resolver, outboxStore, repo).
		WithAzureTokenConfig(cfg.CodeManagementSecret, cfg.CodeManagementWebhookToken)

	var broker *queue.Broker
	if b, amqpTier, dialErr := failover.DialAMQPWithFallback(cfg.RabbitMQURL, cfg.RabbitMQFallbackURL); dialErr == nil {
		broker = b
		defer broker.Close()
		slog.Info("Webhooks AMQP broker connected", "tier", amqpTier)
	} else {
		slog.Warn("Webhooks AMQP broker unreachable; relying on Postgres outbox and fallback transports", "error", dialErr)
	}

	webhooksQueueRouter := failover.NewRouter(failover.RouterConfig{
		PrimaryAMQPURL:  cfg.RabbitMQURL,
		PrimaryBroker:   broker,
		FallbackAMQPURL: cfg.RabbitMQFallbackURL,
		SQS: failover.SQSConfig{
			QueueURL:        cfg.SQSFallbackQueueURL,
			Endpoint:        cfg.SQSFallbackEndpoint,
			Region:          cfg.SQSRegion,
			AccessKeyID:     cfg.SQSAccessKeyID,
			SecretAccessKey: cfg.SQSSecretAccessKey,
		},
		Cloudflare: failover.CloudflareConfig{
			BaseURL:   cfg.CloudflareQueuesBaseURL,
			AccountID: cfg.CloudflareAccountID,
			QueueID:   cfg.CloudflareQueueID,
			APIToken:  cfg.CloudflareQueuesToken,
		},
		Logger: slog.Default(),
	})
	defer webhooksQueueRouter.Close()

	webhookLimiterCfg := limiter.RateLimitConfig{Capacity: 120, RefillRatePerSec: 20}
	var webhookLimiter limiter.RateLimiter
	enqueueSvc := controllers.NewWebhookEnqueueService(repo, outboxStore, resolver)
	if cfg.RedisURL != "" {
		if rc, err := cache.NewClient(ctx, cfg.RedisURL); err == nil {
			defer rc.Close()
			enqueueSvc.SetRedisClient(rc.Raw())
			multiIngestion.WithCancellationRedis(rc.Raw())
			var pgReplay ingestion.ReplayStore
			if repo != nil && repo.Client() != nil {
				pgReplay = ingestion.NewPgReplayStore(repo.Client())
			}
			multiIngestion.WithReplayGuard(ingestion.NewReplayGuard(rc.Raw(), pgReplay))
			multiIngestion.WithRateLimiters(ingestion.NewDefaultRedisRateLimiters(rc.Raw()))
			webhookLimiter = limiter.NewRedisTokenBucketLimiter(rc.Raw(), webhookLimiterCfg)
			slog.Info("Redis connection pool initialized for webhook PR cancellation, replay deduplication, and rate limiting")
		} else {
			slog.Warn("Redis connection deferred in webhooks", "error", err)
		}
	}
	if webhookLimiter == nil {
		webhookLimiter = limiter.NewTokenBucketLimiter(webhookLimiterCfg)
	}

	// ═══════════════════════════════════════════════════════════════
	// 3b. ASYNCHRONOUS SQS FIFO CONSUMER (Drains events enqueued by wake-gateway or LocalStack)
	// ═══════════════════════════════════════════════════════════════
	sqsQueueURL := cfg.SQSFIFOQueueURL
	var sqsConsumer *ingestion.SQSConsumer
	if sqsQueueURL != "" {
		sqsClient := ingestion.NewSignedRestSQSClient(
			cfg.SQSEndpoint,
			cfg.SQSRegion,
			cfg.SQSAccessKeyID,
			cfg.SQSSecretAccessKey,
			nil,
		)
		sqsConsumer = ingestion.NewSQSConsumer(sqsClient, enqueueSvc, sqsQueueURL, logger)
		sqsConsumer.Start(ctx)
		defer sqsConsumer.Stop()
		slog.Info("Attached asynchronous SQS FIFO webhook ingestion consumer", "queue", sqsQueueURL)
	}

	billingCtrl := controllers.NewBillingController(repo, cfg.BillingWebhookSecret)
	pmCtrl := controllers.NewPMWebhooksController(repo, cfg.JiraWebhookSecret, cfg.LinearWebhookSecret)
	botActionsCtrl := controllers.NewBotActionsController(repo, cfg.SlackSigningSecret, cfg.TeamsWebhookSecret)
	healthCtrl := controllers.NewHealthController(repo, broker).WithQueueRouter(webhooksQueueRouter)
	qstashHandler := buildWebhooksQStashHandler(cfg, enqueueSvc, webhooksQueueRouter, logger)
	cfWorkflowHandler := buildCloudflareWorkflowCallbackHandler(cfg, repo, webhooksQueueRouter, logger)

	// ═══════════════════════════════════════════════════════════════
	// 4. HTTP ROUTER & MIDDLEWARE (Request ID, recovery & healthz probe)
	// ═══════════════════════════════════════════════════════════════
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(scandrixMiddleware.Tracing(nil))
	r.Use(telemetry.MeasureHTTP)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(scandrixMiddleware.SecurityHeaders)

	// Prometheus metrics & Health Endpoints (ScanDrix & Cloud Probes)
	mountWebhooksMetrics(r)
	r.Route("/health", func(hr chi.Router) {
		healthCtrl.RegisterRoutes(hr)
	})
	r.Get("/healthz", healthCtrl.Check)
	r.Get("/livez", healthCtrl.SimpleCheck)
	r.Get("/readyz", healthCtrl.Check)

	// ═══════════════════════════════════════════════════════════════
	// 5. WEBHOOK CONTROLLER ENDPOINTS (GitHub, GitLab, Bitbucket, Azure, Forgejo, Billing, Jira, Linear)
	// ═══════════════════════════════════════════════════════════════
	r.Group(func(wr chi.Router) {
		wr.Use(scandrixMiddleware.RateLimit(webhookLimiter))

		// Canonical Root Webhook Paths
		wr.Post("/github/webhook", multiIngestion.ServeProvider(models.ProviderGitHub))
		wr.Post("/gitlab/webhook", multiIngestion.ServeProvider(models.ProviderGitLab))
		wr.Post("/bitbucket/webhook", multiIngestion.ServeProvider(models.ProviderBitbucket))
		wr.Post("/azure-repos/webhook", multiIngestion.ServeProvider(models.ProviderAzure))
		wr.Post("/azure/webhook", multiIngestion.ServeProvider(models.ProviderAzure))
		wr.Post("/forgejo/webhook", multiIngestion.ServeProvider(models.ProviderForgejo))
		wr.Post("/jira/webhook", pmCtrl.HandleJiraWebhook)
		wr.Post("/linear/webhook", pmCtrl.HandleLinearWebhook)

		wr.Route("/billing/webhook", func(br chi.Router) {
			billingCtrl.RegisterRoutes(br)
		})

		// API v1 Webhook Namespaces
		wr.Route("/api/v1/webhooks", func(api chi.Router) {
			api.Post("/github", multiIngestion.ServeProvider(models.ProviderGitHub))
			api.Post("/github/webhook", multiIngestion.ServeProvider(models.ProviderGitHub))
			api.Post("/gitlab", multiIngestion.ServeProvider(models.ProviderGitLab))
			api.Post("/gitlab/webhook", multiIngestion.ServeProvider(models.ProviderGitLab))
			api.Post("/bitbucket", multiIngestion.ServeProvider(models.ProviderBitbucket))
			api.Post("/bitbucket/webhook", multiIngestion.ServeProvider(models.ProviderBitbucket))
			api.Post("/azure-repos", multiIngestion.ServeProvider(models.ProviderAzure))
			api.Post("/azure-repos/webhook", multiIngestion.ServeProvider(models.ProviderAzure))
			api.Post("/azure", multiIngestion.ServeProvider(models.ProviderAzure))
			api.Post("/azure/webhook", multiIngestion.ServeProvider(models.ProviderAzure))
			api.Post("/forgejo", multiIngestion.ServeProvider(models.ProviderForgejo))
			api.Post("/forgejo/webhook", multiIngestion.ServeProvider(models.ProviderForgejo))
			api.Post("/jira", pmCtrl.HandleJiraWebhook)
			api.Post("/jira/webhook", pmCtrl.HandleJiraWebhook)
			api.Post("/linear", pmCtrl.HandleLinearWebhook)
			api.Post("/linear/webhook", pmCtrl.HandleLinearWebhook)
			api.Post("/slack/actions", botActionsCtrl.HandleSlackActions)
			api.Post("/teams/actions", botActionsCtrl.HandleTeamsActions)
			api.Post("/qstash", qstashHandler)
			api.Post("/cloudflare-workflow", cfWorkflowHandler)
			api.Route("/billing", func(br chi.Router) {
				billingCtrl.RegisterRoutes(br)
			})
			api.Post("/ingest", multiIngestion.ServeHTTP)
			api.Post("/{provider}", multiIngestion.ServeHTTP)
		})

		// Legacy / Alternative Fallbacks
		wr.Post("/webhooks/github", multiIngestion.ServeProvider(models.ProviderGitHub))
		wr.Post("/webhooks/gitlab", multiIngestion.ServeProvider(models.ProviderGitLab))
		wr.Post("/webhooks/bitbucket", multiIngestion.ServeProvider(models.ProviderBitbucket))
		wr.Post("/webhooks/azure-repos", multiIngestion.ServeProvider(models.ProviderAzure))
		wr.Post("/webhooks/azure", multiIngestion.ServeProvider(models.ProviderAzure))
		wr.Post("/webhooks/forgejo", multiIngestion.ServeProvider(models.ProviderForgejo))
		wr.Post("/webhooks/jira", pmCtrl.HandleJiraWebhook)
		wr.Post("/webhooks/linear", pmCtrl.HandleLinearWebhook)
		wr.Post("/webhooks/slack/actions", botActionsCtrl.HandleSlackActions)
		wr.Post("/notifications/slack/actions", botActionsCtrl.HandleSlackActions)
		wr.Post("/slack/actions", botActionsCtrl.HandleSlackActions)
		wr.Post("/webhooks/teams/actions", botActionsCtrl.HandleTeamsActions)
		wr.Post("/notifications/teams/actions", botActionsCtrl.HandleTeamsActions)
		wr.Post("/teams/actions", botActionsCtrl.HandleTeamsActions)
		wr.Post("/webhooks/qstash", qstashHandler)
		wr.Post("/webhooks/cloudflare-workflow", cfWorkflowHandler)
		wr.Post("/webhooks/ingest", multiIngestion.ServeHTTP)
		wr.Post("/webhooks/{provider}", multiIngestion.ServeHTTP)
	})

	// ═══════════════════════════════════════════════════════════════
	// 6. HTTP SERVER LISTENER & PORT BINDING (Port configuration & async serve)
	// ═══════════════════════════════════════════════════════════════
	server := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.WebhooksPort),
		Handler:           r,
		ReadTimeout:       5 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		slog.Info("Webhook ingestion gateway listening", "port", cfg.WebhooksPort)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("Server error", "error", err)
			os.Exit(1)
		}
	}()

	// ═══════════════════════════════════════════════════════════════
	// 7. GRACEFUL SHUTDOWN & CLEANUP (SIGINT / SIGTERM handler)
	// ═══════════════════════════════════════════════════════════════
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	slog.Info("Shutting down webhook ingestion service...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	_ = server.Shutdown(shutdownCtx)
	if batchSpanProc != nil {
		_ = batchSpanProc.Shutdown(shutdownCtx)
	}
	shutdownMetrics(shutdownCtx)
	shutdownLogs(shutdownCtx)
}

func buildWebhooksQStashHandler(
	cfg *config.Config,
	enqueueSvc *controllers.WebhookEnqueueService,
	router *failover.Router,
	logger *slog.Logger,
) http.HandlerFunc {
	return ingestion.NewQStashCallbackHandler(cfg, enqueueSvc, router, logger)
}

func mountWebhooksMetrics(r chi.Router) {
	r.With(scandrixMiddleware.MetricsAuth()).Handle("/metrics", telemetry.Handler())
}
