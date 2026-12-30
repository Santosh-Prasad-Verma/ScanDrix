package review

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/codeanalysis/ast"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/priority"
	"github.com/scandrix/backend/internal/review/rulesengine"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/enclave"
	"github.com/scandrix/backend/internal/telemetry"
	"github.com/scandrix/backend/pkg/crypto"
	"github.com/scandrix/backend/pkg/models"
)

func (o *Orchestrator) loadSovereigntyPolicy(ctx context.Context, wsID uuid.UUID) (*llm.SovereigntyPolicy, error) {
	if o.orgParamReader == nil || wsID == uuid.Nil {
		return nil, nil
	}
	param, err := o.orgParamReader.GetOrganizationParameter(ctx, wsID, "data_sovereignty_config")
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		return nil, nil
	}
	pol, parseErr := llm.ParseSovereigntyPolicy(param.ConfigValue)
	if parseErr != nil {
		return nil, fmt.Errorf("invalid workspace data_sovereignty_config: %w", parseErr)
	}
	return pol, nil
}

func (o *Orchestrator) prepareReviewContext(ctx context.Context, task *ExecutionTask) (models.RepositoryReviewSettings, bool, error) {
	initialRawDiffEmpty := len(strings.TrimSpace(task.RawDiff)) == 0
	var settings models.RepositoryReviewSettings

	if o.settingsReader != nil {
		s, err := o.settingsReader.GetRepositoryReviewSettings(ctx, task.WorkspaceID, task.RepositoryID)
		if err != nil {
			return settings, false, err
		}
		settings = s
		reason, err := repositoryPolicyReason(settings, *task)
		if err != nil {
			return settings, false, err
		}
		if reason != "" {
			slog.Info("Review skipped per repository policy", "reason", reason, "review_id", task.ReviewID)
			if reason == "bot review excluded" {
				o.publishBotSkipNotice(ctx, *task, settings)
			}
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
			return settings, true, nil
		}
		if initialRawDiffEmpty {
			return settings, false, o.failEmptyDiffReview(ctx, *task, "pull request diff is empty or could not be fetched from SCM")
		}
		task.RawDiff = filterRepositoryDiff(task.RawDiff, settings.IgnoredPaths)
		if len(strings.TrimSpace(task.RawDiff)) == 0 {
			slog.Info("Review skipped: all diff content filtered by repository policy", "review_id", task.ReviewID)
			return settings, true, nil
		}
	} else {
		if !task.Manual && IsBotPullRequestAuthor(task.Author) {
			slog.Info("Review skipped per default bot author policy", "review_id", task.ReviewID, "author", task.Author)
			o.publishBotSkipNotice(ctx, *task, settings)
			if o.repo != nil && task.ReviewID != uuid.Nil && task.WorkspaceID != uuid.Nil {
				_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateSkipped, 0)
			}
			return settings, true, nil
		}
		if initialRawDiffEmpty {
			return settings, false, o.failEmptyDiffReview(ctx, *task, "pull request diff is empty or could not be fetched from SCM")
		}
	}

	if !task.Manual && o.repo != nil && task.WorkspaceID != uuid.Nil && task.RepositoryID != uuid.Nil && task.PullNumber > 0 {
		since := time.Now().UTC().Add(-AutoReviewBurstWindow)
		if recentCount, bErr := o.repo.CountRecentPRReviews(ctx, task.WorkspaceID, task.RepositoryID, task.PullNumber, since, task.ReviewID); bErr == nil && ShouldPauseReviewBurst(recentCount, task.Manual) {
			slog.Info("Review auto-paused due to PR review burst threshold",
				"review_id", task.ReviewID, "repo", task.RepoNamespace, "pr", task.PullNumber,
				"recent_count", recentCount, "window", AutoReviewBurstWindow.String())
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
			})
			return settings, true, nil
		}
	}

	slog.Info("Starting pull request review execution", "review_id", task.ReviewID, "repo", task.RepoNamespace, "pr", task.PullNumber)
	if o.repo != nil {
		existing, _ := o.repo.GetReview(ctx, task.WorkspaceID, task.ReviewID)
		if existing == nil {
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
					"review_id", task.ReviewID, "workspace_id", task.WorkspaceID, "repository_id", task.RepositoryID,
					"repo", task.RepoNamespace, "error", createErr)
				return settings, false, fmt.Errorf("failed to persist review record: %w", createErr)
			}
		} else {
			_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateProcessing, 0)
		}
	}
	return settings, false, nil
}

func (o *Orchestrator) skipDuplicateCommitReview(ctx context.Context, task ExecutionTask, activeGitHubPub SCMPublisher, checkRunCompleted *bool) bool {
	if task.Manual || task.HeadSHA == "" {
		return false
	}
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
	if !alreadyReviewed {
		return false
	}

	slog.Info("Skipping duplicate automated review for already-reviewed commit SHA",
		"review_id", task.ReviewID, "repo", task.RepoNamespace, "pr", task.PullNumber, "head_sha", task.HeadSHA)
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
			*checkRunCompleted = true
		}
	}
	return true
}

func (o *Orchestrator) finalizeIncompleteCheckRun(checkRunCompleted *bool, task *ExecutionTask, activeGitHubPub SCMPublisher, lastErrMsg *string) {
	if *checkRunCompleted || task.CheckRunID <= 0 || activeGitHubPub == nil || task.RepoNamespace == "" {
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
	if *lastErrMsg != "" {
		msg = SanitizeMarkdownComment(*lastErrMsg)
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
}

func (o *Orchestrator) postProgressAndCreateCheckRun(ctx context.Context, task *ExecutionTask, settings models.RepositoryReviewSettings, activeGitHubPub SCMPublisher, stickyPub StickyCommentPublisher) int64 {
	var initialCommentID int64
	if !settings.DryRunEnabled && (task.Provider == "" || task.Provider == models.ProviderGitHub) && task.RepoNamespace != "" && task.PullNumber > 0 {
		parts := strings.Split(task.RepoNamespace, "/")
		if len(parts) == 2 {
			if stickyPub != nil {
				initialCommentID = o.postInitialStickyComment(ctx, stickyPub, parts[0], parts[1], task.PullNumber, *task)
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
	return initialCommentID
}

func (o *Orchestrator) failDiffParse(ctx context.Context, task ExecutionTask, err error) {
	slog.Error("Failed to parse unified diff", "error", err)
	if o.repo != nil {
		_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateFailed, 0)
	}
	if o.streamHub != nil {
		o.streamHub.Broadcast(task.ReviewID, "review_failed", "FAILED", map[string]string{"error": err.Error()})
	}
}

func (o *Orchestrator) readWorkspaceSandboxPolicy(ctx context.Context, wsID uuid.UUID) (*database.WorkspaceSandboxPolicy, error) {
	if o == nil || wsID == uuid.Nil {
		return nil, nil
	}
	if o.sandboxPolicyReader != nil {
		return o.sandboxPolicyReader.GetWorkspaceSandboxPolicy(ctx, wsID)
	}
	if o.repo != nil && o.repo.Client() != nil {
		return o.repo.GetWorkspaceSandboxPolicy(ctx, wsID)
	}
	return nil, nil
}

func (o *Orchestrator) readRepoReadOnlyCloneToken(ctx context.Context, wsID, repoID uuid.UUID) (models.SCMProvider, string, string, error) {
	if o == nil || wsID == uuid.Nil || repoID == uuid.Nil {
		return "", "", "", nil
	}
	if o.repoCloneTokenReader != nil {
		return o.repoCloneTokenReader.GetDecryptedRepoReadOnlyCloneToken(ctx, wsID, repoID)
	}
	if o.repo != nil && o.repo.Client() != nil {
		return o.repo.GetDecryptedRepoReadOnlyCloneToken(ctx, wsID, repoID)
	}
	return "", "", "", nil
}

func (o *Orchestrator) acquireSandboxLease(ctx context.Context, task ExecutionTask) (string, contracts.SandboxInstance) {
	leaseID, inst, _ := o.acquireSandboxLeaseForStage(ctx, task, "static")
	return leaseID, inst
}

func (o *Orchestrator) acquireSandboxLeaseForStage(ctx context.Context, task ExecutionTask, stage string) (string, contracts.SandboxInstance, *contracts.CreateSandboxParams) {
	if o.sandboxLeaseMgr == nil || task.PullNumber <= 0 || task.RepoNamespace == "" {
		return "", nil, nil
	}
	cleanProv := strings.ToLower(strings.TrimSpace(string(task.Provider)))
	if cleanProv == string(models.ProviderBitbucket) && task.IsFork {
		slog.Info("P0-05: skipping sandbox provisioning for Bitbucket Cloud fork PR (diff-only launch policy)",
			"repo", task.RepoNamespace,
			"pr", task.PullNumber,
		)
		return "", nil, nil
	}

	// P0-08 / P0-04: Enforce workspace sandbox pause switch and GL/BB sandbox allowlist.
	// Fail closed to diff-only for ALL providers whenever policy state cannot be verified.
	if pol, polErr := o.readWorkspaceSandboxPolicy(ctx, task.WorkspaceID); polErr != nil {
		slog.Warn("P0-04/P0-08: unable to verify workspace sandbox policy; failing closed to diff-only",
			"workspace_id", task.WorkspaceID,
			"provider", cleanProv,
			"error", polErr,
		)
		return "", nil, nil
	} else if pol != nil {
		if pol.SandboxPaused {
			slog.Info("P0-04/P0-08: skipping sandbox provisioning — workspace sandboxes paused",
				"workspace_id", task.WorkspaceID,
				"reason", pol.SandboxPausedReason,
			)
			return "", nil, nil
		}
		if (cleanProv == string(models.ProviderGitLab) || cleanProv == string(models.ProviderBitbucket)) && !pol.GLBBSandboxEnabled {
			slog.Info("P0-08: skipping GL/BB sandbox provisioning — workspace not allowlisted (gl_bb_sandbox_enabled=false)",
				"workspace_id", task.WorkspaceID,
				"provider", cleanProv,
				"repo", task.RepoNamespace,
			)
			return "", nil, nil
		}
	}

	jobID := strings.TrimSpace(task.ReviewID.String())
	if task.ReviewID == uuid.Nil {
		jobID = uuid.NewString()
	}
	prKey, err := contracts.BuildJobPrKey(task.WorkspaceID.String(), task.RepositoryID.String(), task.PullNumber, jobID)
	if err != nil {
		return "", nil, nil
	}
	cleanStage := strings.TrimSpace(stage)
	if cleanStage == "" {
		cleanStage = "static"
	}
	sbxMeta := map[string]string{"stage": cleanStage}
	if task.WorkspaceID != uuid.Nil {
		sbxMeta["workspace_id"] = task.WorkspaceID.String()
	}

	var cloneParams contracts.CreateSandboxParams
	var proxyHandle string
	if o.cloneEnclaveClient != nil && o.cloneEnclaveClient.IsConfigured() {
		opaqueArchive, ok := o.fetchOpaqueArchiveFromEnclave(ctx, task)
		if !ok {
			return "", nil, nil
		}
		cloneParams = contracts.CreateSandboxParams{
			Platform:        task.Provider,
			PRNumber:        task.PullNumber,
			Branch:          task.SourceBranch,
			BaseBranch:      task.BaseBranch,
			CheckoutSHA:     strings.ToLower(strings.TrimSpace(task.HeadSHA)),
			IsFork:          task.IsFork,
			OpaqueArchive:   opaqueArchive,
			SandboxMetadata: sbxMeta,
		}
	} else if contracts.IsProductionLikeEnv() {
		// P0-05 fail-closed: production/staging MUST NEVER fall back to legacy GIT_AUTH_HEADER inside a microVM.
		slog.Warn("P0-05: CLONE_ENCLAVE_URL unconfigured in production/staging — failing closed (no GIT_AUTH_HEADER fallback)",
			"repo", task.RepoNamespace,
			"pr", task.PullNumber,
		)
		return "", nil, nil
	} else {
		cloneParams = contracts.CreateSandboxParams{
			CloneURL:        scmCloneURL(task.Provider, task.RepoNamespace),
			AuthToken:       o.resolveSandboxAuthToken(ctx, task),
			Platform:        task.Provider,
			PRNumber:        task.PullNumber,
			Branch:          task.SourceBranch,
			BaseBranch:      task.BaseBranch,
			CheckoutSHA:     task.HeadSHA,
			IsFork:          task.IsFork,
			UnifiedDiff:     task.RawDiff,
			SandboxMetadata: sbxMeta,
		}
		proxyHandle = o.attachCredentialProxyGrant(task, &cloneParams)
	}
	acq, err := o.sandboxLeaseMgr.Acquire(ctx, prKey, "review", 0, &cloneParams)
	if err != nil || acq == nil {
		if proxyHandle != "" && o.credentialBroker != nil {
			o.credentialBroker.RevokeHandle(proxyHandle)
		}
		if err != nil {
			slog.Warn("Sandbox lease acquisition skipped or failed, continuing review self-contained", "pr_key", prKey, "error", err)
		}
		return "", nil, nil
	}
	slog.Info("Acquired sandbox lease for review", "pr_key", prKey, "lease_id", acq.LeaseID, "stage", cleanStage)
	o.prepareCodingEnvironmentInSandbox(ctx, task, acq.Sandbox, cloneParams.SandboxMetadata)
	return acq.LeaseID, acq.Sandbox, &cloneParams
}

const (
	maxASTAnalysisTotalBytes = 2 * 1024 * 1024 // 2 MiB aggregate AST patch budget per review
	maxASTPerFileBytes       = 512 * 1024      // 512 KiB per-file ceiling to skip bloated generated files
)

func (o *Orchestrator) runStaticAndASTAnalysis(ctx context.Context, task ExecutionTask, patches []*diff.FilePatch, customDetectors []*rulesengine.DrixyRule) []models.CodeFinding {
	var allFindings []models.CodeFinding
	if o.rulesEvaluator != nil {
		if o.streamHub != nil {
			o.streamHub.Broadcast(task.ReviewID, "stage_started", "EVALUATING_RULES", nil)
		}
		ruleFindings := o.rulesEvaluator.EvaluatePatches(task.ReviewID, task.WorkspaceID, patches)
		for i := range ruleFindings {
			if ruleFindings[i].Evidence == nil {
				ruleFindings[i].Evidence = &models.FindingEvidence{}
			}
			if ruleFindings[i].Evidence.RuleID == "" {
				ruleFindings[i].Evidence.RuleID = "analyzer:rule:" + ruleFindings[i].Category
			} else if !strings.HasPrefix(strings.ToLower(ruleFindings[i].Evidence.RuleID), "analyzer:") {
				ruleFindings[i].Evidence.RuleID = "analyzer:rule:" + ruleFindings[i].Evidence.RuleID
			}
			ruleFindings[i].Evidence.VerifierVerdict = "unverified"
		}
		allFindings = append(allFindings, ruleFindings...)
		slog.Info("Rule evaluation finished", "findings", len(ruleFindings))
	}

	if len(customDetectors) > 0 {
		customEval := rulesengine.NewDetectorEvaluator()
		customFindings := customEval.EvaluateRules(ctx, task.ReviewID, task.WorkspaceID, customDetectors, patches)
		for i := range customFindings {
			if customFindings[i].Evidence == nil {
				customFindings[i].Evidence = &models.FindingEvidence{}
			}
			if !strings.HasPrefix(strings.ToLower(customFindings[i].Evidence.RuleID), "analyzer:") {
				customFindings[i].Evidence.RuleID = "analyzer:t0:" + customFindings[i].Title
			}
			customFindings[i].Evidence.VerifierVerdict = "unverified"
		}
		allFindings = append(allFindings, customFindings...)
		slog.Info("Custom Drixy detector evaluation finished", "detectors", len(customDetectors), "findings", len(customFindings))
	}

	if o.isSupplyChainCooldownEnabledForWorkspace(ctx, task.WorkspaceID) {
		scReport := o.supplyChainChecker.EvaluatePatches(ctx, task.ReviewID, task.WorkspaceID, patches)
		if len(scReport.Findings) > 0 {
			allFindings = append(allFindings, scReport.Findings...)
		}
		if len(scReport.Findings) > 0 || len(scReport.SkippedReasons) > 0 {
			slog.Info("Supply-chain cooldown evaluation finished",
				"checked", scReport.CheckedCount,
				"findings", len(scReport.Findings),
				"skipped", scReport.SkippedReasons)
		}
	}

	complexityAnalyzer := ast.NewASTComplexityAnalyzer()
	totalASTBytes := 0
	for _, patch := range patches {
		if ctx.Err() != nil {
			break
		}
		if totalASTBytes >= maxASTAnalysisTotalBytes {
			slog.Info("AST complexity analysis byte budget reached; stopping further AST scans", "budget_bytes", maxASTAnalysisTotalBytes)
			break
		}
		if patch.NewPath == "" || len(patch.Hunks) == 0 {
			continue
		}

		var patchContent strings.Builder
		oversizedFile := false
		for _, h := range patch.Hunks {
			for _, line := range h.Lines {
				if line.Type == diff.LineDeletion {
					continue
				}
				nextLen := patchContent.Len() + len(line.Content) + 1
				if nextLen > maxASTPerFileBytes || totalASTBytes+nextLen > maxASTAnalysisTotalBytes {
					oversizedFile = true
					break
				}
				patchContent.WriteString(line.Content)
				patchContent.WriteByte('\n')
			}
			if oversizedFile {
				break
			}
		}
		if oversizedFile {
			if totalASTBytes+maxASTPerFileBytes > maxASTAnalysisTotalBytes {
				break
			}
			continue
		}
		totalASTBytes += patchContent.Len()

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
	return allFindings
}

func scoreAndPrioritizePatches(reviewID uuid.UUID, patches []*diff.FilePatch) ([]priority.ScoredFileChange, map[string]*diff.FilePatch) {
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

	// Build basename -> target file paths index in O(F) and deduplicated edges in O(L) linear pass.
	baseToTargets := make(map[string][]string, len(fileChanges))
	targetSeen := make(map[string]map[string]struct{}, len(fileChanges))
	for _, f := range fileChanges {
		base := stripBaseWithoutExt(f.FilePath)
		if len(base) <= 2 {
			continue
		}
		key := strings.ToLower(base)
		if targetSeen[key] == nil {
			targetSeen[key] = make(map[string]struct{})
		}
		if _, exists := targetSeen[key][f.FilePath]; !exists {
			targetSeen[key][f.FilePath] = struct{}{}
			baseToTargets[key] = append(baseToTargets[key], f.FilePath)
		}
	}

	var graphEdges []priority.GraphEdge
	seenEdge := make(map[string]struct{})
	for _, f1 := range fileChanges {
		p, ok := patchMap[f1.FilePath]
		if !ok || p == nil {
			continue
		}
		for _, h := range p.Hunks {
			for _, line := range h.Lines {
				if line.Type == diff.LineDeletion {
					continue
				}
				scanLineTokensForEdges(line.Content, f1.FilePath, baseToTargets, seenEdge, &graphEdges)
			}
		}
	}

	scoredFiles := priority.ScoreAndPrioritizeFiles(fileChanges, graphEdges)
	slog.Info("Computed blast-radius call-graph scores for review", "review_id", reviewID, "files_scored", len(scoredFiles))
	return scoredFiles, patchMap
}

func stripBaseWithoutExt(path string) string {
	base := path
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	if extIdx := strings.LastIndex(base, "."); extIdx > 0 {
		base = base[:extIdx]
	}
	return base
}

func isTokenChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-' || b == '.'
}

func scanLineTokensForEdges(
	content string,
	sourceFile string,
	baseToTargets map[string][]string,
	seenEdge map[string]struct{},
	edges *[]priority.GraphEdge,
) {
	recordToken := func(tok string) {
		if len(tok) <= 2 {
			return
		}
		targets, ok := baseToTargets[strings.ToLower(tok)]
		if !ok {
			return
		}
		for _, targetFile := range targets {
			if targetFile == sourceFile {
				continue
			}
			edgeKey := sourceFile + "\x00" + targetFile
			if _, exists := seenEdge[edgeKey]; exists {
				continue
			}
			seenEdge[edgeKey] = struct{}{}
			*edges = append(*edges, priority.GraphEdge{
				Kind:       priority.EdgeCalls,
				SourceFile: sourceFile,
				TargetFile: targetFile,
			})
		}
	}

	n := len(content)
	for i := 0; i < n; {
		if !isTokenChar(content[i]) {
			i++
			continue
		}
		start := i
		hasDot := false
		for i < n && isTokenChar(content[i]) {
			if content[i] == '.' {
				hasDot = true
			}
			i++
		}
		seg := content[start:i]
		recordToken(seg)
		if hasDot {
			if extIdx := strings.LastIndexByte(seg, '.'); extIdx > 2 {
				recordToken(seg[:extIdx])
			}
			subStart := 0
			for j := 0; j <= len(seg); j++ {
				if j == len(seg) || seg[j] == '.' {
					if j-subStart > 2 {
						recordToken(seg[subStart:j])
					}
					subStart = j + 1
				}
			}
		}
	}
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

func (o *Orchestrator) fetchOpaqueArchiveFromEnclave(ctx context.Context, task ExecutionTask) ([]byte, bool) {
	if o == nil || o.cloneEnclaveClient == nil || !o.cloneEnclaveClient.IsConfigured() {
		return nil, false
	}
	if err := contracts.ValidateStrict40HexSHA(task.HeadSHA); err != nil {
		slog.Warn("P0-05: invalid 40-hex HeadSHA; skipping sandbox enclave clone",
			"repo", task.RepoNamespace,
			"pr", task.PullNumber,
			"error", err,
		)
		return nil, false
	}
	cloneURL, err := contracts.BuildAllowlistedCloneURL(task.Provider, task.RepoNamespace)
	if err != nil {
		slog.Warn("P0-05: repository host not allowlisted for enclave clone; degrading to diff-only",
			"repo", task.RepoNamespace,
			"provider", task.Provider,
			"error", err,
		)
		return nil, false
	}

	authToken, mintedScoped, tokErr := o.resolveEnclaveCloneToken(ctx, task)
	if tokErr != nil {
		slog.Warn("P0-05: failed minting single-repo scoped clone token; failing closed",
			"repo", task.RepoNamespace,
			"pr", task.PullNumber,
			"error", tokErr,
		)
		return nil, false
	}
	if mintedScoped && authToken != "" && o.tokenRotator != nil {
		defer func(tok string) {
			revCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if rErr := o.tokenRotator.RevokeInstallationToken(revCtx, tok); rErr != nil {
				telemetry.GetMetrics().RecordGitTokenRevokeFailure(string(task.Provider), task.RepoNamespace, rErr)
				slog.Warn("P0-05: failed revoking scoped GitHub clone token",
					"repo", task.RepoNamespace,
					"error", rErr,
				)
			}
		}(authToken)
	}

	res, cErr := o.cloneEnclaveClient.FetchOpaqueArchive(ctx, enclave.CloneRequest{
		Provider:      task.Provider,
		RepoNamespace: task.RepoNamespace,
		RepoURL:       cloneURL,
		PRNumber:      task.PullNumber,
		SourceBranch:  task.SourceBranch,
		BaseBranch:    task.BaseBranch,
		HeadSHA:       task.HeadSHA,
		AuthToken:     authToken,
		IsFork:        task.IsFork,
		UnifiedDiff:   task.RawDiff,
	})
	if cErr != nil {
		telemetry.GetMetrics().RecordEnclaveArchive(string(task.Provider), "error", cErr.Error(), 0)
		slog.Warn("P0-05: isolated clone enclave failed; failing closed to diff-only",
			"repo", task.RepoNamespace,
			"pr", task.PullNumber,
			"error", cErr,
		)
		return nil, false
	}
	if res == nil || res.Status != "ok" || len(res.ArchiveTarGz) == 0 {
		skipReason := "empty_archive"
		if res != nil && res.SkipReason != "" {
			skipReason = res.SkipReason
		}
		telemetry.GetMetrics().RecordEnclaveArchive(string(task.Provider), "skipped", skipReason, 0)
		slog.Info("P0-05: clone enclave skipped sandbox provisioning (degrading cleanly)",
			"repo", task.RepoNamespace,
			"pr", task.PullNumber,
			"reason", skipReason,
		)
		return nil, false
	}
	telemetry.GetMetrics().RecordEnclaveArchive(string(task.Provider), "ok", "", int64(len(res.ArchiveTarGz)))
	return res.ArchiveTarGz, true
}

func (o *Orchestrator) resolveEnclaveCloneToken(ctx context.Context, task ExecutionTask) (token string, mintedScoped bool, err error) {
	if strings.EqualFold(strings.TrimSpace(string(task.Provider)), string(models.ProviderGitHub)) {
		var installID int64
		if o.repo != nil && task.WorkspaceID != uuid.Nil {
			if conn, cErr := o.repo.GetIntegrationConnection(ctx, task.WorkspaceID, task.Provider); cErr == nil && conn != nil && conn.IsConnected {
				if conn.Provider == models.ProviderGitHub && conn.AuthType == "app" && conn.InstallationID > 0 {
					installID = conn.InstallationID
				}
			}
		}
		if installID <= 0 {
			installID = task.InstallationID
		}
		if installID > 0 && o.tokenRotator != nil {
			tok, mErr := o.tokenRotator.MintScopedRepoReadToken(ctx, installID, task.RepoNamespace)
			if mErr != nil {
				return "", false, mErr
			}
			return tok, true, nil
		}
		if o.repo != nil && task.WorkspaceID != uuid.Nil {
			if tok, dErr := o.repo.GetDecryptedIntegrationToken(ctx, task.WorkspaceID, task.Provider); dErr == nil && tok != "" {
				return tok, false, nil
			}
		}
		return "", false, nil
	}
	// P0-08: For GitLab/Bitbucket sandboxes, strictly resolve the per-repo RO clone token
	// bound with {workspace_id, repo_id} KMS EncryptionContext. Never reuse workspace comment PATs.
	cleanProv := strings.ToLower(strings.TrimSpace(string(task.Provider)))
	if cleanProv == string(models.ProviderGitLab) || cleanProv == string(models.ProviderBitbucket) {
		if task.WorkspaceID == uuid.Nil || task.RepositoryID == uuid.Nil {
			return "", false, fmt.Errorf("P0-08: %s clone token requires workspace_id and repository_id", cleanProv)
		}
		_, tok, _, dErr := o.readRepoReadOnlyCloneToken(ctx, task.WorkspaceID, task.RepositoryID)
		if dErr != nil {
			return "", false, dErr
		}
		if strings.TrimSpace(tok) == "" {
			return "", false, fmt.Errorf("P0-08: no per-repo read-only clone token configured for %s (%s)", task.RepoNamespace, task.RepositoryID)
		}
		return tok, false, nil
	}
	return "", false, nil
}
