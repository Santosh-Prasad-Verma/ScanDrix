package review

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/analytics/pricing"
	"github.com/scandrix/backend/internal/codeanalysis/ast"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/integrations/pm"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/embedding"
	"github.com/scandrix/backend/internal/platform"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/feedback"
	"github.com/scandrix/backend/internal/review/grouping"
	"github.com/scandrix/backend/internal/review/pipeline"
	"github.com/scandrix/backend/internal/review/pipeline/stages"
	"github.com/scandrix/backend/internal/review/priority"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/syntax"
	"github.com/scandrix/backend/internal/sandbox/verifier"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/pkg/crypto"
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

// SetOrgParamReader overrides the workspace organization-parameter reader (useful for testing).
func (o *Orchestrator) SetOrgParamReader(r OrgParamReader) {
	o.orgParamReader = r
}

// SetFeedbackService configures a custom semantic feedback learning service.
func (o *Orchestrator) SetFeedbackService(fb *feedback.SemanticFeedbackService) {
	o.feedbackService = fb
}

// SetStreamHub binds an active SSE streaming hub to broadcast review lifecycle events.
func (o *Orchestrator) SetStreamHub(hub *StreamHub) {
	o.streamHub = hub
}

// SetSCMPublisher binds an active SCM client for publishing reviews back to GitHub/GitLab.
func (o *Orchestrator) SetSCMPublisher(pub SCMPublisher) {
	o.scmPublisher = pub
}

// SetSCMBatchPublisher binds an atomic batched SCM publisher for the pipeline stages.
func (o *Orchestrator) SetSCMBatchPublisher(pub stages.ReviewBatchPublisher) {
	o.scmBatchPublisher = pub
}

// SetSCMAdapter binds a unified platform adapter across GitHub, GitLab, Bitbucket, Azure DevOps, and Forgejo.
func (o *Orchestrator) SetSCMAdapter(adapter platform.SCMAdapter) {
	o.platformAdapter = adapter
}

// SetTokenRotator configures the GitHub App token rotator so sandbox clones can mint installation tokens.
func (o *Orchestrator) SetTokenRotator(rotator *platformgithub.AppTokenRotator) {
	o.tokenRotator = rotator
}

// SetGitHubAPIClientConfig overrides the GitHub API endpoint and HTTP client used for workspace PR publishing.
func (o *Orchestrator) SetGitHubAPIClientConfig(baseURL string, httpClient *http.Client) {
	o.githubAPIBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	o.githubHTTPClient = httpClient
}

// SetProvenanceAttestor attaches an in-toto provenance signer.
func (o *Orchestrator) SetProvenanceAttestor(attestor *intoto.ProvenanceAttestor) {
	o.attestor = attestor
}

// LLMGateway returns the orchestrator's LLM gateway instance.
func (o *Orchestrator) LLMGateway() *llm.Gateway {
	if o == nil {
		return nil
	}
	return o.llmGateway
}

// SetAutoTicketManager attaches a project management auto-ticketing manager.
func (o *Orchestrator) SetAutoTicketManager(mgr *pm.AutoTicketManager) {
	o.autoTicketMgr = mgr
}

// SetSandboxLeaseManager attaches the sandbox lease manager for isolated VM/container reviews.
func (o *Orchestrator) SetSandboxLeaseManager(lm contracts.ISandboxLeaseManager) {
	o.sandboxLeaseMgr = lm
}

// SandboxLeaseManager returns the orchestrator's sandbox lease manager instance.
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
	engine := o.BuildPipelineEngine(o.rulesEvaluator)
	return engine.Execute(ctx, pCtx)
}

// 3. EXECUTION TASK SCHEMA (Job parameters & raw diff payload)

// ExecutionTask represents the input job submitted to the review pipeline.
type ExecutionTask struct {
	ReviewID      uuid.UUID
	WorkspaceID   uuid.UUID
	RepositoryID  uuid.UUID
	RepoNamespace string
	PullNumber    int
	Title         string
	HeadSHA       string
	BaseSHA       string
	BaseBranch    string
	Author        string
	RawDiff       string
	CustomRules   string
	CheckRunID     int64
	InstallationID int64
	Manual         bool
	IsTrial        bool
	Provider       models.SCMProvider
	SCMAdapter     platform.SCMAdapter
}

// 4. REVIEW LIFECYCLE & DIFF INGESTION (Stage tracking & patch parsing)

// ProcessReview executes all analysis stages, records findings, and uploads scan artifacts.
func (o *Orchestrator) ProcessReview(ctx context.Context, task ExecutionTask) error {
	var sovereigntyPolicy *llm.SovereigntyPolicy
	if o.orgParamReader != nil && task.WorkspaceID != uuid.Nil {
		if param, pErr := o.orgParamReader.GetOrganizationParameter(ctx, task.WorkspaceID, "data_sovereignty_config"); pErr == nil && param != nil && len(param.ConfigValue) > 0 {
			if parsedPol, parseErr := llm.ParseSovereigntyPolicy(param.ConfigValue); parseErr != nil {
				return fmt.Errorf("invalid workspace data_sovereignty_config: %w", parseErr)
			} else {
				sovereigntyPolicy = parsedPol
			}
		}
	}
	defer func() {
		if sovereigntyPolicy != nil && sovereigntyPolicy.ZeroDiffRetention {
			task.RawDiff = ""
		}
	}()

	initialRawDiffEmpty := len(strings.TrimSpace(task.RawDiff)) == 0

	var settings models.RepositoryReviewSettings
	if o.settingsReader != nil {
		s, err := o.settingsReader.GetRepositoryReviewSettings(ctx, task.WorkspaceID, task.RepositoryID)
		if err != nil {
			return err
		}
		settings = s
		reason, err := repositoryPolicyReason(settings, task)
		if err != nil {
			return err
		}
		if reason != "" {
			slog.Info("Review skipped per repository policy", "reason", reason, "review_id", task.ReviewID)
			if o.repo != nil {
				now := time.Now().UTC()
				_ = o.repo.CreateReview(ctx, &models.PullRequestReview{
					ID:             task.ReviewID,
					WorkspaceID:    task.WorkspaceID,
					RepositoryID:   task.RepositoryID,
					PullNumber:     task.PullNumber,
					Title:          task.Title,
					HeadSHA:        task.HeadSHA,
					BaseSHA:        task.BaseSHA,
					AuthorUsername: task.Author,
					State:          models.ReviewStateSkipped,
					CompletedAt:    &now,
				})
			}
			return nil
		}
		if initialRawDiffEmpty {
			return o.failEmptyDiffReview(ctx, task, "pull request diff is empty or could not be fetched from SCM")
		}
		task.RawDiff = filterRepositoryDiff(task.RawDiff, settings.IgnoredPaths)
		if len(strings.TrimSpace(task.RawDiff)) == 0 {
			slog.Info("Review skipped: all diff content filtered by repository policy", "review_id", task.ReviewID)
			return nil
		}
	} else if initialRawDiffEmpty {
		return o.failEmptyDiffReview(ctx, task, "pull request diff is empty or could not be fetched from SCM")
	}

	slog.Info("Starting pull request review execution",
		"review_id", task.ReviewID,
		"repo", task.RepoNamespace,
		"pr", task.PullNumber,
	)

	// Update state to PROCESSING (and ensure review record exists)
	if o.repo != nil {
		existing, _ := o.repo.GetReview(ctx, task.WorkspaceID, task.ReviewID)
		if existing == nil {
			// This used to discard the error with `_ =`. A review that could not
			// be persisted still ran to completion and logged success, so the
			// failure was invisible: no review row, no signal. Fail loudly
			// instead, and name the likely cause.
			createErr := o.repo.CreateReview(ctx, &models.PullRequestReview{
				ID:             task.ReviewID,
				WorkspaceID:    task.WorkspaceID,
				RepositoryID:   task.RepositoryID,
				PullNumber:     task.PullNumber,
				Title:          task.Title,
				HeadSHA:        task.HeadSHA,
				BaseSHA:        task.BaseSHA,
				AuthorUsername: task.Author,
				State:          models.ReviewStateProcessing,
				FindingsCount:  0,
			})
			if createErr != nil {
				slog.Error("Failed to persist review record; aborting so this is never silent",
					"review_id", task.ReviewID,
					"workspace_id", task.WorkspaceID,
					"repository_id", task.RepositoryID,
					"repo", task.RepoNamespace,
					"error", createErr)
				return fmt.Errorf("failed to persist review record: %w", createErr)
			}
		} else {
			_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateProcessing, 0)
		}
	}

	// Duplicate SHA guard & sticky initial progress comment + check run
	var initialCommentID int64
	checkRunCompleted := settings.DryRunEnabled
	var lastErrMsg string
	activeGitHubPub, stickyPub := o.resolveGitHubPublisher(ctx, task)
	if !task.Manual && task.HeadSHA != "" {
		alreadyReviewed := false
		if o.repo != nil && task.WorkspaceID != uuid.Nil && task.RepositoryID != uuid.Nil && task.PullNumber > 0 {
			if hasDone, err := o.repo.HasCompletedReviewForCommit(ctx, task.WorkspaceID, task.RepositoryID, task.PullNumber, task.HeadSHA, task.ReviewID); err == nil && hasDone {
				alreadyReviewed = true
			}
		}
		if !alreadyReviewed && activeGitHubPub != nil && (task.Provider == "" || task.Provider == models.ProviderGitHub) && task.RepoNamespace != "" && task.PullNumber > 0 {
			parts := strings.Split(task.RepoNamespace, "/")
			if len(parts) == 2 {
				if lister, ok := activeGitHubPub.(PRReviewLister); ok {
					if reviews, rErr := lister.ListPullRequestReviews(ctx, parts[0], parts[1], task.PullNumber); rErr == nil {
						shaMarker := ReviewSHAMarker(task.HeadSHA)
						for _, rev := range reviews {
							if (shaMarker != "" && strings.Contains(rev.Body, shaMarker)) ||
								(strings.EqualFold(strings.TrimSpace(rev.CommitID), strings.TrimSpace(task.HeadSHA)) && strings.Contains(rev.Body, "ScanDrix")) {
								alreadyReviewed = true
								break
							}
						}
					}
				}
			}
		}
		if alreadyReviewed {
			slog.Info("Skipping duplicate automated review for already-reviewed commit SHA",
				"review_id", task.ReviewID,
				"repo", task.RepoNamespace,
				"pr", task.PullNumber,
				"head_sha", task.HeadSHA,
			)
			if o.repo != nil && task.WorkspaceID != uuid.Nil && task.ReviewID != uuid.Nil {
				_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateSkipped, 0)
			}
			if task.CheckRunID > 0 && activeGitHubPub != nil && task.RepoNamespace != "" {
				parts := strings.Split(task.RepoNamespace, "/")
				if len(parts) == 2 {
					now := time.Now().UTC()
					_ = activeGitHubPub.UpdateCheckRun(ctx, parts[0], parts[1], task.CheckRunID, github.UpdateCheckRunRequest{
						Status:      "completed",
						Conclusion:  "neutral",
						CompletedAt: &now,
						Output: &github.CheckRunOutput{
							Title:   "ScanDrix Review: Already Completed for Commit",
							Summary: "ScanDrix already reviewed this commit SHA. Comment `@scandrix review` on the PR to run a fresh manual review.",
						},
					})
					checkRunCompleted = true
				}
			}
			return nil
		}
	}

	defer func() {
		if checkRunCompleted || task.CheckRunID <= 0 || activeGitHubPub == nil || task.RepoNamespace == "" {
			return
		}
		if task.Provider != "" && task.Provider != models.ProviderGitHub {
			return
		}
		parts := strings.Split(task.RepoNamespace, "/")
		if len(parts) != 2 {
			return
		}
		doneCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		now := time.Now().UTC()
		msg := "ScanDrix code review did not finish cleanly; comment `@scandrix review` to trigger a re-scan."
		if lastErrMsg != "" {
			msg = SanitizeMarkdownComment(lastErrMsg)
		}
		_ = activeGitHubPub.UpdateCheckRun(doneCtx, parts[0], parts[1], task.CheckRunID, github.UpdateCheckRunRequest{
			Status:      "completed",
			Conclusion:  "failure",
			CompletedAt: &now,
			Output: &github.CheckRunOutput{
				Title:   "ScanDrix Review: Incomplete",
				Summary: msg,
			},
		})
	}()

	if !settings.DryRunEnabled && (task.Provider == "" || task.Provider == models.ProviderGitHub) && task.RepoNamespace != "" && task.PullNumber > 0 {
		parts := strings.Split(task.RepoNamespace, "/")
		if len(parts) == 2 {
			if stickyPub != nil {
				initialCommentID = o.postInitialStickyComment(ctx, stickyPub, parts[0], parts[1], task.PullNumber, task)
				if initialCommentID > 0 && o.streamHub != nil {
					o.streamHub.Broadcast(task.ReviewID, "stage_completed", "INITIAL_COMMENT_POSTED", map[string]any{"comment_id": initialCommentID})
				}
			}
			if task.CheckRunID == 0 && task.HeadSHA != "" {
				if creator, ok := activeGitHubPub.(CheckRunCreator); ok {
					now := time.Now().UTC()
					if cr, crErr := creator.CreateCheckRun(ctx, parts[0], parts[1], github.CreateCheckRunRequest{
						Name:      "ScanDrix Code Review",
						HeadSHA:   task.HeadSHA,
						Status:    "in_progress",
						StartedAt: &now,
					}); crErr == nil && cr != nil {
						task.CheckRunID = cr.ID
					}
				}
			}
		}
	}

	// Step 1: Parse git unified diff stream
	if o.streamHub != nil {
		o.streamHub.Broadcast(task.ReviewID, "stage_started", "PARSING_DIFF", map[string]string{"title": task.Title})
	}
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(task.RawDiff))
	if err != nil {
		lastErrMsg = "Diff parsing failed: " + err.Error()
		slog.Error("Failed to parse unified diff", "error", err)
		if o.repo != nil {
			_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateFailed, 0)
		}
		if o.streamHub != nil {
			o.streamHub.Broadcast(task.ReviewID, "review_failed", "FAILED", map[string]string{"error": err.Error()})
		}
		return fmt.Errorf("diff parse failed: %w", err)
	}

	var allFindings []models.CodeFinding

	// Ephemeral microVM / container sandbox lease acquisition
	var leaseID string
	var sandboxHandle contracts.SandboxInstance
	if o.sandboxLeaseMgr != nil && task.PullNumber > 0 && task.RepoNamespace != "" {
		if prKey, err := contracts.BuildPrKey(task.WorkspaceID.String(), task.RepositoryID.String(), task.PullNumber); err == nil {
			cloneURL := scmCloneURL(task.Provider, task.RepoNamespace)
			token := o.resolveSandboxAuthToken(ctx, task)
			cloneParams := contracts.CreateSandboxParams{
				CloneURL:        cloneURL,
				AuthToken:       token,
				Platform:        task.Provider,
				PRNumber:        task.PullNumber,
				CheckoutSHA:     task.HeadSHA,
				UnifiedDiff:     task.RawDiff,
				SandboxMetadata: map[string]string{"stage": "review"},
			}
			if acq, err := o.sandboxLeaseMgr.Acquire(ctx, prKey, "review", 0, &cloneParams); err == nil && acq != nil {
				leaseID = acq.LeaseID
				sandboxHandle = acq.Sandbox
				slog.Info("Acquired sandbox lease for review", "pr_key", prKey, "lease_id", leaseID)
				defer func() {
					if leaseID != "" {
						_ = o.sandboxLeaseMgr.Release(ctx, leaseID, &contracts.ReleaseOptions{
							IdleTimeout: 30 * time.Second,
						})
					} else if sandboxHandle != nil {
						_ = sandboxHandle.Cleanup(ctx)
					}
				}()
			} else if err != nil {
				slog.Warn("Sandbox lease acquisition skipped or failed, continuing review self-contained", "pr_key", prKey, "error", err)
			}
		}
	}

	// 5. STATIC RULES & BLAST-RADIUS CALL GRAPH (AST smells & file prioritization)

	// Step 2: Evaluate deterministic custom workspace rules
	if o.rulesEvaluator != nil {
		if o.streamHub != nil {
			o.streamHub.Broadcast(task.ReviewID, "stage_started", "EVALUATING_RULES", nil)
		}
		ruleFindings := o.rulesEvaluator.EvaluatePatches(task.ReviewID, task.WorkspaceID, patches)
		allFindings = append(allFindings, ruleFindings...)
		slog.Info("Rule evaluation finished", "findings", len(ruleFindings))
	}

	// Step 2.1: Run AST structural complexity and code smell analysis
	complexityAnalyzer := ast.NewASTComplexityAnalyzer()
	for _, patch := range patches {
		if patch.NewPath != "" && len(patch.Hunks) > 0 {
			var patchContent strings.Builder
			for _, h := range patch.Hunks {
				for _, line := range h.Lines {
					if line.Type != diff.LineDeletion {
						patchContent.WriteString(line.Content)
						patchContent.WriteString("\n")
					}
				}
			}
			if report, err := complexityAnalyzer.Analyze(patch.NewPath, patchContent.String()); err == nil && report != nil {
				for _, cf := range report.Findings {
					cf.ReviewID = task.ReviewID
					cf.WorkspaceID = task.WorkspaceID
					if cf.Fingerprint == "" {
						cf.Fingerprint = crypto.FingerprintSHA256(patch.NewPath + ":" + cf.Title + ":" + cf.Category)
					}
					allFindings = append(allFindings, cf)
				}
			}
		}
	}

	// Step 2.2: Blast-Radius Call-Graph Scoring & File Prioritization
	var fileChanges []priority.ScoredFileChange
	patchMap := make(map[string]*diff.FilePatch)
	for _, p := range patches {
		filePath := p.NewPath
		if filePath == "" {
			filePath = p.OldPath
		}
		status := priority.StatusModified
		if p.IsNew {
			status = priority.StatusAdded
		} else if p.IsDeleted {
			status = priority.StatusRemoved
		} else if p.OldPath != "" && p.NewPath != "" && p.OldPath != p.NewPath {
			status = priority.StatusRenamed
		}

		fileChanges = append(fileChanges, priority.ScoredFileChange{
			FilePath:  filePath,
			Status:    status,
			Additions: p.Additions,
			Deletions: p.Deletions,
		})
		patchMap[filePath] = p
	}

	// Extract import/call relationships across changed files to construct call graph edges
	var graphEdges []priority.GraphEdge
	for _, f1 := range fileChanges {
		for _, f2 := range fileChanges {
			if f1.FilePath != f2.FilePath {
				base2 := f2.FilePath
				if idx := strings.LastIndex(base2, "/"); idx >= 0 {
					base2 = base2[idx+1:]
				}
				if extIdx := strings.LastIndex(base2, "."); extIdx > 0 {
					base2 = base2[:extIdx]
				}
				if p, ok := patchMap[f1.FilePath]; ok && len(base2) > 2 {
					for _, h := range p.Hunks {
						for _, line := range h.Lines {
							if line.Type != diff.LineDeletion && strings.Contains(line.Content, base2) {
								graphEdges = append(graphEdges, priority.GraphEdge{
									Kind:       priority.EdgeCalls,
									SourceFile: f1.FilePath,
									TargetFile: f2.FilePath,
								})
								break
							}
						}
					}
				}
			}
		}
	}

	scoredFiles := priority.ScoreAndPrioritizeFiles(fileChanges, graphEdges)
	slog.Info("Computed blast-radius call-graph scores for review",
		"review_id", task.ReviewID,
		"files_scored", len(scoredFiles),
	)

	// 6. AI GATEWAY DEEP SEMANTIC SYNTHESIS (Multi-model analysis & BYOK keys)

	// Step 3: Run AI Gateway deep semantic analysis
	aiSynthesisFailed := false
	var aiErrorMsg string
	var aiSummary string
	var aiPositives []string
	diffTruncated := false
	const MaxDiffBytesForLLM = 250 * 1024 // 250 KB

	if o.llmGateway != nil && len(task.RawDiff) > 0 {
		if o.streamHub != nil {
			o.streamHub.Broadcast(task.ReviewID, "stage_started", "AI_SYNTHESIS", nil)
		}

		diffForLLM := task.RawDiff
		var allFilePaths []string
		for _, sf := range scoredFiles {
			allFilePaths = append(allFilePaths, sf.FilePath)
		}
		est := grouping.EstimateReview(allFilePaths, len(diffForLLM))
		slog.Info("Pre-flight review token estimation", "files", est.Files, "estimated_tokens", est.TotalTokens, "summary", est.String())

		if len(diffForLLM) > MaxDiffBytesForLLM {
			// Reassemble diff prioritizing high blast-radius files first
			var b strings.Builder
			for _, sf := range scoredFiles {
				if p, ok := patchMap[sf.FilePath]; ok {
					var patchBuf strings.Builder
					patchBuf.WriteString(fmt.Sprintf("diff --git a/%s b/%s\n", p.OldPath, p.NewPath))
					for _, h := range p.Hunks {
						patchBuf.WriteString(h.Header + "\n")
						for _, line := range h.Lines {
							prefix := " "
							if line.Type == diff.LineAddition {
								prefix = "+"
							} else if line.Type == diff.LineDeletion {
								prefix = "-"
							}
							patchBuf.WriteString(prefix + line.Content + "\n")
						}
					}
					if b.Len()+patchBuf.Len() > MaxDiffBytesForLLM {
						diffTruncated = true
						break
					}
					b.WriteString(patchBuf.String())
				}
			}
			if b.Len() > 0 {
				diffForLLM = b.String() + "\n\n[... Diff truncated by ScanDrix: prioritized high blast-radius files within 250KB threshold ...]\n"
			} else {
				diffForLLM = diffForLLM[:MaxDiffBytesForLLM] + "\n\n[... Diff truncated by ScanDrix: exceeded 250KB context threshold ...]\n"
				diffTruncated = true
			}
		}

		isTrialWorkspace := task.IsTrial
		if !isTrialWorkspace && o.repo != nil && task.WorkspaceID != uuid.Nil {
			if onTrial, tErr := o.repo.HasActiveWorkspaceTrial(ctx, task.WorkspaceID); tErr == nil && onTrial {
				isTrialWorkspace = true
			} else if pd, pErr := o.repo.GetWorkspacePlanDetails(ctx, task.WorkspaceID); pErr == nil && pd != nil &&
				strings.Contains(strings.ToUpper(pd.SubscriptionStatus), "TRIAL") {
				isTrialWorkspace = true
			}
		}

		llmReq := llm.ReviewRequest{
			WorkspaceID:   task.WorkspaceID,
			RepoNamespace: task.RepoNamespace,
			PullTitle:     task.Title,
			DiffContent:   diffForLLM,
			CustomRules:   task.CustomRules,
			Model:         settings.ModelOverride,
			IsTrial:       isTrialWorkspace,
			Sovereignty:   sovereigntyPolicy,
		}

		if o.repo != nil {
			if param, err := o.repo.GetOrganizationParameter(ctx, task.WorkspaceID, "byok_config"); err == nil && param != nil {
				if migrated, err := byok.MigrateLegacyToV2(param.ConfigValue); err == nil && migrated != nil && len(migrated.Models) > 0 {
					llmReq.BYOKConfig = migrated
				}
			}
			if llmReq.BYOKConfig == nil {
				if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, task.WorkspaceID, models.SCMProvider("anthropic")); tok != "" {
					llmReq.BYOKAnthropicKey = tok
				}
				if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, task.WorkspaceID, models.SCMProvider("openai")); tok != "" {
					llmReq.BYOKOpenAIKey = tok
				}
				if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, task.WorkspaceID, models.SCMProvider("gemini")); tok != "" {
					llmReq.BYOKGeminiKey = tok
				}
				if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, task.WorkspaceID, models.SCMProvider("deepseek")); tok != "" {
					llmReq.BYOKDeepSeekKey = tok
				}
				if tok, _ := o.repo.GetDecryptedIntegrationToken(ctx, task.WorkspaceID, models.SCMProvider("openrouter")); tok != "" {
					llmReq.BYOKOpenRouterKey = tok
				}
			}
		}

		var aiResp *llm.ReviewResponse
		var err error
		if strings.EqualFold(os.Getenv("API_AGENT_REVIEW_ENABLED"), "true") {
			aiResp, err = o.runMultiAgentSpecialistReview(ctx, task, patches, llmReq)
			if err != nil {
				slog.Warn("Multi-agent specialist review fell back to gateway diff synthesis", "review_id", task.ReviewID, "error", err)
				aiResp, err = o.llmGateway.AnalyzeDiff(ctx, llmReq)
			}
		} else {
			aiResp, err = o.llmGateway.AnalyzeDiff(ctx, llmReq)
		}
		if err != nil {
			aiSynthesisFailed = true
			classified := llm.ClassifyLLMError(err, 0)
			aiErrorMsg = classified.BuildReviewErrorMessage()
			slog.Error("AI review synthesis failed", "review_id", task.ReviewID, "error", err, "diagnostics", aiErrorMsg)
			if o.streamHub != nil {
				o.streamHub.Broadcast(task.ReviewID, "stage_failed", "AI_SYNTHESIS", map[string]string{"error": aiErrorMsg})
			}
		} else if aiResp != nil {
			aiSummary = aiResp.Summary
			aiPositives = aiResp.PositiveObservations
			if o.repo != nil && aiResp.Usage.Total() > 0 {
				calc := pricing.NewModelCostCalculator(pricing.NewPricingResolver(pricing.NewTokenPricingCatalog()))
				costUSD, _ := calc.TotalCost(ctx, []pricing.CostUsageRow{
					{
						Model:  aiResp.Model,
						Input:  int64(aiResp.Usage.InputTokens),
						Output: int64(aiResp.Usage.OutputTokens),
					},
				}, nil)
				revID := task.ReviewID
				if err := o.repo.RecordTokenUsage(ctx, task.WorkspaceID, &revID, int64(aiResp.Usage.InputTokens), int64(aiResp.Usage.OutputTokens), costUSD); err != nil {
					slog.Error("Failed to record review token usage", "review_id", task.ReviewID, "error", err)
				}
			}

			allFindings = append(allFindings, candidateFindingsToModels(task, aiResp.Findings)...)
			slog.Info("AI synthesis completed", "ai_findings", len(aiResp.Findings))
		}
	}

	// Step 3b: Closed-Loop Dynamic Verification in MicroVM Sandbox (Heavy Mode, E2B, & ScanDrix Dynamic PoC Verifier)
	if sandboxHandle != nil && len(allFindings) > 0 {
		sv := verifier.NewSuggestionVerifier()
		ev := verifier.NewExploitVerifier()
		var verifiedFindings []models.CodeFinding
		for _, f := range allFindings {
			if f.SuggestedDiff != "" && f.FilePath != "" && f.Remediation != "" {
				res, err := sv.VerifyAndRepair(ctx, sandboxHandle, f.FilePath, f.Remediation, nil)
				if err == nil && res != nil {
					if res.Verified {
						f.Description += "\n\n> 🛡️ **Verified in MicroVM Sandbox:** Compilation and syntax checks passed cleanly without regressions."

						// ScanDrix dynamic exploit verification for security findings
						if f.Category == "security" {
							var vulnType verifier.VulnerabilityType
							titleLower := strings.ToLower(f.Title)
							switch {
							case strings.Contains(titleLower, "sql"):
								vulnType = verifier.VulnSQLInjection
							case strings.Contains(titleLower, "command") || strings.Contains(titleLower, "exec"):
								vulnType = verifier.VulnCommandInjection
							case strings.Contains(titleLower, "path") || strings.Contains(titleLower, "traversal"):
								vulnType = verifier.VulnPathTraversal
							case strings.Contains(titleLower, "log") || strings.Contains(titleLower, "secret"):
								vulnType = verifier.VulnInsecureLogging
							case strings.Contains(titleLower, "ssrf"):
								vulnType = verifier.VulnSSRF
							}

							if vulnType != "" {
								finding := verifier.ExploitFinding{
									ID:             f.ID.String(),
									Type:           vulnType,
									FilePath:       f.FilePath,
									LineNumber:     f.StartLine,
									VulnerableCode: f.Description,
									SuggestedFix:   f.Remediation,
									Description:    f.Title,
								}
								evReport, evErr := ev.VerifyExploitAndFix(ctx, sandboxHandle, finding)
								if evErr == nil && evReport != nil && evReport.PostFixNeutralized {
									f.Description += fmt.Sprintf("\n\n> 🎯 **ScanDrix Dynamic Exploit Verified:** Exploit neutralized in sandbox (Confidence: %.0f%%). %s", evReport.ConfidenceScore*100, evReport.Summary)
								}
							}
						}

						verifiedFindings = append(verifiedFindings, f)
					} else {
						slog.Warn("Dropping unverified code finding that broke compilation in sandbox",
							"file", f.FilePath,
							"status", res.Status,
							"error", res.ErrorMessage,
						)
						// Discard hallucinated patches that fail compilation in the sandbox
						continue
					}
				} else {
					verifiedFindings = append(verifiedFindings, f)
				}
			} else {
				verifiedFindings = append(verifiedFindings, f)
			}
		}
		allFindings = verifiedFindings
	}

	// 7. ARTIFACT ARCHIVAL & RLS FINDINGS PERSISTENCE (Memory suppression & state updates)

	// Step 4: Archive diff and audit report to Object Storage (AWS S3 / zstd compressed)
	if o.artifactClient != nil {
		if sovereigntyPolicy != nil && sovereigntyPolicy.ZeroDiffRetention {
			slog.Info("Zero diff retention enabled: skipping long-term diff artifact archival",
				"workspace_id", task.WorkspaceID,
				"review_id", task.ReviewID,
			)
		} else {
			artifactID := uuid.New().String()
			_, err := o.artifactClient.UploadArtifact(
				ctx,
				"review-artifacts",
				artifactID,
				fmt.Sprintf("pr-%d.diff", task.PullNumber),
				bytes.NewReader([]byte(task.RawDiff)),
			)
			if err != nil {
				slog.Warn("Object storage artifact upload deferred", "error", err)
			}
		}
	}

	// Step 5: Two-Tier Semantic Memory & Feedback Suppressor (Fingerprint + pgvector Cosine Distance)
	if o.repo != nil {
		var activeFindings []models.CodeFinding
		for _, f := range allFindings {
			isSuppressed := false
			if o.feedbackService != nil {
				decision := o.feedbackService.CheckSuppression(ctx, task.WorkspaceID, &f)
				if decision.ShouldSuppress {
					slog.Info("Suppressing code review finding based on developer feedback memory",
						"workspace_id", task.WorkspaceID,
						"fingerprint", f.Fingerprint,
						"title", f.Title,
						"is_exact", decision.IsExactMatch,
						"similarity", decision.SimilarityScore,
						"reason", decision.Reason,
					)
					isSuppressed = true
				}
			} else {
				if mem, err := o.repo.GetSecurityMemoryByFingerprint(ctx, task.WorkspaceID, f.Fingerprint); err == nil && mem != nil {
					slog.Info("Suppressing repeat finding matching false-positive fingerprint memory", "fingerprint", f.Fingerprint, "title", f.Title)
					isSuppressed = true
				}
			}
			if !isSuppressed {
				activeFindings = append(activeFindings, f)
			}
		}
		allFindings = activeFindings

		// Multi-language syntax verification on proposed suggestions
		syntaxValidator := syntax.NewSandboxSyntaxValidator()
		for i := range allFindings {
			if allFindings[i].SuggestedDiff != "" {
				res := syntaxValidator.ValidateSuggestion(allFindings[i].FilePath, allFindings[i].SuggestedDiff)
				if !res.IsValid {
					slog.Debug("Suggestion syntax verification noted issues", "file", allFindings[i].FilePath, "error", res.ErrorMessage)
				}
			}
		}

		if err := o.repo.BatchInsertFindings(ctx, task.WorkspaceID, allFindings); err != nil {
			slog.Error("Failed saving review findings", "error", err)
			_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateFailed, 0)
			return fmt.Errorf("failed persisting findings: %w", err)
		}

		// Step 6: Transition review state to COMPLETED or FAILED
		finalState := models.ReviewStateCompleted
		if aiSynthesisFailed {
			finalState = models.ReviewStateFailed
		}
		if err := o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, finalState, len(allFindings)); err != nil {
			return fmt.Errorf("failed finalizing review: %w", err)
		}

		// Record real PR metrics and lifecycle state for Cockpit & PR Reviews tables.
		additions, deletions := 0, 0
		for _, p := range patches {
			additions += p.Additions
			deletions += p.Deletions
		}
		reviewStatus := "APPROVED"
		for _, f := range allFindings {
			if f.Severity == models.SeverityCritical || f.Severity == models.SeverityHigh {
				reviewStatus = "CHANGES_REQUESTED"
				break
			}
		}
		if aiSynthesisFailed {
			reviewStatus = "CHANGES_REQUESTED"
		}
		var turnaroundSec *int
		if existing, revErr := o.repo.GetReview(ctx, task.WorkspaceID, task.ReviewID); revErr == nil && existing != nil && !existing.CreatedAt.IsZero() {
			sec := int(time.Since(existing.CreatedAt).Seconds())
			if sec < 0 {
				sec = 0
			}
			turnaroundSec = &sec
		}
		_ = o.repo.UpsertPlatformPullRequestAndEvent(ctx, database.PlatformPRTelemetryInput{
			WorkspaceID:       task.WorkspaceID,
			RepositoryID:      task.RepositoryID,
			RepoNamespace:     task.RepoNamespace,
			PRNumber:          task.PullNumber,
			Title:             task.Title,
			Provider:          string(task.Provider),
			Status:            "OPEN",
			URL:               scmPullRequestURL(task.Provider, task.RepoNamespace, task.PullNumber),
			BaseBranchRef:     task.BaseBranch,
			AuthorUsername:    task.Author,
			Additions:         additions,
			Deletions:         deletions,
			ChangedFiles:      len(patches),
			ReviewStatus:      reviewStatus,
			TurnaroundSeconds: turnaroundSec,
		})

		if o.streamHub != nil {
			event := "review_completed"
			status := "COMPLETED"
			if aiSynthesisFailed {
				event = "review_failed"
				status = "FAILED"
			}
			o.streamHub.Broadcast(task.ReviewID, event, status, map[string]any{"total_findings": len(allFindings)})
		}

		// Step 6.1: Evaluate findings for automated PM ticket generation (Jira, Linear, Azure Boards)
		if o.autoTicketMgr != nil && len(allFindings) > 0 {
			prURL := scmPullRequestURL(task.Provider, task.RepoNamespace, task.PullNumber)
			ticketCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			_, _ = o.autoTicketMgr.ProcessFindingsForAutoTicket(ticketCtx, task.WorkspaceID, task.RepositoryID, allFindings, prURL)
			cancel()
		}
	}

	hasCriticalOrHigh := false
	criticalCount := 0
	highCount := 0
	for _, f := range allFindings {
		if f.Severity == models.SeverityCritical {
			hasCriticalOrHigh = true
			criticalCount++
		} else if f.Severity == models.SeverityHigh {
			hasCriticalOrHigh = true
			highCount++
		}
	}

	// Mid-flight commit race check: verify this review hasn't been superseded by a newer push
	if o.repo != nil && task.WorkspaceID != uuid.Nil && task.ReviewID != uuid.Nil {
		if isSuperseded, err := o.repo.HasNewerReviewForPR(ctx, task.WorkspaceID, task.ReviewID); err == nil && isSuperseded {
			slog.Warn("Review superseded by newer commit push, skipping comment dispatch to avoid PR race condition",
				"review_id", task.ReviewID,
				"repo", task.RepoNamespace,
				"pr", task.PullNumber,
			)
			_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateCompleted, len(allFindings))
			if task.CheckRunID > 0 && activeGitHubPub != nil && task.RepoNamespace != "" {
				parts := strings.Split(task.RepoNamespace, "/")
				if len(parts) == 2 {
					now := time.Now().UTC()
					_ = activeGitHubPub.UpdateCheckRun(ctx, parts[0], parts[1], task.CheckRunID, github.UpdateCheckRunRequest{
						Status:      "completed",
						Conclusion:  "neutral",
						CompletedAt: &now,
						Output: &github.CheckRunOutput{
							Title:   "ScanDrix Review: Superseded by Newer Commit",
							Summary: "A newer commit was pushed while this review was running; results are published under the latest commit.",
						},
					})
					checkRunCompleted = true
				}
			}
			return nil
		}
	}

	// 8. SCM INLINE REVIEW & CHECK-RUN PUBLISHING (GitHub / GitLab feedback loops)

	// Step 7: Dispatch Inline Review Comments and Check Run update to SCM Provider
	adapter := o.platformAdapter
	if adapter == nil && task.SCMAdapter != nil {
		adapter = task.SCMAdapter
	}

	conclusion := platform.ConclusionSuccess
	commitStatusState := platform.StatusSuccess
	summaryText := "ScanDrix automated security review passed with zero critical findings."

	if aiSynthesisFailed {
		conclusion = platform.ConclusionFailure
		commitStatusState = platform.StatusFailure
		summaryText = fmt.Sprintf("⚠️ **ScanDrix AI Review Incomplete:** Deep semantic review could not be completed.\n\n%s\n\nPlease trigger a re-scan via `@scandrix review`.", aiErrorMsg)
		if len(allFindings) > 0 {
			summaryText += fmt.Sprintf("\n\nScanDrix AST and static rule checks identified %d actionable findings before failure.", len(allFindings))
		}
	} else if hasCriticalOrHigh {
		conclusion = platform.ConclusionFailure
		commitStatusState = platform.StatusFailure
		summaryText = fmt.Sprintf("ScanDrix detected %d actionable findings requiring resolution.", len(allFindings))
	}

	if diffTruncated {
		summaryText += "\n\n> ℹ️ **Notice:** PR diff size exceeded the 250KB context threshold; high blast-radius files and critical call-graph paths were prioritized."
	}

	summaryMarkdown := formatScanDrixSummaryComment(task, len(patches), aiSummary, aiPositives, allFindings, aiSynthesisFailed, aiErrorMsg, diffTruncated)
	activeGitHubPub, stickyPub = o.resolveGitHubPublisher(ctx, task)

	if !settings.DryRunEnabled && task.RepoNamespace != "" && task.PullNumber > 0 {
		if o.streamHub != nil {
			o.streamHub.Broadcast(task.ReviewID, "stage_started", "PUBLISHING_REVIEW", nil)
		}

		isGitHubTask := task.Provider == "" || task.Provider == models.ProviderGitHub
		parts := strings.Split(task.RepoNamespace, "/")

		if isGitHubTask && activeGitHubPub != nil && len(parts) == 2 {
			owner, repoName := parts[0], parts[1]

			if stickyPub != nil {
				_ = o.upsertStickyComment(ctx, stickyPub, owner, repoName, task.PullNumber, initialCommentID, summaryMarkdown)
			}

			inlineComments := filterInlineCommentsToDiff(patches, allFindings)
			var annotations []github.CheckRunAnnotation
			for _, f := range allFindings {
				level := "warning"
				if f.Severity == models.SeverityCritical || f.Severity == models.SeverityHigh {
					level = "failure"
				} else if f.Severity == models.SeverityInfo || f.Severity == models.SeverityLow {
					level = "notice"
				}
				if len(annotations) < 50 {
					annotations = append(annotations, github.CheckRunAnnotation{
						Path:            f.FilePath,
						StartLine:       f.StartLine,
						EndLine:         f.EndLine,
						AnnotationLevel: level,
						Title:           fmt.Sprintf("[%s] %s", f.Severity, f.Title),
						Message:         f.Description,
					})
				}
			}

			event := "APPROVE"
			if hasCriticalOrHigh || aiSynthesisFailed {
				event = "REQUEST_CHANGES"
			} else if len(inlineComments) > 0 || len(allFindings) > 0 {
				event = "COMMENT"
			}

			shouldSubmitReview := stickyPub == nil || len(inlineComments) > 0 || event == "REQUEST_CHANGES" || event == "APPROVE" || len(allFindings) > 0
			if shouldSubmitReview {
				reviewSummaryForEmail := strings.TrimSpace(aiSummary)
				if reviewSummaryForEmail == "" {
					reviewSummaryForEmail = summaryText
				}
				reviewErrForEmail := ""
				if aiSynthesisFailed {
					reviewErrForEmail = summaryText
				}
				reviewBody := SanitizeMarkdownComment(FormatPullRequestReviewBody(
					task,
					patches,
					reviewSummaryForEmail,
					aiPositives,
					allFindings,
					len(inlineComments),
					event,
					reviewErrForEmail,
				))
				submission := github.PullReviewSubmission{
					CommitID: task.HeadSHA,
					Body:     reviewBody,
					Event:    event,
					Comments: inlineComments,
				}
				if err := activeGitHubPub.SubmitPullRequestReview(ctx, owner, repoName, task.PullNumber, submission); err != nil {
					if len(inlineComments) > 0 {
						slog.Warn("Batched GitHub inline review rejected, retrying verdict submission without inline positions", "error", err)
						submission.Comments = nil
						if retryErr := activeGitHubPub.SubmitPullRequestReview(ctx, owner, repoName, task.PullNumber, submission); retryErr != nil {
							slog.Warn("Failed publishing fallback PR review verdict to GitHub", "error", retryErr)
						}
					} else {
						slog.Warn("Failed publishing review comments to SCM", "error", err)
					}
				} else {
					slog.Info("Successfully published review comments to SCM", "owner", owner, "repo", repoName, "pr", task.PullNumber, "inline_comments", len(inlineComments))
				}
			}

			if task.CheckRunID > 0 {
				now := time.Now().UTC()
				updateReq := github.UpdateCheckRunRequest{
					Status:      "completed",
					Conclusion:  strings.ToLower(string(conclusion)),
					CompletedAt: &now,
					Output: &github.CheckRunOutput{
						Title:       fmt.Sprintf("ScanDrix Review: %s", strings.ToUpper(string(conclusion))),
						Summary:     summaryText,
						Annotations: annotations,
					},
				}
				if err := activeGitHubPub.UpdateCheckRun(ctx, owner, repoName, task.CheckRunID, updateReq); err != nil {
					slog.Warn("Failed updating SCM check run", "error", err)
				} else {
					checkRunCompleted = true
				}
			}
		} else if adapter != nil {
			var inlineSpecs []platform.InlineCommentSpec
			for _, f := range allFindings {
				inlineSpecs = append(inlineSpecs, platform.InlineCommentSpec{
					FilePath:  f.FilePath,
					Line:      f.EndLine,
					StartLine: f.StartLine,
					Body:      formatCommentBody(f),
				})
			}
			if len(inlineSpecs) > 0 {
				if err := adapter.PostInlineComments(ctx, task.RepoNamespace, task.PullNumber, inlineSpecs); err != nil {
					slog.Warn("Failed posting platform inline comments", "error", err)
				}
			}
			if err := adapter.PostReviewSummary(ctx, task.RepoNamespace, task.PullNumber, sanitizeMarkdownComment(summaryMarkdown), conclusion); err != nil {
				slog.Warn("Failed posting platform review summary", "error", err)
			}
			if task.HeadSHA != "" {
				_ = adapter.SetCommitStatus(ctx, task.RepoNamespace, task.HeadSHA, "scandrix/review", commitStatusState, "https://scandrix.dev", summaryText)
			}
		}
	}

	// 9. CRYPTOGRAPHIC PROVENANCE & SLSA ATTESTATIONS (In-toto DSSE signatures)

	// Step 8: Generate and sign cryptographic in-toto DSSE and SLSA v1.0 provenance attestations
	attestor := o.attestor
	var keyID string
	if attestor == nil {
		masterSecret := os.Getenv("SCANDRIX_ENCRYPTION_KEY")
		if masterSecret == "" {
			masterSecret = os.Getenv("KMS_MASTER_KEY")
		}
		privKey, pubKey, kid := intoto.DeriveTenantKeypair(task.WorkspaceID, masterSecret)
		keyID = kid
		attestor = intoto.NewProvenanceAttestor(keyID, privKey, pubKey)
	}

	decision := intoto.DecisionApproved
	if aiSynthesisFailed {
		decision = intoto.DecisionBlockedCritical
	} else if criticalCount > 0 {
		decision = intoto.DecisionBlockedCritical
	} else if highCount > 0 {
		decision = intoto.DecisionChangesRequested
	}
	pred := intoto.ReviewAttestationPredicate{
		WorkspaceID:           task.WorkspaceID,
		RepoNamespace:         task.RepoNamespace,
		CommitSHA:             task.HeadSHA,
		PullRequestNumber:     task.PullNumber,
		Decision:              decision,
		TotalFindings:         len(allFindings),
		CriticalCount:         criticalCount,
		HighCount:             highCount,
		ConsensusScore:        1.0,
		AttestedAt:            time.Now().UTC(),
		ReviewerAgentIdentity: "scandrix-orchestrator-v1",
	}

	// 8.1 In-Toto Code Review Attestation
	if env, err := attestor.AttestAndSign(pred); err != nil {
		slog.Warn("Failed generating in-toto provenance attestation", "review_id", task.ReviewID, "error", err)
	} else {
		slog.Info("Successfully generated in-toto DSSE provenance attestation", "review_id", task.ReviewID, "payload_type", env.PayloadType)
		if o.repo != nil {
			_ = o.repo.InsertReviewAttestation(ctx, intoto.AttestationRecord{
				WorkspaceID:   task.WorkspaceID,
				ReviewID:      task.ReviewID,
				PredicateType: intoto.PredicateTypeReview,
				Decision:      decision,
				KeyID:         keyID,
				Envelope:      *env,
				CreatedAt:     time.Now().UTC(),
			})
		}
		if o.artifactClient != nil {
			if envJSON, err := json.Marshal(env); err == nil {
				_, _ = o.artifactClient.UploadArtifact(ctx, "attestations", uuid.New().String(), fmt.Sprintf("attestation-intoto-%s.json", task.ReviewID.String()), bytes.NewReader(envJSON))
			}
		}
	}

	// 8.2 SLSA Provenance v1.0 Attestation
	if slsaEnv, err := attestor.AttestAndSignSLSA(pred, task.ReviewID, time.Now().UTC().Add(-1*time.Minute)); err != nil {
		slog.Warn("Failed generating SLSA provenance attestation", "review_id", task.ReviewID, "error", err)
	} else {
		slog.Info("Successfully generated SLSA v1.0 provenance attestation", "review_id", task.ReviewID, "payload_type", slsaEnv.PayloadType)
		if o.repo != nil {
			_ = o.repo.InsertReviewAttestation(ctx, intoto.AttestationRecord{
				WorkspaceID:   task.WorkspaceID,
				ReviewID:      task.ReviewID,
				PredicateType: intoto.PredicateTypeSLSA,
				Decision:      decision,
				KeyID:         keyID,
				Envelope:      *slsaEnv,
				CreatedAt:     time.Now().UTC(),
			})
		}
		if o.artifactClient != nil {
			if envJSON, err := json.Marshal(slsaEnv); err == nil {
				_, _ = o.artifactClient.UploadArtifact(ctx, "attestations", uuid.New().String(), fmt.Sprintf("attestation-slsa-%s.json", task.ReviewID.String()), bytes.NewReader(envJSON))
			}
		}
	}

	slog.Info("Review execution completed successfully",
		"review_id", task.ReviewID,
		"total_findings", len(allFindings),
	)

	return nil
}

// 10. COMMENT SANITIZATION & MARKDOWN FORMATTERS (XSS prevention & suggestions)

// SanitizeMarkdownComment neutralizes dangerous HTML tags, event handlers, and scripts in PR comments.
var (
	dangerousHTMLTagCloseRe = regexp.MustCompile(`(?is)<\s*/\s*(script|iframe|object|embed|svg|math|form|input|button|meta|link|style|base)\s*>`)
	dangerousHTMLTagOpenRe  = regexp.MustCompile(`(?is)<\s*(/?)\s*(script|iframe|object|embed|svg|math|form|input|button|meta|link|style|base)\b`)
	dangerousEventErrRe     = regexp.MustCompile(`(?is)\bonerror\s*=`)
	dangerousEventLoadRe    = regexp.MustCompile(`(?is)\bonload\s*=`)
	dangerousEventClickRe   = regexp.MustCompile(`(?is)\bonclick\s*=`)
	dangerousEventHoverRe   = regexp.MustCompile(`(?is)\bonmouseover\s*=`)
	dangerousEventToggleRe  = regexp.MustCompile(`(?is)\bontoggle\s*=`)
	dangerousEventAttrRe    = regexp.MustCompile(`(?is)\bon[a-z]+\s*=`)
	dangerousURISchemeRe    = regexp.MustCompile(`(?is)(?:j[\s\x00-\x1f]*a[\s\x00-\x1f]*v[\s\x00-\x1f]*a[\s\x00-\x1f]*s[\s\x00-\x1f]*c[\s\x00-\x1f]*r[\s\x00-\x1f]*i[\s\x00-\x1f]*p[\s\x00-\x1f]*t|v[\s\x00-\x1f]*b[\s\x00-\x1f]*s[\s\x00-\x1f]*c[\s\x00-\x1f]*r[\s\x00-\x1f]*i[\s\x00-\x1f]*p[\s\x00-\x1f]*t|data\s*:\s*text/html)\s*:`)
	mermaidDirectiveLineRe  = regexp.MustCompile(`(?im)^([ \t]*)(?:click|call)\b[^\n]*`)
	mermaidKeywordRe        = regexp.MustCompile(`(?i)\b(?:click|call)\b`)
)

func SanitizeMarkdownComment(input string) string {
	sanitized := dangerousHTMLTagCloseRe.ReplaceAllString(input, "&lt;/$1&gt;")
	sanitized = dangerousHTMLTagOpenRe.ReplaceAllString(sanitized, "&lt;$1$2")
	sanitized = dangerousEventErrRe.ReplaceAllString(sanitized, "data-blocked-err=")
	sanitized = dangerousEventLoadRe.ReplaceAllString(sanitized, "data-blocked-load=")
	sanitized = dangerousEventClickRe.ReplaceAllString(sanitized, "data-blocked-click=")
	sanitized = dangerousEventHoverRe.ReplaceAllString(sanitized, "data-blocked-hover=")
	sanitized = dangerousEventToggleRe.ReplaceAllString(sanitized, "data-blocked-toggle=")
	sanitized = dangerousEventAttrRe.ReplaceAllString(sanitized, "data-blocked-attr=")
	sanitized = dangerousURISchemeRe.ReplaceAllString(sanitized, "about:blank#blocked:")
	sanitized = mermaidDirectiveLineRe.ReplaceAllStringFunc(sanitized, func(line string) string {
		return mermaidKeywordRe.ReplaceAllString(line, "noop")
	})
	return sanitized
}

func sanitizeMarkdownComment(input string) string {
	return SanitizeMarkdownComment(input)
}

func scmCloneURL(provider models.SCMProvider, namespace string) string {
	ns := strings.Trim(strings.TrimSpace(namespace), "/")
	if ns == "" {
		return ""
	}
	switch strings.ToLower(string(provider)) {
	case "", "github":
		return fmt.Sprintf("https://github.com/%s.git", ns)
	case "gitlab":
		return fmt.Sprintf("https://gitlab.com/%s.git", ns)
	case "bitbucket":
		return fmt.Sprintf("https://bitbucket.org/%s.git", ns)
	default:
		return ""
	}
}

func scmPullRequestURL(provider models.SCMProvider, namespace string, prNumber int) string {
	ns := strings.Trim(strings.TrimSpace(namespace), "/")
	if ns == "" || prNumber <= 0 {
		return ""
	}
	switch strings.ToLower(string(provider)) {
	case "", "github":
		return fmt.Sprintf("https://github.com/%s/pull/%d", ns, prNumber)
	case "gitlab":
		return fmt.Sprintf("https://gitlab.com/%s/-/merge_requests/%d", ns, prNumber)
	case "bitbucket":
		return fmt.Sprintf("https://bitbucket.org/%s/pull-requests/%d", ns, prNumber)
	default:
		return ""
	}
}

func (o *Orchestrator) resolveSandboxAuthToken(ctx context.Context, task ExecutionTask) string {
	if o.repo != nil && task.WorkspaceID != uuid.Nil {
		if conn, err := o.repo.GetIntegrationConnection(ctx, task.WorkspaceID, task.Provider); err == nil && conn != nil && conn.IsConnected {
			if conn.Provider == models.ProviderGitHub && conn.AuthType == "app" && conn.InstallationID > 0 && o.tokenRotator != nil {
				if tok, err := o.tokenRotator.GetInstallationToken(ctx, conn.InstallationID); err == nil && tok != "" {
					return tok
				}
			}
		}
		if tok, err := o.repo.GetDecryptedIntegrationToken(ctx, task.WorkspaceID, task.Provider); err == nil && tok != "" {
			return tok
		}
	}
	if task.Provider == models.ProviderGitHub && task.InstallationID > 0 && o.tokenRotator != nil {
		if tok, err := o.tokenRotator.GetInstallationToken(ctx, task.InstallationID); err == nil && tok != "" {
			return tok
		}
	}
	return ""
}

func formatCommentBody(f models.CodeFinding) string {
	return SanitizeMarkdownComment(FormatRichInlineComment(f, true))
}
