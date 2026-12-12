package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/config"
	coreconfig "github.com/scandrix/backend/internal/core/infrastructure/config"
	"github.com/scandrix/backend/internal/core/observability"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/internal/queue/relay"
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
	multiIngestion := ingestion.NewIngestionHandler(resolver, outboxStore, repo)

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

	enqueueSvc := controllers.NewWebhookEnqueueService(repo, outboxStore, resolver)
	if cfg.RedisURL != "" {
		if rc, err := cache.NewClient(ctx, cfg.RedisURL); err == nil {
			defer rc.Close()
			enqueueSvc.SetRedisClient(rc.Raw())
			slog.Info("Redis connection pool initialized for webhook PR cancellation broadcasting")
		} else {
			slog.Warn("Redis connection deferred in webhooks", "error", err)
		}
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

	githubCtrl := controllers.NewGitHubController(enqueueSvc)
	gitlabCtrl := controllers.NewGitLabController(enqueueSvc)
	bitbucketCtrl := controllers.NewBitbucketController(enqueueSvc)
	azureCtrl := controllers.NewAzureReposController(enqueueSvc, cfg.CodeManagementSecret, cfg.CodeManagementWebhookToken)
	forgejoCtrl := controllers.NewForgejoController(enqueueSvc)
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

	// Canonical Root Webhook Paths
	r.Post("/github/webhook", githubCtrl.HandleWebhook)
	r.Post("/gitlab/webhook", gitlabCtrl.HandleWebhook)
	r.Post("/bitbucket/webhook", bitbucketCtrl.HandleWebhook)
	r.Post("/azure-repos/webhook", azureCtrl.HandleWebhook)
	r.Post("/azure/webhook", azureCtrl.HandleWebhook)
	r.Post("/forgejo/webhook", forgejoCtrl.HandleWebhook)
	r.Post("/jira/webhook", pmCtrl.HandleJiraWebhook)
	r.Post("/linear/webhook", pmCtrl.HandleLinearWebhook)

	r.Route("/billing/webhook", func(br chi.Router) {
		billingCtrl.RegisterRoutes(br)
	})

	// API v1 Webhook Namespaces
	r.Route("/api/v1/webhooks", func(api chi.Router) {
		api.Post("/github", githubCtrl.HandleWebhook)
		api.Post("/github/webhook", githubCtrl.HandleWebhook)
		api.Post("/gitlab", gitlabCtrl.HandleWebhook)
		api.Post("/gitlab/webhook", gitlabCtrl.HandleWebhook)
		api.Post("/bitbucket", bitbucketCtrl.HandleWebhook)
		api.Post("/bitbucket/webhook", bitbucketCtrl.HandleWebhook)
		api.Post("/azure-repos", azureCtrl.HandleWebhook)
		api.Post("/azure-repos/webhook", azureCtrl.HandleWebhook)
		api.Post("/azure", azureCtrl.HandleWebhook)
		api.Post("/azure/webhook", azureCtrl.HandleWebhook)
		api.Post("/forgejo", forgejoCtrl.HandleWebhook)
		api.Post("/forgejo/webhook", forgejoCtrl.HandleWebhook)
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
	r.Post("/webhooks/github", githubCtrl.HandleWebhook)
	r.Post("/webhooks/gitlab", gitlabCtrl.HandleWebhook)
	r.Post("/webhooks/bitbucket", bitbucketCtrl.HandleWebhook)
	r.Post("/webhooks/azure-repos", azureCtrl.HandleWebhook)
	r.Post("/webhooks/azure", azureCtrl.HandleWebhook)
	r.Post("/webhooks/forgejo", forgejoCtrl.HandleWebhook)
	r.Post("/webhooks/jira", pmCtrl.HandleJiraWebhook)
	r.Post("/webhooks/linear", pmCtrl.HandleLinearWebhook)
	r.Post("/webhooks/slack/actions", botActionsCtrl.HandleSlackActions)
	r.Post("/notifications/slack/actions", botActionsCtrl.HandleSlackActions)
	r.Post("/slack/actions", botActionsCtrl.HandleSlackActions)
	r.Post("/webhooks/teams/actions", botActionsCtrl.HandleTeamsActions)
	r.Post("/notifications/teams/actions", botActionsCtrl.HandleTeamsActions)
	r.Post("/teams/actions", botActionsCtrl.HandleTeamsActions)
	r.Post("/webhooks/qstash", qstashHandler)
	r.Post("/webhooks/cloudflare-workflow", cfWorkflowHandler)
	r.Post("/webhooks/ingest", multiIngestion.ServeHTTP)
	r.Post("/webhooks/{provider}", multiIngestion.ServeHTTP)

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
	if logger == nil {
		logger = slog.Default()
	}
	verifier := failover.NewQStashVerifier(cfg.QStashCurrentSigningKey, cfg.QStashNextSigningKey, cfg.QStashCallbackURL)
	forwardOpts := netguard.Options{
		AllowHTTPInternal: true,
		DisableRedirects:  true,
		MaxResponseBytes:  64 * 1024,
	}
	forwardClient := netguard.NewClient(20, forwardOpts)

	return func(w http.ResponseWriter, r *http.Request) {
		if !verifier.Configured() {
			http.Error(w, `{"error":"qstash receiver signing keys not configured"}`, http.StatusServiceUnavailable)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, `{"error":"failed reading qstash body"}`, http.StatusBadRequest)
			return
		}
		sig := r.Header.Get("Upstash-Signature")
		if err := verifier.Verify(sig, rawBody); err != nil {
			logger.Warn("Rejected QStash webhook due to invalid signature", "error", err)
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}

		env, ok := failover.UnwrapEnvelope(rawBody, "")
		if !ok || (env.Topic == "" && env.Exchange == "") {
			http.Error(w, `{"error":"invalid qstash envelope"}`, http.StatusBadRequest)
			return
		}

		// 1. Direct webhook ingest payloads routed via QStash
		if env.Topic == "webhook.ingest" && enqueueSvc != nil {
			var ingestPayload struct {
				Provider   string          `json:"provider"`
				EventType  string          `json:"event_type"`
				DeliveryID string          `json:"delivery_id"`
				RawBody    json.RawMessage `json:"raw_body"`
			}
			if uErr := json.Unmarshal(env.Payload, &ingestPayload); uErr != nil {
				http.Error(w, `{"error":"malformed webhook.ingest payload"}`, http.StatusBadRequest)
				return
			}
			provider := models.SCMProvider(strings.ToLower(strings.TrimSpace(ingestPayload.Provider)))
			if provider == "" {
				provider = models.ProviderGitHub
			}
			eventType := strings.TrimSpace(ingestPayload.EventType)
			if eventType == "" {
				eventType = "pull_request"
			}
			if eErr := enqueueSvc.EnqueueRawEvent(r.Context(), provider, eventType, ingestPayload.RawBody, ingestPayload.DeliveryID); eErr != nil {
				logger.Error("Failed enqueuing webhook.ingest QStash payload", "error", eErr)
				http.Error(w, `{"error":"enqueue failed"}`, http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"enqueued"}`))
			return
		}

		// 2. Try relaying internal worker tasks onto higher-priority non-QStash queues if recovered
		if router != nil {
			if tier, pubErr := router.Publish(r.Context(), env, "upstash_qstash"); pubErr == nil {
				logger.Info("Relayed QStash callback envelope onto recovered queue tier", "tier", tier, "topic", env.Topic)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"relayed"}`))
				return
			}
		}

		// 3. Otherwise forward signed payload directly to worker HTTP QStash dispatcher if configured
		if dispatchURL := strings.TrimSpace(cfg.WorkerQStashDispatchURL); dispatchURL != "" {
			if _, valErr := netguard.Validate(dispatchURL, forwardOpts); valErr != nil {
				logger.Warn("Blocked unsafe WORKER_QSTASH_DISPATCH_URL", "error", valErr)
			} else if fwdReq, reqErr := http.NewRequestWithContext(r.Context(), http.MethodPost, dispatchURL, bytes.NewReader(rawBody)); reqErr == nil {
				fwdReq.Header.Set("Content-Type", "application/json")
				fwdReq.Header.Set("Upstash-Signature", sig)
				resp, respErr := forwardClient.Do(fwdReq)
				if respErr == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
					if resp.StatusCode >= 200 && resp.StatusCode < 300 {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(`{"status":"dispatched"}`))
						return
					}
					logger.Warn("Worker QStash forward returned non-2xx", "status", resp.StatusCode)
				} else {
					logger.Warn("Worker QStash forward failed", "error", respErr)
				}
			}
		}

		http.Error(w, `{"error":"no downstream queue or worker dispatch endpoint available"}`, http.StatusServiceUnavailable)
	}
}

func mountWebhooksMetrics(r chi.Router) {
	r.With(scandrixMiddleware.MetricsAuth()).Handle("/metrics", telemetry.Handler())
}
