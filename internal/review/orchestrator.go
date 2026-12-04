package review

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/integrations/pm"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/embedding"
	"github.com/scandrix/backend/internal/platform"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/feedback"
	"github.com/scandrix/backend/internal/review/pipeline"
	"github.com/scandrix/backend/internal/review/pipeline/stages"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/pkg/models"
)

// 1. REVIEW ORCHESTRATOR MODEL & SCM CONTRACTS (Pipeline state & dependencies)

// SCMPublisher publishes inline reviews and updates commit checks on SCM providers.
type SCMPublisher interface {
	SubmitPullRequestReview(ctx context.Context, owner, repo string, pullNumber int, submission github.PullReviewSubmission) error
	UpdateCheckRun(ctx context.Context, owner, repo string, checkRunID int64, req github.UpdateCheckRunRequest) error
}

type OrgParamReader interface {
	GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
}

// Orchestrator coordinates the end-to-end pull request code review pipeline.
type Orchestrator struct {
	repo              *database.Repository
	llmGateway        *llm.Gateway
	artifactClient    storage.Driver
	rulesEvaluator    *rules.Evaluator
	scmPublisher      SCMPublisher
	scmBatchPublisher stages.ReviewBatchPublisher
	platformAdapter   platform.SCMAdapter
	tokenRotator      *platformgithub.AppTokenRotator
	attestor          *intoto.ProvenanceAttestor
	autoTicketMgr     *pm.AutoTicketManager
	streamHub         *StreamHub
	feedbackService   *feedback.SemanticFeedbackService
	sandboxLeaseMgr   contracts.ISandboxLeaseManager
	settingsReader    repositorySettingsReader
	orgParamReader    OrgParamReader
	githubAPIBaseURL  string
	githubHTTPClient  *http.Client
}

// 2. DEPENDENCY INJECTION BINDINGS (Streaming hub, adapters & attestors)

// NewOrchestrator initializes the review orchestration engine.
func NewOrchestrator(
	repo *database.Repository,
	llmGateway *llm.Gateway,
	artifactClient storage.Driver,
	rulesEvaluator *rules.Evaluator,
) *Orchestrator {
	var fbService *feedback.SemanticFeedbackService
	if repo != nil {
		fbService = feedback.NewSemanticFeedbackService(repo, embedding.NewDeterministicSemanticEmbedder())
	}
	var sr repositorySettingsReader
	var pr OrgParamReader
	if repo != nil {
		sr = repo
		pr = repo
	}
	return &Orchestrator{
		repo:            repo,
		llmGateway:      llmGateway,
		artifactClient:  artifactClient,
		rulesEvaluator:  rulesEvaluator,
		feedbackService: fbService,
		settingsReader:  sr,
		orgParamReader:  pr,
	}
}

func (o *Orchestrator) SetOrgParamReader(r OrgParamReader)                       { o.orgParamReader = r }
func (o *Orchestrator) SetFeedbackService(fb *feedback.SemanticFeedbackService) { o.feedbackService = fb }
func (o *Orchestrator) SetStreamHub(hub *StreamHub)                             { o.streamHub = hub }
func (o *Orchestrator) SetSCMPublisher(pub SCMPublisher)                        { o.scmPublisher = pub }
func (o *Orchestrator) SetSCMBatchPublisher(pub stages.ReviewBatchPublisher)    { o.scmBatchPublisher = pub }
func (o *Orchestrator) SetSCMAdapter(adapter platform.SCMAdapter)               { o.platformAdapter = adapter }
func (o *Orchestrator) SetTokenRotator(rotator *platformgithub.AppTokenRotator) { o.tokenRotator = rotator }
func (o *Orchestrator) SetProvenanceAttestor(attestor *intoto.ProvenanceAttestor) {
	o.attestor = attestor
}
func (o *Orchestrator) SetAutoTicketManager(mgr *pm.AutoTicketManager) { o.autoTicketMgr = mgr }
func (o *Orchestrator) SetSandboxLeaseManager(lm contracts.ISandboxLeaseManager) {
	o.sandboxLeaseMgr = lm
}

func (o *Orchestrator) SetGitHubAPIClientConfig(baseURL string, httpClient *http.Client) {
	o.githubAPIBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	o.githubHTTPClient = httpClient
}

func (o *Orchestrator) LLMGateway() *llm.Gateway {
	if o == nil {
		return nil
	}
	return o.llmGateway
}

func (o *Orchestrator) SandboxLeaseManager() contracts.ISandboxLeaseManager {
	if o == nil {
		return nil
	}
	return o.sandboxLeaseMgr
}

// BuildPipelineEngine constructs a fully configured 10-stage review pipeline.
func (o *Orchestrator) BuildPipelineEngine(evaluator *rules.Evaluator) *pipeline.PipelineEngine {
	if evaluator == nil {
		evaluator = o.rulesEvaluator
	}
	engine := pipeline.NewPipelineEngine(
		stages.NewPrerequisitesStage(),
		stages.NewExternalContextStage(),
		stages.NewFileFilterStage(),
		stages.NewASTAnalysisStage(evaluator),
		stages.NewCreateSandboxStage(o.sandboxLeaseMgr),
		stages.NewAgentDeliberationStage(evaluator),
		stages.NewSuggestionValidatorStage(),
		stages.NewSemanticSuppressorStage(o.feedbackService),
		stages.NewHunkFormatterStage(),
		stages.NewPRSummaryStage(),
		stages.NewSCMPublisherStage(o.scmBatchPublisher),
	)
	if o.repo != nil && o.repo.Pool() != nil {
		engine.SetCheckpointDB(o.repo.Pool())
	}
	return engine
}

// ProcessReviewWithPipeline executes the complete 10-stage pipeline with context lifecycle tracking.
func (o *Orchestrator) ProcessReviewWithPipeline(ctx context.Context, pCtx *pipeline.PipelineContext) error {
	return o.BuildPipelineEngine(o.rulesEvaluator).Execute(ctx, pCtx)
}

// ExecutionTask represents the input job submitted to the review pipeline.
type ExecutionTask struct {
	ReviewID       uuid.UUID
	WorkspaceID    uuid.UUID
	RepositoryID   uuid.UUID
	RepoNamespace  string
	PullNumber     int
	Title          string
	HeadSHA        string
	BaseSHA        string
	BaseBranch     string
	Author         string
	RawDiff        string
	CustomRules    string
	CheckRunID     int64
	InstallationID int64
	Manual         bool
	IsTrial        bool
	Provider       models.SCMProvider
	SCMAdapter     platform.SCMAdapter
}

// ProcessReview executes all analysis stages, records findings, and uploads scan artifacts.
func (o *Orchestrator) ProcessReview(ctx context.Context, task ExecutionTask) error {
	sovereigntyPolicy, err := o.loadSovereigntyPolicy(ctx, task.WorkspaceID)
	if err != nil {
		return err
	}
	defer func() {
		if sovereigntyPolicy != nil && sovereigntyPolicy.ZeroDiffRetention {
			task.RawDiff = ""
		}
	}()

	settings, skip, err := o.prepareReviewContext(ctx, &task)
	if err != nil || skip {
		return err
	}

	activeGitHubPub, stickyPub := o.resolveGitHubPublisher(ctx, task)
	checkRunCompleted := settings.DryRunEnabled
	if o.skipDuplicateCommitReview(ctx, task, activeGitHubPub, &checkRunCompleted) {
		return nil
	}

	var lastErrMsg string
	defer o.finalizeIncompleteCheckRun(&checkRunCompleted, &task, activeGitHubPub, &lastErrMsg)

	initialCommentID := o.postProgressAndCreateCheckRun(ctx, &task, settings, activeGitHubPub, stickyPub)

	if o.streamHub != nil {
		o.streamHub.Broadcast(task.ReviewID, "stage_started", "PARSING_DIFF", map[string]string{"title": task.Title})
	}
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(task.RawDiff))
	if err != nil {
		lastErrMsg = "Diff parsing failed: " + err.Error()
		o.failDiffParse(ctx, task, err)
		return fmt.Errorf("diff parse failed: %w", err)
	}

	leaseID, sandboxHandle := o.acquireSandboxLease(ctx, task)
	if leaseID != "" || sandboxHandle != nil {
		defer o.releaseSandboxLease(leaseID, sandboxHandle)
	}

	allFindings := o.runStaticAndASTAnalysis(ctx, task, patches)
	scoredFiles, patchMap := scoreAndPrioritizePatches(task.ReviewID, patches)

	synth := o.runAISynthesisStage(ctx, task, settings, sovereigntyPolicy, patches, scoredFiles, patchMap)
	allFindings = append(allFindings, synth.findings...)
	if sandboxHandle != nil && len(allFindings) > 0 {
		allFindings = verifyFindingsInSandbox(ctx, sandboxHandle, allFindings)
	}

	o.archiveReviewDiffArtifact(ctx, task, sovereigntyPolicy)
	allFindings = o.suppressAndValidateFindings(ctx, task, allFindings)

	if err := o.persistFindingsAndFinalizeState(ctx, task, patches, allFindings, synth.failed); err != nil {
		return err
	}
	o.emitAutoTicketsForFindings(ctx, task, allFindings)

	if o.isReviewSupersededByNewerCommit(ctx, task, allFindings, activeGitHubPub, &checkRunCompleted) {
		return nil
	}

	o.publishReviewOutcomes(ctx, task, settings, patches, allFindings, synth, initialCommentID, &checkRunCompleted)
	o.attestReviewProvenance(ctx, task, allFindings, synth.failed)

	slog.Info("Review execution completed successfully", "review_id", task.ReviewID, "total_findings", len(allFindings))
	return nil
}

func (o *Orchestrator) releaseSandboxLease(leaseID string, sandboxHandle contracts.SandboxInstance) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if leaseID != "" {
		_ = o.sandboxLeaseMgr.Release(ctx, leaseID, &contracts.ReleaseOptions{IdleTimeout: 30 * time.Second})
	} else if sandboxHandle != nil {
		_ = sandboxHandle.Cleanup(ctx)
	}
}
