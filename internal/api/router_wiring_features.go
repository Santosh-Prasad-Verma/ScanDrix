package api

import (
	"context"

	"errors"
	"log/slog"

	"os"

	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/persistence"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/runner"
	"github.com/scandrix/backend/internal/agents/businessrules"
	"github.com/scandrix/backend/internal/agents/conversation"

	"github.com/scandrix/backend/internal/api/controllers"

	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/config"

	"github.com/scandrix/backend/internal/database"

	"github.com/scandrix/backend/internal/enterprise/rbac"

	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"

	"github.com/scandrix/backend/internal/netguard"

	"github.com/scandrix/backend/internal/platformdata/application/usecases"
	platformRepo "github.com/scandrix/backend/internal/platformdata/infrastructure/repositories"
	"github.com/scandrix/backend/internal/provenance/intoto"

	"github.com/scandrix/backend/internal/queue/relay"

	"github.com/scandrix/backend/internal/review/artifacts"
	"github.com/scandrix/backend/internal/review/fixcommits"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/internal/review/releasenotes"

	"github.com/scandrix/backend/internal/scan"

	"github.com/scandrix/backend/internal/security/surface"

	apiservices "github.com/scandrix/backend/internal/api/services"
	webhookControllers "github.com/scandrix/backend/internal/webhooks/controllers"
	"github.com/scandrix/backend/internal/webhooks/ingestion"

	"github.com/scandrix/backend/internal/platform/domain/commands"

	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════

// wireFeatureAndWebhookDeps wires PR, deep security, AI agent, governance, and webhook controllers.
func wireFeatureAndWebhookDeps(cfg RouterConfig, policyEngine *rbac.PolicyEngine, d *routerDeps, wctx *routerWiringContext) {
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
	pgAnalytics := database.NewPostgresAnalyticsRepository(wctx.dbClient).WithCache(cfg.CacheClient)
	cockpitCtrl := controllers.NewCockpitController(cfg.Repo).
		// Analytics reads the same client as the rest of the data access layer, so
		// every metric it returns is the workspace's own rows.
		WithAnalytics(pgAnalytics).
		WithEntitlements(cfg.EntitlementResolver())
	scmResolver := apiservices.NewSCMContextResolver(cfg.Repo, cfg.SCMProviders, cfg.GitHubTokenRotator)
	d.codeCtrl.SetSCMResolver(scmResolver)
	d.codeCtrl.SetReviewTrigger(d.reviewCtrl.TriggerOnboardingReview)
	d.drixyModule.RulesController.WithSCMContext(cfg.Repo, scmResolver).WithEntitlements(cfg.EntitlementResolver())
	if cfg.Repo != nil && cfg.Repo.Client() != nil {
		d.drixyModule.RulesController.WithCommandPreferencesStore(commands.NewPgPreferencesStore(cfg.Repo.Client()))
	}
	secScanCtrl := controllers.NewSecurityScanController(cfg.Repo, scmResolver).WithLLMGateway(wctx.llmGw)
	if cfg.RegisterShutdown != nil {
		cfg.RegisterShutdown(secScanCtrl.Drain)
	}
	secDispatcher := apiservices.NewDeepScanDispatcher(cfg.Repo, scmResolver, wctx.llmGw, 2, 16)
	if cfg.RegisterShutdown != nil {
		cfg.RegisterShutdown(secDispatcher.Drain)
	}
	secV2Ctrl := controllers.NewSecurityV2Controller(cfg.Repo, scmResolver, cfg.SandboxProvider).
		WithScanDispatcher(secDispatcher)
	if rawOOBURL := strings.TrimSpace(os.Getenv("SCANDRIX_OOB_PUBLIC_URL")); rawOOBURL != "" {
		if _, err := netguard.ValidateExternalHTTPSURL(rawOOBURL); err == nil {
			secV2Ctrl.WithPublicOOBBaseURL(rawOOBURL)
		} else {
			slog.Warn("Ignoring invalid SCANDRIX_OOB_PUBLIC_URL (must be HTTPS public host)", "error", err)
		}
	}
	explainCtrl := controllers.NewExplainController(cfg.Repo, scmResolver, wctx.llmGw)
	if cfg.CacheClient != nil {
		explainCtrl.WithVoiceQuota(cfg.CacheClient.Raw(), cfg.BudgetLimiter, 0, 0)
	} else {
		explainCtrl.WithVoiceQuota(nil, cfg.BudgetLimiter, 0, 0)
	}
	issuesIntelCtrl := controllers.NewIssuesIntelController(cfg.Repo, scmResolver, wctx.llmGw)
	planCtrl := controllers.NewPlanController(cfg.Repo, scmResolver, cfg.SandboxProvider, wctx.llmGw)
	triageCtrl := controllers.NewTriageController(cfg.Repo, scmResolver, cfg.AppBaseURL)
	verifyCtrl := controllers.NewVerifyController(cfg.Repo, scmResolver, cfg.SandboxProvider, cfg.MediaStorage, wctx.kmsRouter)
	chatOpsCtrl := controllers.NewChatOpsController(cfg.Repo, wctx.llmGw, cfg.AppBaseURL, cfg.SlackSigningSecret, cfg.TeamsWebhookSecret, os.Getenv("DISCORD_PUBLIC_KEY"), os.Getenv("DISCORD_APPLICATION_ID"))
	reportsCtrl := controllers.NewAnalyticsReportsController(cfg.Repo, cfg.JWTSecret)
	analyticsSuiteCtrl := controllers.NewAnalyticsSuiteController(cfg.Repo)
	tunnelCtrl := controllers.NewTunnelController(cfg.Repo)
	if cfg.CacheClient != nil {
		tunnelCtrl.WithRedis(cfg.CacheClient.Raw())
	}
	customAgentsCtrl := controllers.NewCustomAgentsController(cfg.Repo, scmResolver, wctx.llmGw)
	riskCtrl := controllers.NewRiskAssessmentController(scmResolver)
	bizLogicCtrl := controllers.NewBusinessLogicController(cfg.Repo, pgAnalytics, scmResolver).WithLLMGateway(wctx.llmGw)
	spendLimitCtrl := controllers.NewSpendLimitController(cfg.Repo).WithSpendLimitServices(
		wctx.spendLimitCfgSvc,
		wctx.configureSpendLimitUC,
		wctx.getSpendLimitConfigUC,
	)
	systemCtrl := controllers.NewSystemController(cfg.Repo).WithAuth(d.authCtrl)
	skillsCtrl := controllers.NewSkillsController().WithPersonaStore(cfg.Repo)
	userLogCtrl := controllers.NewUserLogController(cfg.Repo)
	userCtrl := controllers.NewUserController(d.authCtrl, wctx.authRepo).
		WithJoinOrganizationUseCase(wctx.orgModule.JoinOrganizationUC).
		WithMailer(cfg.Mailer, cfg.AppBaseURL).
		WithAvatarStorage(cfg.AvatarStorage, cfg.AvatarBucket)
	workflowQueueCtrl := controllers.NewWorkflowQueueController(cfg.Repo)
	ssoConfigCtrl := controllers.NewSSOConfigController(d.authCtrl, cfg.Repo).WithMailer(cfg.Mailer, cfg.AppBaseURL)

	// Public Try-PR interactive demo controller
	var publicTryCtrl *controllers.PublicTryController
	if cfg.PublicTryService != nil {
		publicTryCtrl = controllers.NewPublicTryControllerWithService(cfg.PublicTryService, nil)
	} else {
		publicTryCtrl = controllers.NewPublicTryController(cfg.Evaluator)
	}
	if cfg.Repo != nil {
		publicTryCtrl.WithConsentStore(cfg.Repo)
	}
	if cfg.CacheClient != nil {
		publicTryCtrl.SetCacheClient(cfg.CacheClient)
	}

	// Agent Harness & Conversational Controller
	var convStore contracts.ConversationStore
	if cfg.Repo != nil && cfg.Repo.Client() != nil && cfg.Repo.Client().Pool != nil {
		pgStore := persistence.NewPostgresConversationStoreWithClient(cfg.Repo.Client())
		_ = pgStore.AutoMigrate(context.Background())
		convStore = pgStore
	} else {
		convStore = persistence.NewInMemoryConversationStore()
	}
	planCtrl.WithConversationStore(convStore)

	var agentRunner contracts.AgentRunner
	if wctx.llmGw != nil && wctx.llmGw.Engine() != nil {
		defaultSlot := wctx.llmGw.ResolveDefaultSlot()
		if defaultSlot != nil {
			agentRunner, _ = wctx.llmGw.Engine().BuildAgentRunner(*defaultSlot)
		} else {
			agentRunner, _ = wctx.llmGw.Engine().BuildAgentRunner(byok.NormalizedModel{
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
	if wctx.llmGw != nil && cfg.Repo != nil {
		agentRunner = llm.NewTenantScopedAgentRunner(wctx.llmGw, cfg.Repo, agentRunner)
	}

	convProvider := conversation.NewConversationAgentProvider(agentRunner, convStore)
	brvProvider := businessrules.NewBusinessRulesValidationAgentProvider(agentRunner)
	agentCtrl := controllers.NewAgentController(convProvider, brvProvider)

	var (
		gateStore     gates.GateStore
		releaseStore  releasenotes.Store
		artifactStore artifacts.ArtifactStore
	)
	if cfg.Repo != nil && cfg.Repo.Client() != nil {
		gateStore = gates.NewPgGateStore(cfg.Repo.Client())
		releaseStore = releasenotes.NewPgReleaseNotesStore(cfg.Repo.Client())
		artifactStore = artifacts.NewPgArtifactStore(cfg.Repo.Client())
	}
	var releaseLock limiter.MultiPodLockCoordinator
	if cfg.CacheClient != nil {
		releaseLock = limiter.NewRedisDistributedLock(cfg.CacheClient.Raw())
	} else {
		releaseLock = limiter.NewRedisDistributedLock(nil, limiter.RedisLockOptions{AllowLocalFallback: true})
	}
	gatesAndRelCtrl := controllers.NewGatesAndReleasesController(
		gateStore,
		releaseStore,
		releasenotes.NewGenerator(releaseStore, releaseLock),
	).WithPolicyStore(cfg.Repo)

	var fixStore fixcommits.FixStore
	if cfg.Repo != nil && cfg.Repo.Client() != nil {
		fixStore = fixcommits.NewPgFixCommitStore(cfg.Repo.Client())
	}
	fixAttestor, attErr := intoto.NewProvenanceAttestorStrictFromEnv(wctx.runtimeEnv)
	if attErr != nil {
		slog.Warn("Durable provenance attestor unavailable", "error", attErr)
	}
	kmsCtrl := controllers.NewKMSController(wctx.kmsStore, wctx.kmsRouter).WithAttestor(fixAttestor)
	var fixGitCommiter fixcommits.GitFixCommiter
	if cfg.Repo != nil && len(cfg.SCMProviders) > 0 {
		fixGitCommiter = apiservices.NewSCMFixCommiter(scmResolver)
	}
	fixMgr := fixcommits.NewManager(fixStore, fixGitCommiter, releaseLock, fixAttestor).
		WithSandboxProvider(cfg.SandboxProvider)
	fixCommitsCtrl := controllers.NewFixCommitsController(fixMgr).WithPolicyEngine(policyEngine)

	// SCM Webhook Ingestion Engine
	secretsMap := map[string]string{
		"github":    cfg.GitHubWebhookSecret,
		"gitlab":    cfg.GitLabWebhookSecret,
		"bitbucket": cfg.BitbucketWebhookSecret,
		"azure":     cfg.AzureDevOpsWebhookSecret,
		"forgejo":   cfg.ForgejoWebhookSecret,
	}
	webhookResolver := ingestion.NewDynamicSecretResolver(cfg.Repo, secretsMap)
	gitWebhookHandler := ingestion.NewIngestionHandler(webhookResolver, relay.NewOutboxStore(), cfg.Repo).
		WithAzureTokenConfig(cfg.CodeManagementSecret, cfg.CodeManagementWebhookToken)
	if cfg.CacheClient != nil {
		var pgReplay ingestion.ReplayStore
		if cfg.Repo != nil && cfg.Repo.Client() != nil {
			pgReplay = ingestion.NewPgReplayStore(cfg.Repo.Client())
		}
		gitWebhookHandler.WithReplayGuard(ingestion.NewReplayGuard(cfg.CacheClient.Raw(), pgReplay))
		gitWebhookHandler.WithCancellationRedis(cfg.CacheClient.Raw())
		gitWebhookHandler.WithRateLimiters(ingestion.NewDefaultRedisRateLimiters(cfg.CacheClient.Raw()))
	}
	if cfg.Repo != nil && cfg.Repo.Client() != nil {
		secSurfaceStore := surface.NewStore(cfg.Repo.Client())
		gitWebhookHandler.WithPushDriftHandler(func(_ context.Context, workspaceID, repositoryID uuid.UUID, event *ingestion.NormalizedWebhookEvent) {
			if event == nil || len(event.PushedFiles) == 0 {
				return
			}
			files := append([]string(nil), event.PushedFiles...)
			headRef := strings.TrimSpace(event.HeadSHA)
			go func() {
				dctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				defer cancel()

				reconciledViaAST := false
				driftDetected := false
				if scmResolver != nil {
					if scmCtx, err := scmResolver.Resolve(dctx, workspaceID, repositoryID); err == nil && scmCtx != nil && scmCtx.Adapter != nil {
						ref := headRef
						if ref == "" && scmCtx.Tracked != nil && strings.TrimSpace(scmCtx.Tracked.DefaultBranch) != "" {
							ref = scmCtx.Tracked.DefaultBranch
						}
						if ref == "" {
							ref = "main"
						}
						batchLimit := len(files)
						if batchLimit > 60 {
							batchLimit = 60
						}
						if contents, fErr := scmCtx.Adapter.GetRepositoryContentBatch(dctx, scmCtx.OrgData, scmCtx.Descriptor, files[:batchLimit], ref); fErr == nil && len(contents) > 0 {
							hashes := make(map[string]string, len(contents))
							for p, rf := range contents {
								if rf != nil {
									hashes[p] = scan.NormalizedASTHash(p, rf.Content)
								}
							}
							if len(hashes) > 0 {
								if triggers, reopened, rErr := secSurfaceStore.ReconcilePushDrift(dctx, workspaceID, repositoryID, hashes); rErr == nil {
									reconciledViaAST = true
									driftDetected = len(triggers) > 0 || reopened > 0
								}
							}
						}
					}
				}
				if !reconciledViaAST {
					if nodesUpdated, learningsReopened, mErr := secSurfaceStore.MarkPathsStaleOnPush(dctx, workspaceID, repositoryID, files); mErr == nil {
						driftDetected = nodesUpdated > 0 || learningsReopened > 0
					}
				}
				if driftDetected {
					if rec, sErr := cfg.Repo.CreateSecurityScan(dctx, workspaceID, nil, repositoryID, "incremental", nil, nil, nil); sErr == nil && rec != nil {
						if scanUUID, pErr := uuid.Parse(rec.UUID); pErr == nil {
							_ = secDispatcher.Submit(workspaceID, repositoryID, scanUUID, "incremental", nil, nil, nil)
						}
					}
				}
			}()
		})
	}

	callbackEnqueueSvc := webhookControllers.NewWebhookEnqueueService(cfg.Repo, relay.NewOutboxStore(), webhookResolver)
	if cfg.CacheClient != nil {
		callbackEnqueueSvc.SetRedisClient(cfg.CacheClient.Raw())
	}
	firstNonEmpty := func(primary, fallback string) string {
		if v := strings.TrimSpace(primary); v != "" {
			return v
		}
		return strings.TrimSpace(fallback)
	}
	relayCallbackCfg := &config.Config{
		CloudflareWorkflowCallbackSecret: firstNonEmpty(cfg.CloudflareWorkflowCallbackSecret, os.Getenv("CLOUDFLARE_WORKFLOW_CALLBACK_SECRET")),
		QStashCurrentSigningKey:          firstNonEmpty(cfg.QStashCurrentSigningKey, os.Getenv("QSTASH_CURRENT_SIGNING_KEY")),
		QStashNextSigningKey:             firstNonEmpty(cfg.QStashNextSigningKey, os.Getenv("QSTASH_NEXT_SIGNING_KEY")),
		QStashCallbackURL:                firstNonEmpty(cfg.QStashCallbackURL, os.Getenv("QSTASH_CALLBACK_URL")),
		WorkerQStashDispatchURL:          firstNonEmpty(cfg.WorkerQStashDispatchURL, os.Getenv("WORKER_QSTASH_DISPATCH_URL")),
	}
	var wfOutbox ingestion.WorkflowOutboxInserter
	if cfg.Repo != nil {
		wfOutbox = cfg.Repo
	}
	cfWorkflowCallbackHandler := ingestion.NewCloudflareWorkflowCallbackHandler(relayCallbackCfg, wfOutbox, cfg.QueueRouter, slog.Default())
	qstashCallbackHandler := ingestion.NewQStashCallbackHandler(relayCallbackCfg, callbackEnqueueSvc, cfg.QueueRouter, slog.Default())

	// Populate feature and webhook controllers onto routerDeps
	d.prCtrl = prCtrl
	d.prMessagesCtrl = prMessagesCtrl
	d.cockpitCtrl = cockpitCtrl
	d.scmResolver = scmResolver
	d.secScanCtrl = secScanCtrl
	d.secDispatcher = secDispatcher
	d.secV2Ctrl = secV2Ctrl
	d.explainCtrl = explainCtrl
	d.issuesIntelCtrl = issuesIntelCtrl
	d.planCtrl = planCtrl
	d.triageCtrl = triageCtrl
	d.verifyCtrl = verifyCtrl
	d.chatOpsCtrl = chatOpsCtrl
	d.reportsCtrl = reportsCtrl
	d.analyticsSuiteCtrl = analyticsSuiteCtrl
	d.tunnelCtrl = tunnelCtrl
	d.customAgentsCtrl = customAgentsCtrl
	d.riskCtrl = riskCtrl
	d.bizLogicCtrl = bizLogicCtrl
	d.spendLimitCtrl = spendLimitCtrl
	d.systemCtrl = systemCtrl
	d.skillsCtrl = skillsCtrl
	d.userLogCtrl = userLogCtrl
	d.userCtrl = userCtrl
	d.workflowQueueCtrl = workflowQueueCtrl
	d.ssoConfigCtrl = ssoConfigCtrl
	d.publicTryCtrl = publicTryCtrl
	d.agentCtrl = agentCtrl
	d.gateStore = gateStore
	d.artifactStore = artifactStore
	d.gatesAndRelCtrl = gatesAndRelCtrl
	d.fixCommitsCtrl = fixCommitsCtrl
	d.kmsCtrl = kmsCtrl
	d.gitWebhookHandler = gitWebhookHandler
	d.cfWorkflowCallbackHandler = cfWorkflowCallbackHandler
	d.qstashCallbackHandler = qstashCallbackHandler
}
