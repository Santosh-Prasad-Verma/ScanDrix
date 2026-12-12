package review

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	harnessContracts "github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/retention"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/integrations/pm"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/embedding"
	notifapp "github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	notifrecipient "github.com/scandrix/backend/internal/notifications/domain/recipient"
	"github.com/scandrix/backend/internal/platform"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/review/behavior"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/internal/review/feedback"
	"github.com/scandrix/backend/internal/review/rulesengine"
	"github.com/scandrix/backend/internal/rules"
	drixyRepos "github.com/scandrix/backend/internal/rules/drixy/infrastructure/adapters/repositories"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/internal/workflows"
	"github.com/scandrix/backend/pkg/models"
)

// 1. REVIEW ORCHESTRATOR MODEL & SCM CONTRACTS (Pipeline state & dependencies)

// SCMPublisher publishes inline reviews and updates commit checks on SCM providers.
type SCMPublisher interface {
	SubmitPullRequestReview(ctx context.Context, owner, repo string, pullNumber int, submission github.PullReviewSubmission) error
	UpdateCheckRun(ctx context.Context, owner, repo string, checkRunID int64, req github.UpdateCheckRunRequest) error
}

// OrgParamReader retrieves organization-scoped configuration parameters.
type OrgParamReader interface {
	GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
}

// ZeroRetentionPurger immediately scrubs persisted code, vector memory, and review artifacts on review completion.
type ZeroRetentionPurger interface {
	PurgeWorkspaceImmediate(ctx context.Context, wsID uuid.UUID) (retention.PurgeSummary, error)
}

// ReviewBatchPublisher publishes atomic batched pull request reviews with rate pacing.
type ReviewBatchPublisher interface {
	PublishBatchedReview(ctx context.Context, req platformgithub.BatchedReviewRequest) (*platformgithub.ReviewResponse, error)
}

// Orchestrator coordinates the end-to-end pull request code review pipeline.
type Orchestrator struct {
	repo              *database.Repository
	llmGateway        *llm.Gateway
	artifactClient    storage.Driver
	rulesEvaluator    *rules.Evaluator
	scmPublisher      SCMPublisher
	scmBatchPublisher ReviewBatchPublisher
	platformAdapter   platform.SCMAdapter
	tokenRotator      *platformgithub.AppTokenRotator
	attestor          *intoto.ProvenanceAttestor
	autoTicketMgr     *pm.AutoTicketManager
	notifSvc          *notifapp.NotificationService
	streamHub         *StreamHub
	feedbackService   *feedback.SemanticFeedbackService
	sandboxLeaseMgr   contracts.ISandboxLeaseManager
	retentionPurger   ZeroRetentionPurger
	docSearchSvc      *docdiscovery.DocumentationSearchService
	wfClient          *workflows.CloudflareClient
	settingsReader    repositorySettingsReader
	orgParamReader    OrgParamReader
	drixyRulesReader  DrixyRuleReader
	supplyChainChecker *rulesengine.SupplyChainCooldownChecker
	agentRunner        harnessContracts.AgentRunner
	agentRunnerFactory AgentRunnerFactory
	behaviorPromptFn   behavior.PromptBehaviorFunc
	skillsDir          string
	githubAPIBaseURL  string
	githubHTTPClient  *http.Client
	bgMu              sync.Mutex
	bgDraining        bool
	bgWG              sync.WaitGroup
}

// trackBackgroundTask registers and launches a detached post-review goroutine
// unless Drain has already started, so shutdown drains cleanly without leaking work.
func (o *Orchestrator) trackBackgroundTask(fn func()) {
	if o == nil || fn == nil {
		return
	}
	o.bgMu.Lock()
	if o.bgDraining {
		o.bgMu.Unlock()
		return
	}
	o.bgWG.Add(1)
	o.bgMu.Unlock()

	go func() {
		defer o.bgWG.Done()
		fn()
	}()
}

// Drain stops accepting new background tasks on the orchestrator and waits for
// in-flight post-review triggers to finish or for ctx to expire.
func (o *Orchestrator) Drain(ctx context.Context) error {
	if o == nil {
		return nil
	}
	o.bgMu.Lock()
	o.bgDraining = true
	o.bgMu.Unlock()

	done := make(chan struct{})
	go func() {
		o.bgWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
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
	var drReader DrixyRuleReader
	if repo != nil {
		fbService = feedback.NewSemanticFeedbackService(repo, embedding.NewDeterministicSemanticEmbedder())
		drReader = drixyRepos.NewPostgresDrixyRulesRepository(repo.Client())
	}
	var sr repositorySettingsReader
	var pr OrgParamReader
	var zeroPurger ZeroRetentionPurger
	if repo != nil {
		sr = repo
		pr = repo
		if client := repo.Client(); client != nil {
			p := retention.NewPurger(client, nil)
			if deleter, ok := artifactClient.(retention.RetentionArtifactDeleter); ok {
				p.WithArtifactStore(deleter)
			}
			zeroPurger = p
		}
	}
	var scChecker *rulesengine.SupplyChainCooldownChecker
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("SCANDRIX_DISABLE_SUPPLY_CHAIN_COOLDOWN")), "true") {
		scChecker = rulesengine.NewSupplyChainCooldownChecker(rulesengine.NewHTTPPackageMetadataFetcher())
	}
	return &Orchestrator{
		repo:               repo,
		llmGateway:         llmGateway,
		artifactClient:     artifactClient,
		rulesEvaluator:     rulesEvaluator,
		feedbackService:    fbService,
		retentionPurger:    zeroPurger,
		settingsReader:     sr,
		orgParamReader:     pr,
		drixyRulesReader:   drReader,
		supplyChainChecker: scChecker,
		agentRunnerFactory: NewSlotAgentRunnerFactory(llmGateway),
		skillsDir:          ResolveDefaultSkillsDir(),
	}
}

func (o *Orchestrator) SetSupplyChainChecker(c *rulesengine.SupplyChainCooldownChecker) {
	o.supplyChainChecker = c
}

// SetAgentRunner injects a custom AgentRunner for live agentcore PR reviews (or tests).
func (o *Orchestrator) SetAgentRunner(r harnessContracts.AgentRunner) {
	o.agentRunner = r
}

// SetAgentRunnerFactory configures a slot- and tenant-aware AgentRunner builder.
func (o *Orchestrator) SetAgentRunnerFactory(fn AgentRunnerFactory) {
	o.agentRunnerFactory = fn
}

// SetBehaviorPromptFunc injects a custom structured Behavior & Impact prompt executor.
func (o *Orchestrator) SetBehaviorPromptFunc(fn behavior.PromptBehaviorFunc) {
	o.behaviorPromptFn = fn
}

func (o *Orchestrator) SetRetentionPurger(p ZeroRetentionPurger)                  { o.retentionPurger = p }

func (o *Orchestrator) SetOrgParamReader(r OrgParamReader)                       { o.orgParamReader = r }
func (o *Orchestrator) SetDrixyRuleReader(r DrixyRuleReader)                    { o.drixyRulesReader = r }
func (o *Orchestrator) SetSkillsDir(dir string)                                  { o.skillsDir = dir }
func (o *Orchestrator) SetFeedbackService(fb *feedback.SemanticFeedbackService) { o.feedbackService = fb }
func (o *Orchestrator) SetStreamHub(hub *StreamHub)                             { o.streamHub = hub }
func (o *Orchestrator) SetSCMPublisher(pub SCMPublisher)                        { o.scmPublisher = pub }
func (o *Orchestrator) SetSCMBatchPublisher(pub ReviewBatchPublisher)           { o.scmBatchPublisher = pub }
func (o *Orchestrator) SetSCMAdapter(adapter platform.SCMAdapter)               { o.platformAdapter = adapter }
func (o *Orchestrator) SetTokenRotator(rotator *platformgithub.AppTokenRotator) { o.tokenRotator = rotator }
func (o *Orchestrator) SetProvenanceAttestor(attestor *intoto.ProvenanceAttestor) {
	o.attestor = attestor
}
func (o *Orchestrator) SetAutoTicketManager(mgr *pm.AutoTicketManager) { o.autoTicketMgr = mgr }
func (o *Orchestrator) SetNotificationService(svc *notifapp.NotificationService) {
	o.notifSvc = svc
}
func (o *Orchestrator) SetSandboxLeaseManager(lm contracts.ISandboxLeaseManager) {
	o.sandboxLeaseMgr = lm
}
func (o *Orchestrator) SetDocSearchService(svc *docdiscovery.DocumentationSearchService) {
	o.docSearchSvc = svc
}
func (o *Orchestrator) SetWorkflowClient(client *workflows.CloudflareClient) {
	o.wfClient = client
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
	if o.streamHub != nil && task.ReviewID != uuid.Nil {
		o.streamHub.RegisterReviewScope(task.ReviewID, task.WorkspaceID, task.WorkspaceID == uuid.Nil)
		defer o.streamHub.ClearReviewScope(task.ReviewID)
	}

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

	resolved := o.resolveRulesAndSkillsForReview(ctx, task, patches)
	if resolved.CombinedPromptRules != "" {
		if strings.TrimSpace(task.CustomRules) != "" {
			task.CustomRules = task.CustomRules + "\n\n" + resolved.CombinedPromptRules
		} else {
			task.CustomRules = resolved.CombinedPromptRules
		}
	}

	allFindings := o.runStaticAndASTAnalysis(ctx, task, patches, resolved.DetectorRules)
	scoredFiles, patchMap := scoreAndPrioritizePatches(task.ReviewID, patches)

	synth := o.runAISynthesisStage(ctx, task, settings, sovereigntyPolicy, patches, scoredFiles, patchMap, resolved, sandboxHandle)
	allFindings = append(allFindings, synth.findings...)
	if sandboxHandle != nil && len(allFindings) > 0 {
		allFindings = verifyFindingsInSandbox(ctx, sandboxHandle, allFindings)
	}

	o.archiveReviewDiffArtifact(ctx, task, sovereigntyPolicy)
	allFindings = o.suppressAndValidateFindings(ctx, task, allFindings)
	outcomeDecision, _ := o.resolveTaskOutcomeDecision(ctx, task, settings, patches, allFindings, 0, synth)

	if err := o.persistFindingsAndFinalizeState(ctx, task, patches, allFindings, synth.failed, outcomeDecision); err != nil {
		return err
	}
	o.emitAutoTicketsForFindings(ctx, task, allFindings)

	if o.isReviewSupersededByNewerCommit(ctx, task, allFindings, activeGitHubPub, &checkRunCompleted) {
		return nil
	}

	o.publishReviewOutcomes(ctx, task, settings, patches, allFindings, synth, initialCommentID, &checkRunCompleted)
	o.emitReviewNotifications(ctx, task, settings, sovereigntyPolicy, patches, allFindings, synth)
	o.attestReviewProvenance(ctx, task, allFindings, outcomeDecision)
	o.enforceZeroRetentionPostReview(ctx, task, sovereigntyPolicy)
	if o.wfClient != nil && o.wfClient.Configured() && len(patches) > 0 {
		tCopy := task
		patchCount := len(patches)
		o.trackBackgroundTask(func() {
			wfCtx, wfCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer wfCancel()
			if _, wfErr := o.wfClient.Trigger(wfCtx, workflows.TriggerParams{
				Action:      workflows.ActionRepoReindex,
				WorkspaceID: tCopy.WorkspaceID.String(),
				RepoID:      tCopy.RepositoryID.String(),
				RepoName:    tCopy.RepoNamespace,
				HeadSHA:     tCopy.HeadSHA,
				Metadata:    map[string]any{"files_changed": patchCount},
			}); wfErr != nil {
				slog.Debug("Cloudflare Workflow repo_reindex trigger warning", "repo", tCopy.RepoNamespace, "error", wfErr)
			}
		})
	}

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

func (o *Orchestrator) emitReviewNotifications(
	ctx context.Context,
	task ExecutionTask,
	settings models.RepositoryReviewSettings,
	sovereigntyPolicy *llm.SovereigntyPolicy,
	patches []*diff.FilePatch,
	findings []models.CodeFinding,
	synth aiSynthesisOutcome,
) {
	if o == nil || o.notifSvc == nil || task.WorkspaceID == uuid.Nil {
		return
	}

	event := catalog.EventReviewCompleted
	if synth.failed {
		event = catalog.EventReviewFailed
	}

	var criticalCount, highCount, mediumCount, lowCount int
	highest := "INFO"
	rank := 0
	for _, f := range findings {
		r := 1
		switch strings.ToUpper(string(f.Severity)) {
		case "CRITICAL":
			criticalCount++
			r = 4
		case "HIGH":
			highCount++
			r = 3
		case "MEDIUM":
			mediumCount++
			r = 2
		case "LOW":
			lowCount++
			r = 1
		default:
			r = 0
		}
		if r > rank {
			rank = r
			highest = strings.ToUpper(string(f.Severity))
		}
	}

	notifDecision, _ := o.resolveTaskOutcomeDecision(ctx, task, settings, patches, findings, 0, synth)
	verdict := notifDecision.NotificationVerdict

	prURL := scmPullRequestURL(task.Provider, task.RepoNamespace, task.PullNumber)
	dashboardBase := "https://app.scandrix.dev"
	if strings.HasPrefix(o.githubAPIBaseURL, "http") {
		dashboardBase = "https://app.scandrix.dev"
	}
	dashboardURL := fmt.Sprintf("%s/reviews/%s", dashboardBase, task.ReviewID.String())

	zeroRetention := sovereigntyPolicy != nil && sovereigntyPolicy.ZeroDiffRetention
	suppressEmail := false
	if settings.CodeReviewConfig != nil {
		if rawPref, ok := settings.CodeReviewConfig["prCompletionEmailEnabled"]; ok {
			if enabled, isBool := rawPref.(bool); isBool && !enabled {
				suppressEmail = true
			}
		}
	}

	drixyNotes := strings.TrimSpace(synth.summary)
	if zeroRetention {
		drixyNotes = fmt.Sprintf("Drixy completed review of %s #%d with %d findings (Zero-Data-Retention active).",
			task.RepoNamespace, task.PullNumber, len(findings))
	} else if drixyNotes == "" {
		if synth.failed {
			drixyNotes = fmt.Sprintf("Drixy review of %s #%d encountered an AI analysis error and fell back to deterministic checks (%d findings).",
				task.RepoNamespace, task.PullNumber, len(findings))
		} else if len(findings) == 0 {
			drixyNotes = "No blocking bugs, security issues, or custom rule violations were detected across this pull request."
		} else {
			drixyNotes = fmt.Sprintf("Drixy analyzed %d file(s) and surfaced %d finding(s) for review (highest severity: %s).",
				len(patches), len(findings), highest)
		}
	}

	var topFindings []map[string]interface{}
	if !zeroRetention && len(findings) > 0 {
		limit := len(findings)
		if limit > 6 {
			limit = 6
		}
		for i := 0; i < limit; i++ {
			f := findings[i]
			line := f.StartLine
			if line <= 0 {
				line = f.EndLine
			}
			topFindings = append(topFindings, map[string]interface{}{
				"severity": string(f.Severity),
				"filePath": f.FilePath,
				"line":     line,
				"title":    f.Title,
				"category": f.Category,
			})
		}
	}

	orgName := "your workspace"
	var recipients []notifrecipient.Recipient
	if o.repo != nil && o.repo.Client() != nil {
		authorTrim := strings.TrimSpace(task.Author)
		isBotAuthor := IsBotPullRequestAuthor(authorTrim)
		_ = o.repo.Client().ExecWithTenant(ctx, task.WorkspaceID, func(tx pgx.Tx) error {
			var name string
			if err := tx.QueryRow(ctx, `SELECT name FROM workspaces WHERE id = $1 LIMIT 1`, task.WorkspaceID).Scan(&name); err == nil && strings.TrimSpace(name) != "" {
				orgName = strings.TrimSpace(name)
			}
			if !isBotAuthor && authorTrim != "" {
				var userID string
				if err := tx.QueryRow(ctx, `
					SELECT id::text
					FROM account_profiles
					WHERE workspace_id = $1
					  AND (LOWER(email) = LOWER($2) OR SPLIT_PART(LOWER(email), '@', 1) = LOWER($2))
					LIMIT 1
				`, task.WorkspaceID, authorTrim).Scan(&userID); err == nil && strings.TrimSpace(userID) != "" {
					recipients = append(recipients, notifrecipient.ByUser(strings.TrimSpace(userID)))
				}
			}
			return nil
		})
	}
	if len(recipients) == 0 && strings.Contains(task.Author, "@") && !IsBotPullRequestAuthor(task.Author) {
		recipients = append(recipients, notifrecipient.ByEmail(strings.TrimSpace(task.Author)))
	}
	if len(recipients) == 0 && !suppressEmail && o.repo != nil && o.repo.Client() != nil {
		hasWorkspaceEmailChannel := false
		if chs, err := o.repo.ListNotificationChannels(ctx, task.WorkspaceID); err == nil {
			for _, ch := range chs {
				if ch.Enabled && strings.EqualFold(ch.Type, "EMAIL") {
					hasWorkspaceEmailChannel = true
					break
				}
			}
		}
		if !hasWorkspaceEmailChannel {
			_ = o.repo.Client().ExecWithTenant(ctx, task.WorkspaceID, func(tx pgx.Tx) error {
				var ownerID string
				if err := tx.QueryRow(ctx, `
					SELECT id::text
					FROM account_profiles
					WHERE workspace_id = $1 AND LOWER(role) = 'owner'
					ORDER BY created_at ASC
					LIMIT 1
				`, task.WorkspaceID).Scan(&ownerID); err == nil && strings.TrimSpace(ownerID) != "" {
					recipients = append(recipients, notifrecipient.ByUser(strings.TrimSpace(ownerID)))
				}
				return nil
			})
		}
	}

	payload := map[string]interface{}{
		"reviewId":         task.ReviewID.String(),
		"repositoryId":     task.RepositoryID.String(),
		"organizationName": orgName,
		"repoName":         task.RepoNamespace,
		"prNumber":         task.PullNumber,
		"prTitle":          task.Title,
		"author":           task.Author,
		"headSha":          task.HeadSHA,
		"baseBranch":       task.BaseBranch,
		"filesReviewed":    len(patches),
		"verdict":          verdict,
		"criticalCount":    criticalCount,
		"highCount":        highCount,
		"mediumCount":      mediumCount,
		"lowCount":         lowCount,
		"suggestionsCount": len(findings),
		"findingsCount":    len(findings),
		"highestSeverity":  highest,
		"severity":         highest,
		"drixyNotes":       drixyNotes,
		"summary":          drixyNotes,
		"topFindings":      topFindings,
		"reviewUrl":        prURL,
		"prUrl":            prURL,
		"ctaUrl":           prURL,
		"dashboardUrl":     dashboardURL,
		"zeroRetention":    zeroRetention,
		"suppressEmail":    suppressEmail,
	}

	go func() {
		nCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := o.notifSvc.Emit(nCtx, event, task.WorkspaceID.String(), payload, recipients, "review-"+task.ReviewID.String()); err != nil {
			slog.Debug("Review notification emit warning", "review_id", task.ReviewID, "error", err)
		}
	}()
}
