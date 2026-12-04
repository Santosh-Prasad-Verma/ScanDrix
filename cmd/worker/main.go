package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/billing/razorpay"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/config"
	coreconfig "github.com/scandrix/backend/internal/core/infrastructure/config"
	"github.com/scandrix/backend/internal/core/observability"
	"github.com/scandrix/backend/internal/cron"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/integrations/pm"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/notifications"
	notifconsumer "github.com/scandrix/backend/internal/notifications/consumer"
	"github.com/scandrix/backend/internal/platform"
	_ "github.com/scandrix/backend/internal/platform/azuredevops"
	platformbitbucket "github.com/scandrix/backend/internal/platform/bitbucket"
	platformcontracts "github.com/scandrix/backend/internal/platform/domain/contracts"
	_ "github.com/scandrix/backend/internal/platform/forgejo"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	platformgitlab "github.com/scandrix/backend/internal/platform/gitlab"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/review/cancellation"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/scm"
	scmgithub "github.com/scandrix/backend/internal/scm/github"
	scmgitlab "github.com/scandrix/backend/internal/scm/gitlab"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/internal/telemetry"
	"github.com/scandrix/backend/internal/telemetry/beacon"
	"github.com/scandrix/backend/internal/telemetry/enterprise"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/internal/worker"
	"github.com/scandrix/backend/pkg/models"
)

func main() {
	// ═══════════════════════════════════════════════════════════════
	// 1. LOGGING & INITIALIZATION (Worker process bootstrap)
	// ═══════════════════════════════════════════════════════════════
	logger, shutdownLogs := telemetry.NewConfiguredJSONLogger("scandrix-worker", &slog.HandlerOptions{Level: slog.LevelInfo})
	slog.SetDefault(logger)

	slog.Info("Starting Scandrix Enterprise Asynchronous Review Worker")
	batchSpanProc := observability.InitGlobalTracerFromEnv("scandrix-worker")

	// ═══════════════════════════════════════════════════════════════
	// 2. CONFIGURATION & DATABASE PERSISTENCE (PostgreSQL repository setup)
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

	if coreconfig.SetupSentry("worker") {
		defer coreconfig.FlushSentry(2 * time.Second)
	}

	workerRole, err := worker.ResolveWorkerRole(cfg.WorkerRole)
	if err != nil {
		slog.Error("Worker role configuration error", "error", err)
		os.Exit(1)
	}

	slog.Info("Starting Scandrix Enterprise Asynchronous Review Worker",
		"role", workerRole,
		"health_port", cfg.WorkerHealthPort,
		"drain_timeout_ms", cfg.WorkerDrainTimeoutMs,
		"concurrency", cfg.WorkerConcurrency,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Initialize database
	dbClient, err := database.NewClient(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("Database connection failed", "error", err)
		os.Exit(1)
	}
	defer dbClient.Close()
	repo := database.NewRepository(dbClient)

	// ═══════════════════════════════════════════════════════════════
	// 3. REDIS PUB/SUB & RABBITMQ BROKER (Event bus & message queue setup)
	// ═══════════════════════════════════════════════════════════════
	var cacheClient *cache.Client
	if cfg.RedisURL != "" {
		rc, err := cache.NewClient(ctx, cfg.RedisURL)
		if err != nil {
			slog.Warn("Redis connection deferred in worker", "error", err)
		} else {
			defer rc.Close()
			cacheClient = rc
			slog.Info("Redis connection pool initialized for worker real-time event broadcasting")
		}
	}

	// Initialize RabbitMQ broker
	broker, err := queue.NewBroker(cfg.RabbitMQURL)
	if err != nil {
		slog.Warn("RabbitMQ connection deferred (broker unreachable)", "error", err)
	} else {
		defer broker.Close()
	}

	// ═══════════════════════════════════════════════════════════════
	// 3.1 CONTAINER HEALTH PROBE (ECS / K8s probe on WORKER_HEALTH_PORT)
	// ═══════════════════════════════════════════════════════════════
	healthServer := worker.StartHealthProbe(worker.HealthProbeOptions{
		Port:        cfg.WorkerHealthPort,
		Repo:        repo,
		Broker:      broker,
		Role:        workerRole,
		RequireAmqp: (workerRole == worker.RoleCodeReview || workerRole == worker.RoleAll) && broker != nil,
	})
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutdownCancel()
		_ = healthServer.Shutdown(shutdownCtx)
	}()
	// ═══════════════════════════════════════════════════════════════
	// 3.2 ARTIFACT OBJECT STORAGE (Primary S3 / Cloudflare R2 + zstd compression, Dual-Rail Fallback)
	// ═══════════════════════════════════════════════════════════════
	var primaryStorage storage.Driver
	if cfg.S3Bucket != "" {
		s3Driver, err := storage.NewS3StorageDriver(storage.S3Config{
			Endpoint:        cfg.S3Endpoint,
			Region:          cfg.S3Region,
			Bucket:          cfg.S3Bucket,
			AccessKeyID:     cfg.S3AccessKeyID,
			SecretAccessKey: cfg.S3SecretAccessKey,
			ForcePathStyle:  cfg.S3ForcePathStyle,
		})
		if err != nil {
			slog.Error("Failed to initialize primary S3 storage driver", "error", err)
		} else {
			primaryStorage = s3Driver
			slog.Info("Primary storage engine initialized with AWS S3 / zstd compression",
				"bucket", cfg.S3Bucket,
				"region", cfg.S3Region,
				"endpoint", cfg.S3Endpoint)
		}
	} else if cfg.AppwriteProjectID != "" && cfg.AppwriteAPIKey != "" {
		// Deprecated legacy fallback
		primaryStorage = storage.NewArtifactClient(cfg.AppwriteEndpoint, cfg.AppwriteProjectID, cfg.AppwriteAPIKey)
	}
	var fallbackStorage storage.Driver
	if cfg.SupabaseURL != "" && cfg.SupabaseServiceKey != "" {
		fallbackStorage = storage.NewSupabaseStorageDriver(cfg.SupabaseURL, cfg.SupabaseServiceKey)
	}
	artifactStorage := storage.NewDualRailStorage(primaryStorage, fallbackStorage)

	// Initialize AI Gateway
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

	if cfg.OpenRouterAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts,
			llm.WithOpenRouter(cfg.OpenRouterAPIKey),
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
		slog.Info("AI primary & fallback multi-model chain attached to Worker",
			"default", cfg.AIModelDefault,
			"fallback", cfg.AIModelFallback,
			"security", cfg.AIModelSecurity,
			"logic", cfg.AIModelLogic,
			"triage", cfg.AIModelTriage,
		)
	}
	if cfg.NovitaAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithNovita(cfg.NovitaAPIKey))
		slog.Info("Novita AI provider attached to Worker")
	}
	if cfg.MistralAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithMistral(cfg.MistralAPIKey))
		slog.Info("Mistral AI provider attached to Worker")
	}
	if cfg.GroqAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithGroq(cfg.GroqAPIKey))
		slog.Info("Groq Cloud provider attached to Worker")
	}
	if cfg.CohereAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithCohere(cfg.CohereAPIKey))
		slog.Info("Cohere AI provider attached to Worker")
	}
	if cfg.XAIAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithXAI(cfg.XAIAPIKey))
		slog.Info("xAI Grok provider attached to Worker")
	}
	if cfg.MiniMaxAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithMiniMax(cfg.MiniMaxAPIKey))
		slog.Info("MiniMax provider attached to Worker")
	}
	if cfg.MoonshotAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithMoonshot(cfg.MoonshotAPIKey))
		slog.Info("Moonshot Kimi provider attached to Worker")
	}
	if cfg.AlibabaAPIKey != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithAlibaba(cfg.AlibabaAPIKey))
		slog.Info("Alibaba Qwen provider attached to Worker")
	}
	if cfg.VLLMEndpoint != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithVLLM(cfg.VLLMEndpoint))
	}
	if cfg.BedrockToken != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithBedrock(cfg.BedrockRegion, cfg.BedrockToken))
		slog.Info("AWS Bedrock AI provider attached to Worker", "region", cfg.BedrockRegion)
	}
	if cfg.VertexToken != "" {
		aiGatewayOpts = append(aiGatewayOpts, llm.WithVertex(cfg.VertexProject, cfg.VertexLocation, cfg.VertexToken))
		slog.Info("Google Cloud Vertex AI provider attached to Worker", "project", cfg.VertexProject, "location", cfg.VertexLocation)
	}

	// Enforce Token Budget Limiting & Burst Protection in Worker Reviews (Master Rule 5.3 & 2.1)
	budgetLimiter := llm.NewTokenBudgetLimiter()
	if cacheClient != nil {
		budgetLimiter.SetRedisClient(cacheClient.RawClient(), cfg.Environment == config.EnvProduction)
	}
	aiGatewayOpts = append(aiGatewayOpts, llm.WithTokenBudgetLimiter(budgetLimiter))

	aiGateway := llm.NewGateway(cfg.AnthropicAPIKey, cfg.OpenAIAPIKey, cfg.GeminiAPIKey, cfg.LocalLLMEndpoint, aiGatewayOpts...)

	// ═══════════════════════════════════════════════════════════════
	// 5. REVIEW ORCHESTRATOR & SCM ROUTER (Rules evaluator & SCM publishers)
	// ═══════════════════════════════════════════════════════════════
	evaluator, _ := rules.NewEvaluator(rules.DefaultCatalog())

	// Initialize Orchestrator & StreamHub (distributed cross-pod SSE)
	orchestrator := review.NewOrchestrator(repo, aiGateway, artifactStorage, evaluator)
	streamHub := review.NewStreamHub()
	if cacheClient != nil {
		streamHub.SetRedisClient(cacheClient)
	}
	orchestrator.SetStreamHub(streamHub)

	// Initialize Sandbox Subsystem & MicroVM Pool
	sandboxProvider := sandbox.NewSandboxProviderFromConfig(cfg)
	// The repository takes the Client, not the raw Pool: sandbox lease work runs
	// as a background job with no tenant, so every query must go through
	// ExecAsSystem and carry the RLS system-worker flag.
	sandboxRepo := lease.NewPgSandboxLeaseRepository(dbClient)
	sandboxLeaseMgr := lease.NewSandboxLeaseManager(sandboxProvider, sandboxRepo, cfg)
	sandboxReaper := lease.NewSandboxLeaseReaper(sandboxRepo, cfg)
	orchestrator.SetSandboxLeaseManager(sandboxLeaseMgr)
	slog.Info("Sandbox subsystem attached to review worker", "provider", cfg.SandboxProvider)

	autoTicketMgr := pm.NewAutoTicketManager(repo, nil)
	orchestrator.SetAutoTicketManager(autoTicketMgr)
	scmRouter := scm.NewRouter()
	ghTokenRotator, rotErr := platformgithub.InitAppTokenRotator(cfg.GitHubAppID, cfg.GitHubAppPrivateKey)
	if rotErr != nil {
		slog.Warn("Failed initializing GitHub App token rotator in worker", "error", rotErr)
	} else if ghTokenRotator != nil {
		orchestrator.SetTokenRotator(ghTokenRotator)
		slog.Info("GitHub App token rotator attached to review worker", "app_id", cfg.GitHubAppID)
	}

	var githubClient *github.Client
	if cfg.GitHubToken != "" {
		githubClient = github.NewClient(cfg.GitHubToken)
		scmRouter.Register(models.ProviderGitHub, scmgithub.NewClient(cfg.GitHubToken))
		orchestrator.SetSCMPublisher(githubClient)
	}
	if ghTokenRotator != nil || cfg.GitHubToken != "" {
		var redisRaw *redis.Client
		if cacheClient != nil {
			redisRaw = cacheClient.Raw()
		}
		pacer := platformgithub.NewRedisInstallationPacer(redisRaw, platformgithub.PacerConfig{
			MinSpacing:     800 * time.Millisecond,
			MaxBurstTokens: 1,
			MaxWaitTimeout: 90 * time.Second,
		})
		tokens := &workerGitHubTokenProvider{
			rotator:       ghTokenRotator,
			fallbackToken: cfg.GitHubToken,
		}
		batchPub := platformgithub.NewReviewPublisher(nil, tokens, pacer, slog.Default())
		orchestrator.SetSCMBatchPublisher(batchPub)
		slog.Info("GitHub atomic batched review publisher & distributed rate pacer attached to review worker")
	}
	if cfg.GitLabToken != "" {
		gitlabClient := scmgitlab.NewClient("https://gitlab.com", cfg.GitLabToken)
		scmRouter.Register(models.ProviderGitLab, gitlabClient)
		slog.Info("GitLab SCM provider attached to review worker")
	}

	// ═══════════════════════════════════════════════════════════════
	// 6. INBOX DEDUPLICATION & TASK EXECUTION ENGINE (Idempotent diff processing)
	// ═══════════════════════════════════════════════════════════════
	inbox := relay.NewInboxDeduplicator(repo)
	consumerCfg := consumer.ConsumerConfig{
		QueueName:       queue.ReviewTaskQueue,
		DeadLetterQueue: queue.ReviewTaskQueue + ".dlq",
		MaxRetries:      5,
		Concurrency:     cfg.WorkerConcurrency,
		ClaimTTL:        15 * time.Minute,
	}

	tracer := enterprise.NewTracer()

	// Entitlement gate. The worker spends a workspace's inference budget, so it
	// must ask what that workspace is entitled to before doing any work - the
	// same Resolver the API and dashboard use, so the three cannot disagree.
	// A worker booted without a resolvable entitlement still starts, but the
	// gate refuses every task rather than running the product unpaid.
	licenseManager, licErr := license.NewManagerFromEnv()
	if licErr != nil {
		slog.Error("Enterprise license configuration is invalid; reviews will be refused", "error", licErr)
	}
	entitlementResolver := license.NewResolver(licenseManager, database.NewLicenseStore(repo), repo)
	executionGate := license.NewExecutionGate(entitlementResolver)
	if licErr == nil {
		if ent := entitlementResolver.Resolve(ctx, uuid.Nil); ent.Tier != license.TierCommunity {
			slog.Info("Worker entitlement loaded", "tier", string(ent.Tier), "seats", ent.SeatLimit())
		} else {
			slog.Warn("Worker booted without an enterprise license; only Community entitlements apply")
		}
	}

	executor := func(execCtx context.Context, task consumer.ReviewTaskPayload) (retFindings []models.CodeFinding, retErr error) {
		execStart := time.Now()
		workerMetrics := telemetry.GetMetrics()
		workerMetrics.ActiveWorkerCount.Inc()
		defer workerMetrics.ActiveWorkerCount.Dec()

		otlpCtx, otlpSpan := observability.GetGlobalTracer().Start(
			execCtx,
			"worker.review_execution",
			observability.WithSpanKind(observability.SpanKindConsumer),
			observability.WithAttributes(map[string]any{
				"task_id":      task.TaskID.String(),
				"workspace_id": task.WorkspaceID.String(),
				"repo":         task.RepoNamespace,
				"pr":           task.PullRequestNumber,
				"head_sha":     task.HeadSHA,
			}),
		)
		defer otlpSpan.End()

		traceCtx, span := tracer.StartSpan(otlpCtx, "worker.review_execution", map[string]any{
			"task_id":      task.TaskID.String(),
			"workspace_id": task.WorkspaceID.String(),
			"repo":         task.RepoNamespace,
			"pr":           task.PullRequestNumber,
			"head_sha":     task.HeadSHA,
		})
		defer span.End()

		rawDiff := task.RawDiff
		var activeAdapter platform.SCMAdapter
		provider := task.Provider
		defer func() {
			outcome := "completed"
			if retErr != nil {
				outcome = "failed"
			}
			providerLabel := string(provider)
			if providerLabel == "" {
				providerLabel = "unknown"
			}
			telemetry.GetObservabilityService().RecordReviewOutcome(providerLabel, outcome, time.Since(execStart))
			for _, f := range retFindings {
				sev := string(f.Severity)
				if sev == "" {
					sev = "unknown"
				}
				cat := f.Category
				if cat == "" {
					cat = "unknown"
				}
				workerMetrics.FindingsDiscovered.WithLabelValues(sev, cat).Inc()
			}
		}()

		// 1. Resolve workspace ID from installation_id or repo namespace
		if repo != nil && task.WorkspaceID == uuid.Nil && task.InstallationID > 0 && provider == models.ProviderGitHub {
			if conn, err := repo.GetIntegrationConnectionByInstallationID(traceCtx, task.InstallationID); err == nil && conn != nil {
				task.WorkspaceID = conn.WorkspaceID
				slog.Info("Resolved workspace ID from GitHub App installation", "installation_id", task.InstallationID, "workspace_id", conn.WorkspaceID)
			}
		}
		if repo != nil && task.WorkspaceID == uuid.Nil && task.RepoNamespace != "" {
			if wsID, err := repo.GetWorkspaceIDByRepoNamespace(traceCtx, string(provider), task.RepoNamespace); err == nil && wsID != uuid.Nil {
				task.WorkspaceID = wsID
				slog.Info("Resolved workspace ID from repository namespace", "repo", task.RepoNamespace, "workspace_id", wsID)
			}
		}

		// 1b. Resolve the tracked repository id and verify tenant boundary.
		//
		// pull_request_reviews.repository_id is a foreign key into
		// tracked_repositories. Without this the review insert violates the
		// constraint and no review row is ever written.
		if repo != nil && task.RepoNamespace != "" {
			if tr, err := repo.GetTrackedRepositoryByNamespace(traceCtx, provider, task.RepoNamespace); err == nil && tr != nil {
				if task.WorkspaceID != uuid.Nil && tr.WorkspaceID != task.WorkspaceID {
					slog.Error("Cross-tenant repository mismatch: task workspace does not match tracked repository workspace",
						"task_workspace", task.WorkspaceID,
						"repo_workspace", tr.WorkspaceID,
						"repo", task.RepoNamespace)
					return nil, fmt.Errorf("refusal: unauthorized repository access for workspace")
				}
				if task.WorkspaceID == uuid.Nil {
					task.WorkspaceID = tr.WorkspaceID
				}
				task.RepositoryID = tr.ID
				slog.Info("Resolved repository ID from namespace", "repo", task.RepoNamespace, "repository_id", tr.ID)
			} else if task.RepositoryID == uuid.Nil && task.WorkspaceID != uuid.Nil && task.InstallationID > 0 {
				if conn, connErr := repo.GetIntegrationConnectionByInstallationID(traceCtx, task.InstallationID); connErr == nil && conn != nil && conn.WorkspaceID == task.WorkspaceID {
					branch := strings.TrimSpace(task.BaseBranch)
					if branch == "" {
						branch = "main"
					}
					if syncedRepo, syncErr := repo.TrackRepository(traceCtx, task.WorkspaceID, provider, task.RepoNamespace, task.RepoNamespace, branch); syncErr == nil && syncedRepo != nil {
						task.RepositoryID = syncedRepo.ID
						slog.Info("Auto-registered repository from verified GitHub App installation", "repo", task.RepoNamespace, "installation_id", task.InstallationID, "repository_id", syncedRepo.ID)
					} else {
						slog.Warn("Could not auto-register repository from installation; review will not persist", "repo", task.RepoNamespace, "error", syncErr)
					}
				} else {
					slog.Warn("Could not resolve repository ID; review will not persist", "repo", task.RepoNamespace, "error", err)
				}
			} else if task.RepositoryID == uuid.Nil {
				slog.Warn("Could not resolve repository ID; review will not persist",
					"repo", task.RepoNamespace, "error", err)
			}
		}

		// Entitlement gate. Runs after the workspace is resolved and before any
		// diff fetch, LLM call or SCM write, so a refused task costs nothing.
		// The requirement comes from the task, not a hardcoded empty string: a
		// task that declares a licensed capability is refused up front when the
		// workspace is not entitled to it.
		requiredFeature := license.FeatureFlag(task.RequiredFeature)
		if decision := executionGate.CheckExecution(traceCtx, task.WorkspaceID, requiredFeature); !decision.Allowed {
			slog.Warn("Review refused by entitlement gate",
				"task_id", task.TaskID.String(),
				"workspace_id", task.WorkspaceID.String(),
				"repo", task.RepoNamespace,
				"reason", string(decision.Reason),
				"tier", string(decision.Tier),
				"detail", decision.Message)
			return nil, decision.RefusalError()
		}

		// Dynamically seed workspace token budget & enforce active trial credit quota
		var planTier string = "COMMUNITY"
		var trialUsageKey string
		var trialCreditConsumed bool
		var isTrialReview bool
		if repo != nil && task.WorkspaceID != uuid.Nil {
			planDetails, usageKey, consumed, trialErr := enforceAndConsumeWorkerTrialCredit(traceCtx, repo, task)
			if trialErr != nil {
				slog.Warn("Review refused by trial credit gate",
					"task_id", task.TaskID.String(),
					"workspace_id", task.WorkspaceID.String(),
					"repo", task.RepoNamespace,
					"error", trialErr)
				return nil, trialErr
			}
			trialUsageKey = usageKey
			trialCreditConsumed = consumed
			isTrialReview = consumed
			if planDetails != nil {
				planTier = planDetails.PlanTier
				if strings.Contains(strings.ToUpper(planDetails.SubscriptionStatus), "TRIAL") {
					isTrialReview = true
				}
				if budgetLimiter != nil {
					budgetLimiter.SetBudget(llm.WorkspaceTokenBudget{
						WorkspaceID:       task.WorkspaceID,
						MonthlyTokenLimit: planDetails.MonthlyTokenLimit,
						BurstLimitPerMin:  planDetails.BurstLimitPerMin,
						UsedThisMonth:     planDetails.MonthlyTokensUsed,
					})
				}
			}
		}

		// 2. Check workspace-specific integration connections (GitHub App installation or per-tenant tokens)
		activeInstallationID := task.InstallationID
		if repo != nil && task.WorkspaceID != uuid.Nil {
			if conns, err := repo.ListIntegrationConnections(traceCtx, task.WorkspaceID); err == nil {
				for _, conn := range conns {
					if !conn.IsConnected || (provider != "" && conn.Provider != provider) {
						continue
					}
					credToken := ""
					if conn.Provider == models.ProviderGitHub && conn.AuthType == "app" && conn.InstallationID > 0 {
						if ghTokenRotator == nil {
							slog.Warn("GitHub App connection exists but AppTokenRotator is not configured", "workspace_id", task.WorkspaceID, "installation_id", conn.InstallationID)
							continue
						}
						tok, err := ghTokenRotator.GetInstallationToken(traceCtx, conn.InstallationID)
						if err != nil {
							slog.Warn("Failed minting GitHub App installation token in worker", "installation_id", conn.InstallationID, "error", err)
							continue
						}
						credToken = tok
						activeInstallationID = conn.InstallationID
					} else {
						decTok, decErr := repo.GetDecryptedIntegrationToken(traceCtx, task.WorkspaceID, conn.Provider)
						if decErr != nil || decTok == "" {
							slog.Warn("Failed decrypting workspace integration token in worker", "provider", conn.Provider, "workspace_id", task.WorkspaceID, "error", decErr)
							continue
						}
						credToken = decTok
					}
					if credToken == "" {
						continue
					}
					adapter, err := platform.NewAdapter(platform.AdapterConfig{
						Provider: conn.Provider,
						Token:    credToken,
					})
					if err == nil {
						activeAdapter = adapter
						provider = conn.Provider
						if rawDiff == "" && task.RepoNamespace != "" && task.PullRequestNumber > 0 {
							if d, err := adapter.FetchDiff(traceCtx, task.RepoNamespace, task.PullRequestNumber); err == nil && d != "" {
								rawDiff = d
								slog.Info("Successfully fetched PR diff via workspace integration adapter", "provider", conn.Provider, "auth_type", conn.AuthType, "repo", task.RepoNamespace, "pr", task.PullRequestNumber)
								break
							}
						} else if rawDiff != "" {
							slog.Info("Bound workspace integration adapter for pre-fetched PR review", "provider", conn.Provider, "auth_type", conn.AuthType, "repo", task.RepoNamespace, "pr", task.PullRequestNumber)
							break
						}
					}
				}
			}
		}

		// 2. Fall back to global SCM router clients (GitHub PAT, GitLab token)
		if (rawDiff == "" || activeAdapter == nil) && task.RepoNamespace != "" && task.PullRequestNumber > 0 {
			// Enforce tenant boundary: do not allow global credentials fallback if repository is unverified/unassigned in this workspace
			if repo != nil && task.WorkspaceID != uuid.Nil && task.RepositoryID == uuid.Nil {
				slog.Warn("Refusing global SCM fallback for unassigned/unverified repository",
					"repo", task.RepoNamespace, "workspace_id", task.WorkspaceID)
			} else if client, err := scmRouter.Resolve(provider, task.RepoNamespace); err == nil && client != nil {
				if activeAdapter == nil {
					activeAdapter = client.AsAdapter()
				}
				if provider == "" {
					provider = client.Provider()
				}
				if rawDiff == "" {
					if d, err := client.FetchDiff(traceCtx, task.RepoNamespace, task.PullRequestNumber); err == nil && d != "" {
						rawDiff = d
						activeAdapter = client.AsAdapter()
						provider = client.Provider()
						slog.Info("Successfully fetched PR diff via global SCM router", "provider", provider, "repo", task.RepoNamespace, "pr", task.PullRequestNumber, "diff_bytes", len(rawDiff))
					} else if err != nil {
						slog.Warn("Failed to fetch PR diff via global SCM router", "provider", provider, "error", err, "repo", task.RepoNamespace, "pr", task.PullRequestNumber)
					}
				}
			}
		}

		// Legacy direct GitHub fallback if still unpopulated
		if rawDiff == "" && githubClient != nil && task.RepoNamespace != "" && task.PullRequestNumber > 0 {
			if repo != nil && task.WorkspaceID != uuid.Nil && task.RepositoryID == uuid.Nil {
				slog.Warn("Refusing legacy GitHub fallback for unassigned/unverified repository",
					"repo", task.RepoNamespace, "workspace_id", task.WorkspaceID)
			} else {
				parts := strings.Split(task.RepoNamespace, "/")
				if len(parts) == 2 {
					fetchedDiff, err := githubClient.FetchPullRequestDiff(traceCtx, parts[0], parts[1], task.PullRequestNumber)
					if err == nil {
						rawDiff = fetchedDiff
						slog.Info("Successfully fetched pull request diff from legacy GitHub client", "repo", task.RepoNamespace, "pr", task.PullRequestNumber, "diff_bytes", len(rawDiff))
					}
				}
			}
		}

		if activeAdapter != nil && task.RepoNamespace != "" && task.PullRequestNumber > 0 && (task.HeadSHA == "" || task.BaseSHA == "" || task.Title == "") {
			if prMeta, metaErr := activeAdapter.FetchPullRequest(traceCtx, task.RepoNamespace, task.PullRequestNumber); metaErr == nil && prMeta != nil {
				if task.HeadSHA == "" {
					task.HeadSHA = prMeta.HeadSHA
				}
				if task.BaseSHA == "" {
					task.BaseSHA = prMeta.BaseSHA
				}
				if task.Title == "" {
					task.Title = prMeta.Title
				}
				if task.BaseBranch == "" {
					task.BaseBranch = prMeta.TargetBranch
				}
				if task.Sender == "" {
					task.Sender = prMeta.Author
				}
			}
		}

		reviewTask := buildReviewExecutionTask(task, rawDiff, activeInstallationID, provider, activeAdapter)
		reviewTask.IsTrial = isTrialReview
		workerTimeout := 15 * time.Minute
		switch strings.ToUpper(strings.TrimSpace(planTier)) {
		case "ENTERPRISE", "CUSTOM", "ENT":
			workerTimeout = 60 * time.Minute
		case "TEAM", "PLUS", "PRO", "TEAMS", "STARTER":
			workerTimeout = 30 * time.Minute
		default:
			workerTimeout = 15 * time.Minute
		}
		reviewCtx, reviewCancel := context.WithTimeout(traceCtx, workerTimeout)
		defer reviewCancel()

		// Real-time superseded commit cancellation listener (Rapid Force-Push protection)
		var redisRawClient *redis.Client
		if cacheClient != nil {
			redisRawClient = cacheClient.Raw()
		}
		repoIDStr := ""
		if task.RepositoryID != uuid.Nil {
			repoIDStr = task.RepositoryID.String()
		}
		stopWatcher := cancellation.WatchSuperseded(
			reviewCtx,
			redisRawClient,
			task.RepoNamespace,
			repoIDStr,
			task.PullRequestNumber,
			task.HeadSHA,
			func(newerSHA string) {
				slog.Warn("Cancelling review for superseded commit (rapid force-push)",
					"task_id", task.TaskID.String(),
					"pr", task.PullRequestNumber,
					"old_sha", task.HeadSHA,
					"new_sha", newerSHA,
				)
				reviewCancel()
			},
		)
		defer stopWatcher()

		if err := orchestrator.ProcessReview(reviewCtx, reviewTask); err != nil {
			if trialCreditConsumed && repo != nil {
				refundWorkerTrialCreditOnPreLLMFailure(traceCtx, repo, task.WorkspaceID, trialUsageKey)
			}
			span.RecordError(err)
			return nil, err
		}
		findings, err := repo.GetReviewFindings(traceCtx, task.TaskID)
		if err != nil {
			span.RecordError(err)
			return nil, err
		}
		return findings, nil
	}

	notifEngine := buildWorkerNotificationEngine(repo, cacheClient, broker, cfg)

	emailSender := mailer.NewSender(mailer.SMTPConfig{
		Host:     cfg.SMTPHost,
		Port:     cfg.SMTPPort,
		Username: cfg.SMTPUsername,
		Password: cfg.SMTPPassword,
		From:     cfg.SMTPFrom,
	})
	if smtpSender, ok := emailSender.(*mailer.SMTPSender); ok {
		pubURL := cfg.APIPublicURL
		if pubURL == "" {
			pubURL = cfg.AppBaseURL
		}
		smtpSender.ConfigureUnsubscribe(repo, cfg.JWTSecret, pubURL)
		smtpSender.ConfigureDeadLetter(repo)
	}

	// Initialize Billing Service before outbox relay & RabbitMQ consumers so both paths can process billing events.
	billingService := razorpay.NewBillingService(repo, budgetLimiter, emailSender, cfg.AppBaseURL, cfg.RazorpayKeyID, cfg.RazorpayKeySecret, cfg.RazorpayWebhookSecret)

	var workerPool *consumer.WorkerPool
	var reviewConsumer *consumer.ReviewConsumer

	// Code Review Role: RabbitMQ review queue consumers & outbox relay
	if workerRole == worker.RoleCodeReview || workerRole == worker.RoleAll {
		reviewConsumer = consumer.NewReviewConsumer(consumerCfg, inbox, executor)
		workerPool = consumer.NewWorkerPool(consumerCfg.Concurrency, reviewConsumer)
		workerPool.Start(ctx)

		// Outbox Relay goroutine: polls PostgreSQL outbox_events and publishes to RabbitMQ (or processes in-process when broker is nil)
		go runOutboxRelay(ctx, repo, broker, reviewConsumer, sandboxLeaseMgr, ghTokenRotator, notifEngine, billingService, budgetLimiter)
		slog.Info("Worker code review consumers and outbox relay activated", "concurrency", consumerCfg.Concurrency)
	} else {
		slog.Info("Worker code review consumers disabled (WORKER_ROLE=analytics)")
	}

	// Background Maintenance Cron Scheduler (Watchdog, Seat Pruner, Session Cleanup, DORA Rollup, PR Approvals, Rule Learning, Feedback Sync, Orphaned Sessions, Spend Limit, Repo Report, Sandbox Reaper)
	cronScheduler := cron.NewScheduler()
	if workerRole == worker.RoleCodeReview || workerRole == worker.RoleAll {
		cronScheduler.Register(cron.NewStaleReviewWatchdog(repo, 15*time.Minute, 30))
		cronScheduler.Register(cron.NewCheckPRApprovalCron(repo, 5*time.Minute, 25))
		cronScheduler.Register(cron.NewRuleLearningCron(repo, 30*time.Minute))
		cronScheduler.Register(cron.NewReviewFeedbackCron(repo, 10*time.Minute))
		cronScheduler.Register(cron.NewClassifyOrphanedSessionsCron(repo, 15*time.Minute, 30, 25))
		cronScheduler.Register(cron.NewRepoReportCron(repo, 24*time.Hour, 15))
		workerSCMHTTP := &http.Client{Timeout: 30 * time.Second}
		workerSCMProviders := map[models.SCMProvider]platformcontracts.ICodeManagementService{
			models.ProviderGitHub: platformgithub.NewGitHubService(platformgithub.GitHubServiceConfig{
				HTTPClient:     workerSCMHTTP,
				TokenRotator:   ghTokenRotator,
				DefaultTimeout: 30 * time.Second,
			}),
			models.ProviderGitLab: platformgitlab.NewGitLabService(platformgitlab.GitLabServiceConfig{
				HTTPClient:     workerSCMHTTP,
				DefaultTimeout: 30 * time.Second,
			}),
			models.ProviderBitbucket: platformbitbucket.NewBitbucketService(nil, nil),
		}
		workerSCMResolver := apiservices.NewSCMContextResolver(repo, workerSCMProviders, ghTokenRotator)
		cronScheduler.Register(cron.NewSecurityScanScheduler(repo, 5*time.Minute, func(sCtx context.Context, wsID, repoID, scanID uuid.UUID, mode string, modelID *string, maxUsd *float64, maxTokens *int64) {
			apiservices.ExecuteDeepSecurityScan(sCtx, repo, workerSCMResolver, aiGateway, wsID, repoID, scanID, mode, modelID, maxUsd, maxTokens)
		}))
		// Background sandbox lease sweeper & idle-kill daemons
		cronScheduler.Register(lease.NewReaperCronJob(sandboxReaper))
		cronScheduler.Register(lease.NewIdleKillCronJob(sandboxReaper))
	}

	if workerRole == worker.RoleAnalytics || workerRole == worker.RoleAll {
		cronScheduler.Register(cron.NewLicenseSeatPruner(repo, 24*time.Hour, 30).WithMailer(emailSender, cfg.AppBaseURL))
		cronScheduler.Register(cron.NewTrialLifecycleCron(repo, 1*time.Hour).WithMailer(emailSender, cfg.AppBaseURL))
		cronScheduler.Register(cron.NewBillingLifecycleCron(repo, 15*time.Minute).WithMailer(emailSender, cfg.AppBaseURL))
		if rawDisp, ok := emailSender.(cron.RawEmailDispatcher); ok {
			cronScheduler.Register(cron.NewEmailDeadLetterCron(repo, rawDisp, 5*time.Minute))
		}
		cronScheduler.Register(cron.NewSSOSessionCleanup(repo, 1*time.Hour))
		cronScheduler.Register(cron.NewDORAAggregatorCron(repo, 6*time.Hour))
		cronScheduler.Register(cron.NewSpendLimitAlertCron(repo, 1*time.Hour))
		var rzpClient *razorpay.RazorpayClient
		if cfg.RazorpayKeyID != "" && cfg.RazorpayKeySecret != "" {
			rzpClient = razorpay.NewRazorpayClient(cfg.RazorpayKeyID, cfg.RazorpayKeySecret)
		}
		cronScheduler.Register(cron.NewPaymentReconciliationCron(repo, rzpClient, 30*time.Minute))

		// Self-hosted anonymous heartbeat beacon (24h schedule with transparency boot notice)
		beaconStore := beacon.NewPostgresTelemetryStateStore(dbClient.Pool)
		_ = beaconStore.EnsureTable(ctx)
		beaconCollector := beacon.NewHeartbeatCollectorService(dbClient, logger)
		beaconTransport := beacon.NewBeaconHTTPProvider(logger)
		beaconService := beacon.NewSelfHostedBeaconService(beaconStore, beaconCollector, beaconTransport, logger)
		cronScheduler.Register(beacon.NewBeaconCronJob(beaconService, logger))
	}
	cronScheduler.Start(ctx)
	telemetry.StartHeartbeatLoop(ctx, "review-worker", os.Getenv("API_BETTERSTACK_HEARTBEAT_REVIEW_MONITOR_URL"), 60*time.Second)
	telemetry.StartHeartbeatLoop(ctx, "outbox-relay", os.Getenv("API_BETTERSTACK_HEARTBEAT_OUTBOX_URL"), 60*time.Second)
	shutdownMetrics := telemetry.StartGrafanaMetricsPusher(ctx, "scandrix-worker", 60*time.Second)

	// RabbitMQ Consumer workers
	var notifConsumer *notifconsumer.NotificationConsumer
	if broker != nil && (workerRole == worker.RoleCodeReview || workerRole == worker.RoleAll) {
		go runConsumer(ctx, broker, workerPool, reviewConsumer)
		go runBillingConsumer(ctx, broker, repo, billingService, budgetLimiter)
		go runSandboxInvalidateConsumer(ctx, broker, sandboxLeaseMgr)
		go runLifecycleConsumer(ctx, broker, repo, ghTokenRotator)
		if amqpConn := broker.AMQPConnection(); amqpConn != nil && notifEngine != nil {
			notifConsumer = notifconsumer.NewNotificationConsumer(amqpConn, notifEngine.Dispatcher, "")
			if startErr := notifConsumer.Start(ctx); startErr != nil {
				slog.Warn("Failed starting RabbitMQ notification consumer", "error", startErr)
				notifConsumer = nil
			} else {
				slog.Info("RabbitMQ notification consumer active")
			}
		}
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	slog.Info("Worker daemon received shutdown signal, draining active tasks...", "timeout_ms", cfg.WorkerDrainTimeoutMs)
	if notifConsumer != nil {
		notifConsumer.Stop()
	}
	drainMgr := worker.NewDrainManager(cfg.WorkerDrainTimeoutMs)
	drainMgr.Drain(cancel, cronScheduler, workerPool)
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if batchSpanProc != nil {
		_ = batchSpanProc.Shutdown(shutdownCtx)
	}
	shutdownMetrics(shutdownCtx)
	shutdownLogs(shutdownCtx)
	slog.Info("Worker daemon terminated gracefully")
}

// ═══════════════════════════════════════════════════════════════
// 7. OUTBOX RELAY PUBLISHER (PostgreSQL outbox events to RabbitMQ)
// ═══════════════════════════════════════════════════════════════
func runOutboxRelay(ctx context.Context, repo *database.Repository, broker *queue.Broker, reviewConsumer *consumer.ReviewConsumer, sandboxLeaseMgr contracts.ISandboxLeaseManager, rotator *platformgithub.AppTokenRotator, notifEngine *notifications.Engine, billingSvc *razorpay.BillingService, budgetLimiter *llm.TokenBudgetLimiter) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	var lastBrokerWarn time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var (
				events []models.OutboxRecord
				err    error
			)
			if broker == nil {
				if time.Since(lastBrokerWarn) > 30*time.Second {
					slog.Warn("Outbox relay running in-process fallback only (lifecycle + sandbox invalidation + notifications): RabbitMQ broker is not connected")
					lastBrokerWarn = time.Now()
				}
				events, err = repo.FetchPendingInProcessOutboxEvents(ctx, 50)
			} else {
				events, err = repo.FetchPendingOutboxEvents(ctx, 50)
			}
			if err != nil {
				continue
			}
			if len(events) == 0 {
				telemetry.GetMetrics().RecordOutboxRelayStats(0, 0, 0, 0)
				continue
			}

			oldestCreatedAt := events[0].CreatedAt
			for _, evt := range events[1:] {
				if evt.CreatedAt.Before(oldestCreatedAt) {
					oldestCreatedAt = evt.CreatedAt
				}
			}
			batchPublished := 0
			batchFailed := 0

			for _, evt := range events {
				// Sandbox invalidation is consumed in-process via transactional outbox relay
				if evt.EventType == contracts.RoutingKeySandboxInvalidate {
					var invalPayload contracts.SandboxInvalidatePayload
					if err := json.Unmarshal(evt.Payload, &invalPayload); err == nil && invalPayload.PrKey != "" {
						if sandboxLeaseMgr != nil {
							if err := sandboxLeaseMgr.Invalidate(ctx, invalPayload.PrKey); err != nil {
								slog.Warn("Failed in-process sandbox invalidation", "pr_key", invalPayload.PrKey, "error", err)
							} else {
								slog.Info("[SANDBOX-RELAY] Sandbox invalidated via outbox in-process", "pr_key", invalPayload.PrKey, "reason", invalPayload.Reason)
							}
						}
					}
					// Fan out to RabbitMQ SandboxInvalidateQueue if broker is connected for multi-node worker clusters
					if broker != nil {
						_ = broker.Publish(ctx, queue.SandboxInvalidateQueue, evt.Payload)
					}
					_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
					continue
				}

				// Route notification, spend limit alert, and cron digest outbox events through NotificationEngine
				if notifMsg, isNotif, tErr := notifconsumer.TranslateOutboxNotificationEvent(evt); isNotif {
					if tErr != nil {
						_ = repo.MarkOutboxEventFailed(ctx, evt.ID, tErr.Error())
						continue
					}
					if broker != nil {
						msgBytes, mErr := json.Marshal(notifMsg)
						if mErr != nil {
							_ = repo.MarkOutboxEventFailed(ctx, evt.ID, mErr.Error())
							continue
						}
						if pubErr := broker.PublishExchange(ctx, "notification.exchange", "notification."+string(notifMsg.Event), msgBytes); pubErr != nil {
							_ = repo.MarkOutboxEventFailed(ctx, evt.ID, pubErr.Error())
						} else {
							_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						}
					} else if notifEngine != nil && notifEngine.Dispatcher != nil {
						if dErr := notifEngine.Dispatcher.Dispatch(ctx, *notifMsg); dErr != nil {
							_ = repo.MarkOutboxEventFailed(ctx, evt.ID, dErr.Error())
						} else {
							_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						}
					}
					continue
				}

				if broker == nil {
					if strings.HasPrefix(evt.EventType, "scm.pull_request.") || strings.HasPrefix(evt.EventType, "github.pull_request.") {
						if targetQueue, shouldPublish := resolveOutboxTargetQueue(evt.EventType); !shouldPublish || targetQueue == "" {
							_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
							continue
						}
						if reviewConsumer == nil {
							_ = repo.MarkOutboxEventFailed(ctx, evt.ID, "review consumer unavailable in worker")
							continue
						}
						var task consumer.ReviewTaskPayload
						if uErr := json.Unmarshal(evt.Payload, &task); uErr != nil {
							_ = repo.MarkOutboxEventFailed(ctx, evt.ID, uErr.Error())
							continue
						}
						if evt.WorkspaceID != uuid.Nil && task.WorkspaceID == uuid.Nil {
							task.WorkspaceID = evt.WorkspaceID
						}
						res := reviewConsumer.ProcessTask(ctx, task)
						if res.Status == consumer.TaskStatusRetry && res.ErrorMsg != "" {
							_ = repo.MarkOutboxEventFailed(ctx, evt.ID, res.ErrorMsg)
						} else {
							_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						}
					} else if strings.HasPrefix(evt.EventType, "scm.lifecycle.") {
						if lErr := handleLifecycleEvent(ctx, repo, rotator, evt.Payload); lErr != nil {
							_ = repo.MarkOutboxEventFailed(ctx, evt.ID, lErr.Error())
						} else {
							_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						}
					} else if strings.HasPrefix(evt.EventType, "billing.") {
						if bErr := handleWorkerBillingMessage(ctx, repo, billingSvc, budgetLimiter, evt.EventType, evt.Payload); bErr != nil {
							_ = repo.MarkOutboxEventFailed(ctx, evt.ID, bErr.Error())
						} else {
							_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						}
					}
					continue
				}

				if broker != nil {
					targetQueue, shouldPublish := resolveOutboxTargetQueue(evt.EventType)
					if !shouldPublish {
						slog.Debug("Skipping non-executable outbox event without queue fan-out",
							"event_id", evt.ID, "event_type", evt.EventType)
						_ = repo.MarkOutboxEventPublished(ctx, evt.ID)
						continue
					}

					var priority uint8 = 1 // Default Community tier priority
					if evt.WorkspaceID != uuid.Nil && repo != nil {
						if planDetails, err := repo.GetWorkspacePlanDetails(ctx, evt.WorkspaceID); err == nil && planDetails != nil {
							switch strings.ToUpper(strings.TrimSpace(planDetails.PlanTier)) {
							case "ENTERPRISE", "CUSTOM", "ENT":
								priority = 9 // Urgent Enterprise SLA
							case "TEAM", "PLUS", "PRO", "TEAMS", "STARTER":
								priority = 5 // Standard Team SLA
							default:
								priority = 1 // Free Community SLA
							}
						}
					}

					if err := broker.PublishWithPriority(ctx, targetQueue, evt.Payload, priority); err == nil {
						if markErr := repo.MarkOutboxEventPublished(ctx, evt.ID); markErr != nil {
							// Published but unmarked: the relay re-publishes after the reclaim
							// window, so the consumer inbox claim has to dedupe it.
							slog.Error("Outbox event published but not marked",
								"event_id", evt.ID, "event_type", evt.EventType,
								"queue", targetQueue, "error", markErr)
							batchFailed++
						} else {
							batchPublished++
						}
					} else {
						batchFailed++
						if markErr := repo.MarkOutboxEventFailed(ctx, evt.ID, err.Error()); markErr != nil {
							// Publish and persist both failed: the row stays PROCESSING and is
							// only reclaimed after the 5 minute window. Never silent.
							slog.Error("Outbox publish failed and failure could not be recorded",
								"event_id", evt.ID, "event_type", evt.EventType,
								"queue", targetQueue, "publish_error", err, "mark_error", markErr)
						}
					}
				}
			}
			telemetry.GetMetrics().RecordOutboxRelayStats(len(events), time.Since(oldestCreatedAt), batchPublished, batchFailed)
		}
	}
}

// ═══════════════════════════════════════════════════════════════
// 8. RABBITMQ CONSUMER LOOP (Worker pool dispatch & error handling)
// ═══════════════════════════════════════════════════════════════
func runConsumer(ctx context.Context, broker *queue.Broker, pool *consumer.WorkerPool, rConsumer *consumer.ReviewConsumer) {
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		deliveries, err := broker.Consume(queue.ReviewTaskQueue, 16)
		if err != nil {
			slog.Error("Failed to start queue consumer, retrying...", "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = time.Second // Reset backoff on successful channel establishment

		slog.Info("RabbitMQ review task consumer active with worker pool")
		channelClosed := false
		for !channelClosed {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-deliveries:
				if !ok {
					slog.Warn("Consumer delivery channel closed, reconnecting consumer...")
					channelClosed = true
					time.Sleep(1 * time.Second)
					break
				}

				var task consumer.ReviewTaskPayload
				if err := json.Unmarshal(msg.Body, &task); err != nil {
					slog.Error("Malformed task payload, routing to dead letter", "error", err)
					_ = msg.Nack(false, false)
					continue
				}

				// Ensure TaskID and EventID are never nil if any identifier was present
				if task.TaskID == uuid.Nil {
					if task.EventID != uuid.Nil {
						task.TaskID = task.EventID
					} else if task.ID != uuid.Nil {
						task.TaskID = task.ID
					}
				}
				if task.EventID == uuid.Nil {
					task.EventID = task.TaskID
				}

				delivery := msg
				accepted := pool.SubmitJob(consumer.WorkerJob{
					Task: task,
					OnComplete: func(res consumer.TaskExecutionResult) {
						switch res.Status {
						case consumer.TaskStatusSuccess, consumer.TaskStatusDuplicate:
							_ = delivery.Ack(false)
						case consumer.TaskStatusDeadLetter:
							slog.Error("Task exceeded max retries, moved to DLQ", "task_id", task.TaskID, "attempts", res.AttemptCount, "error", res.ErrorMsg)
							if broker != nil {
								task.AttemptCount = res.AttemptCount
								dlqPayload, err := json.Marshal(task)
								if err == nil {
									dlqCtx, dlqCancel := context.WithTimeout(ctx, 15*time.Second)
									_ = broker.Publish(dlqCtx, queue.ReviewTaskQueue+".dlq", dlqPayload)
									dlqCancel()
								}
							}
							_ = delivery.Ack(false)
						case consumer.TaskStatusRetry:
							slog.Warn("Task execution temporary error, republishing with retry state", "task_id", task.TaskID, "attempt", res.AttemptCount, "error", res.ErrorMsg)
							republished := false
							if broker != nil {
								task.AttemptCount = res.AttemptCount
								updatedPayload, err := json.Marshal(task)
								if err == nil {
									delayMs := int64(res.AttemptCount) * 5000
									retryCtx, retryCancel := context.WithTimeout(ctx, 15*time.Second)
									if err := broker.PublishDelayed(retryCtx, queue.ReviewTaskQueue, updatedPayload, delayMs); err == nil {
										republished = true
									}
									retryCancel()
								}
							}
							if republished {
								_ = delivery.Ack(false)
							} else {
								_ = delivery.Nack(false, true)
							}
						}
					},
				})
				if !accepted {
					slog.Warn("Worker pool shutting down, requeuing delivery", "task_id", task.TaskID)
					_ = delivery.Nack(false, true)
				}
			}
		}
	}
}

// ═══════════════════════════════════════════════════════════════
// 9. BILLING OUTBOX CONSUMER LOOP (Asynchronous payment webhooks)
// ═══════════════════════════════════════════════════════════════
func runBillingConsumer(ctx context.Context, broker *queue.Broker, repo *database.Repository, billingSvc *razorpay.BillingService, budgetLimiter *llm.TokenBudgetLimiter) {
	if billingSvc == nil && repo == nil {
		return
	}
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		deliveries, err := broker.Consume(queue.BillingEventQueue, 8)
		if err != nil {
			slog.Error("Failed to start billing queue consumer, retrying...", "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = time.Second

		slog.Info("RabbitMQ billing event consumer active")
		channelClosed := false
		for !channelClosed {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-deliveries:
				if !ok {
					slog.Warn("Billing consumer delivery channel closed, reconnecting consumer...")
					channelClosed = true
					time.Sleep(1 * time.Second)
					break
				}

				processCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
				err := handleWorkerBillingMessage(processCtx, repo, billingSvc, budgetLimiter, "", msg.Body)
				cancel()

				if err != nil {
					slog.Error("Failed to process billing event from queue", "error", err)
					_ = msg.Nack(false, false)
				} else {
					_ = msg.Ack(false)
				}
			}
		}
	}
}

// ═══════════════════════════════════════════════════════════════
// 10. SANDBOX INVALIDATION CONSUMER LOOP (Distributed multi-pod invalidation)
// ═══════════════════════════════════════════════════════════════
func runSandboxInvalidateConsumer(ctx context.Context, broker *queue.Broker, leaseMgr contracts.ISandboxLeaseManager) {
	if leaseMgr == nil || broker == nil {
		return
	}
	invConsumer := consumer.NewSandboxInvalidateConsumer(leaseMgr)
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		deliveries, err := broker.Consume(queue.SandboxInvalidateQueue, 4)
		if err != nil {
			slog.Error("Failed to start sandbox invalidate queue consumer, retrying...", "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = time.Second

		slog.Info("RabbitMQ sandbox invalidate consumer active")
		channelClosed := false
		for !channelClosed {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-deliveries:
				if !ok {
					slog.Warn("Sandbox invalidate consumer delivery channel closed, reconnecting consumer...")
					channelClosed = true
					time.Sleep(1 * time.Second)
					break
				}

				processCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				err := invConsumer.ProcessMessage(processCtx, msg.Body)
				cancel()

				if err != nil {
					slog.Error("Failed to process sandbox invalidation event", "error", err)
					_ = msg.Nack(false, false)
				} else {
					_ = msg.Ack(false)
				}
			}
		}
	}
}

type workerGitHubTokenProvider struct {
	rotator       *platformgithub.AppTokenRotator
	fallbackToken string
}

func (p *workerGitHubTokenProvider) GetInstallationToken(ctx context.Context, installationID int64) (string, error) {
	if installationID > 0 && p.rotator != nil {
		return p.rotator.GetInstallationToken(ctx, installationID)
	}
	if p.fallbackToken != "" {
		return p.fallbackToken, nil
	}
	return "", fmt.Errorf("github installation_id %d unavailable and no fallback token configured", installationID)
}

// ═══════════════════════════════════════════════════════════════
// 11. SCM LIFECYCLE CONSUMER LOOP (GitHub App installation events)
// ═══════════════════════════════════════════════════════════════
func runLifecycleConsumer(ctx context.Context, broker *queue.Broker, repo *database.Repository, rotator *platformgithub.AppTokenRotator) {
	if repo == nil || broker == nil {
		return
	}
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		deliveries, err := broker.Consume(queue.LifecycleEventQueue, 4)
		if err != nil {
			slog.Error("Failed to start lifecycle queue consumer, retrying...", "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = time.Second

		slog.Info("RabbitMQ SCM lifecycle consumer active")
		channelClosed := false
		for !channelClosed {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-deliveries:
				if !ok {
					slog.Warn("Lifecycle consumer delivery channel closed, reconnecting consumer...")
					channelClosed = true
					time.Sleep(1 * time.Second)
					break
				}

				processCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				err := handleLifecycleEvent(processCtx, repo, rotator, msg.Body)
				cancel()

				if err != nil {
					slog.Error("Failed processing SCM lifecycle event", "error", err)
					_ = msg.Nack(false, false)
				} else {
					_ = msg.Ack(false)
				}
			}
		}
	}
}

func handleLifecycleEvent(ctx context.Context, repo *database.Repository, rotator *platformgithub.AppTokenRotator, body []byte) error {
	var evt ingestion.NormalizedWebhookEvent
	if err := json.Unmarshal(body, &evt); err != nil {
		return fmt.Errorf("invalid lifecycle payload: %w", err)
	}
	if evt.InstallationID <= 0 {
		return nil
	}

	switch evt.Action {
	case ingestion.ActionInstallationDeleted:
		return repo.SetGitHubInstallationActiveStatus(ctx, evt.InstallationID, false)

	case ingestion.ActionInstallationCreated:
		wsID := evt.WorkspaceID
		if wsID == uuid.Nil {
			if conn, err := repo.GetIntegrationConnectionByInstallationID(ctx, evt.InstallationID); err == nil && conn != nil {
				wsID = conn.WorkspaceID
			}
		}
		if wsID != uuid.Nil {
			repoCount := fetchInstallationRepoCount(ctx, rotator, evt.InstallationID, len(evt.Repositories))
			if err := repo.UpsertGitHubAppInstallation(ctx, wsID, evt.RepoNamespace, evt.InstallationID, repoCount); err != nil {
				return err
			}
			for _, repoFullName := range evt.Repositories {
				if strings.TrimSpace(repoFullName) != "" {
					_, _ = repo.TrackRepository(ctx, wsID, models.ProviderGitHub, repoFullName, repoFullName, "main")
				}
			}
		}
		return repo.SetGitHubInstallationActiveStatus(ctx, evt.InstallationID, true)

	case ingestion.ActionReposRemoved:
		wsID := evt.WorkspaceID
		if wsID == uuid.Nil {
			if conn, err := repo.GetIntegrationConnectionByInstallationID(ctx, evt.InstallationID); err == nil && conn != nil {
				wsID = conn.WorkspaceID
			}
		}
		if wsID != uuid.Nil && len(evt.Repositories) > 0 {
			if err := repo.DeactivateTrackedRepositoriesByNamespace(ctx, wsID, models.ProviderGitHub, evt.Repositories); err != nil {
				return err
			}
			if count := fetchInstallationRepoCount(ctx, rotator, evt.InstallationID, -1); count >= 0 {
				_ = repo.UpdateIntegrationRepoCount(ctx, wsID, count)
			}
		}
		return nil

	case ingestion.ActionReposAdded:
		wsID := evt.WorkspaceID
		if wsID == uuid.Nil {
			if conn, err := repo.GetIntegrationConnectionByInstallationID(ctx, evt.InstallationID); err == nil && conn != nil {
				wsID = conn.WorkspaceID
			}
		}
		if wsID != uuid.Nil {
			for _, repoFullName := range evt.Repositories {
				if strings.TrimSpace(repoFullName) != "" {
					_, _ = repo.TrackRepository(ctx, wsID, models.ProviderGitHub, repoFullName, repoFullName, "main")
				}
			}
			if count := fetchInstallationRepoCount(ctx, rotator, evt.InstallationID, -1); count >= 0 {
				_ = repo.UpdateIntegrationRepoCount(ctx, wsID, count)
			}
		}
		return repo.SetGitHubInstallationActiveStatus(ctx, evt.InstallationID, true)
	}

	return nil
}

func fetchInstallationRepoCount(ctx context.Context, rotator *platformgithub.AppTokenRotator, installationID int64, fallback int) int {
	if rotator == nil || installationID <= 0 {
		return fallback
	}
	tok, err := rotator.GetInstallationToken(ctx, installationID)
	if err != nil || tok == "" {
		return fallback
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/installation/repositories?per_page=1", nil)
	if err != nil {
		return fallback
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ScanDrix-Worker")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fallback
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fallback
	}
	var body struct {
		TotalCount int `json:"total_count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return fallback
	}
	return body.TotalCount
}

// resolveOutboxTargetQueue maps an outbox event type to its target RabbitMQ queue.
// Non-reviewable informational events (such as ignored/closed PR markers) return shouldPublish=false
// so the relay marks them published without enqueueing dead review jobs.
func resolveOutboxTargetQueue(eventType string) (targetQueue string, shouldPublish bool) {
	switch strings.TrimSpace(eventType) {
	case "scm.pull_request.ignored", "scm.pull_request.closed":
		return "", false
	}
	if strings.HasPrefix(eventType, "billing.") {
		return queue.BillingEventQueue, true
	}
	if strings.HasPrefix(eventType, "scm.lifecycle.") {
		return queue.LifecycleEventQueue, true
	}
	return queue.ReviewTaskQueue, true
}

// buildReviewExecutionTask converts a queue consumer payload and resolved SCM context into
// an orchestrator ExecutionTask while preserving pre-fetched diffs and manual trigger flags.
func buildReviewExecutionTask(
	task consumer.ReviewTaskPayload,
	rawDiff string,
	activeInstallationID int64,
	provider models.SCMProvider,
	activeAdapter platform.SCMAdapter,
) review.ExecutionTask {
	if rawDiff == "" {
		rawDiff = task.RawDiff
	}
	return review.ExecutionTask{
		ReviewID:       task.TaskID,
		WorkspaceID:    task.WorkspaceID,
		RepositoryID:   task.RepositoryID,
		RepoNamespace:  task.RepoNamespace,
		PullNumber:     task.PullRequestNumber,
		Title:          task.Title,
		BaseBranch:     task.BaseBranch,
		InstallationID: activeInstallationID,
		HeadSHA:        task.HeadSHA,
		BaseSHA:        task.BaseSHA,
		Author:         task.Sender,
		RawDiff:        rawDiff,
		CustomRules:    task.CustomRules,
		CheckRunID:     task.CheckRunID,
		Manual:         task.Manual,
		Provider:       provider,
		SCMAdapter:     activeAdapter,
	}
}
