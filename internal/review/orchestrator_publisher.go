package review

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/issues"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/platform"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/review/configengine"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/internal/review/knowledge"
	"github.com/scandrix/backend/internal/review/noisefunnel"
	"github.com/scandrix/backend/internal/security/archreview"
	"github.com/scandrix/backend/internal/triage"
	"github.com/scandrix/backend/pkg/models"
)

func (o *Orchestrator) isReviewSupersededByNewerCommit(
	ctx context.Context,
	task ExecutionTask,
	allFindings []models.CodeFinding,
	activeGitHubPub SCMPublisher,
	checkRunCompleted *bool,
) bool {
	if o.repo == nil || task.WorkspaceID == uuid.Nil || task.ReviewID == uuid.Nil {
		return false
	}
	isSuperseded, err := o.repo.HasNewerReviewForPR(ctx, task.WorkspaceID, task.ReviewID)
	if err != nil || !isSuperseded {
		return false
	}
	slog.Warn("Review superseded by newer commit push, skipping comment dispatch to avoid PR race condition",
		"review_id", task.ReviewID, "repo", task.RepoNamespace, "pr", task.PullNumber)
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
			*checkRunCompleted = true
		}
	}
	return true
}

func (o *Orchestrator) publishReviewOutcomes(
	ctx context.Context,
	task ExecutionTask,
	settings models.RepositoryReviewSettings,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	synth aiSynthesisOutcome,
	initialCommentID int64,
	checkRunCompleted *bool,
) {
	scoringFindings := filterNonAbstainedFindings(allFindings, synth.failed)
	criticalCount, highCount := countSevereFindings(scoringFindings)
	hasCriticalOrHigh := criticalCount > 0 || highCount > 0

	adapter := o.platformAdapter
	if adapter == nil && task.SCMAdapter != nil {
		adapter = task.SCMAdapter
	}

	decision, ev := o.resolveTaskOutcomeDecision(ctx, task, settings, patches, allFindings, 0, synth)
	conclusion := decision.CheckConclusion
	commitStatusState := decision.CommitStatusState

	summaryText := "ScanDrix automated security review completed with zero blocking findings."
	switch {
	case synth.failed:
		summaryText = fmt.Sprintf("⚠️ **ScanDrix AI Review Incomplete:** Deep semantic review could not be completed.\n\n%s\n\nPlease trigger a re-scan via `@scandrix review`.", synth.errorMsg)
		if len(allFindings) > 0 {
			verifiedCount, hintCount := 0, 0
			for _, f := range allFindings {
				if noisefunnel.IsUnverifiedHeuristicFinding(f) {
					hintCount++
				} else {
					verifiedCount++
				}
			}
			if verifiedCount > 0 {
				summaryText += fmt.Sprintf("\n\nScanDrix deterministic analyzers identified %d verified finding(s) before failure.", verifiedCount)
			}
			if hintCount > 0 {
				summaryText += fmt.Sprintf("\n\n%d unverified static hint(s) were recorded as non-blocking notes because AI verification did not complete.", hintCount)
			}
		}
	case hasCriticalOrHigh:
		summaryText = fmt.Sprintf("ScanDrix detected %d actionable findings requiring resolution.", len(allFindings))
	case ev.LowCoverage:
		summaryText = fmt.Sprintf("⚠️ **Incomplete Diff Coverage:** Only %d/%d diff target(s) were inspected; formal approval withheld.", ev.TouchedTargets, ev.TotalTargets)
	case len(patches) > 0 && !ev.SemanticRan:
		summaryText = fmt.Sprintf("ℹ️ **Static & AST Review Only:** Semantic AI analysis did not run across %d changed file(s); formal approval withheld.", len(patches))
	case ev.SandboxUnavailable:
		summaryText = "⚠️ **Unverified (Sandbox Unavailable):** Sandbox verification did not run; automated review results are unverified and formal PR approval is blocked."
	case decision.GitHubEvent == "APPROVE":
		summaryText = "ScanDrix automated security review approved with zero blocking findings."
	}

	if synth.diffTruncated {
		summaryText += fmt.Sprintf("\n\n> ℹ️ **Notice:** PR diff size exceeded the %s context threshold; high blast-radius files and critical call-graph paths were prioritized.", formatDiffBudgetLabel(synth.diffBudgetBytes))
	}

	summaryMarkdown := formatScanDrixSummaryCommentWithDecision(
		task, patches, synth.summary, synth.positives, allFindings, synth.failed, synth.errorMsg, synth.diffTruncated, synth.behavior, decision, ev,
	)
	if synth.behavior != nil && o != nil && o.repo != nil && task.WorkspaceID != uuid.Nil && task.ReviewID != uuid.Nil {
		if behaviorJSON, mErr := json.Marshal(synth.behavior); mErr == nil {
			if sErr := o.repo.SaveReviewBehaviorAnalysis(ctx, task.WorkspaceID, task.ReviewID, behaviorJSON); sErr != nil {
				slog.Warn("Failed persisting runtime behavior summary", "review_id", task.ReviewID, "error", sErr)
			}
		}
	}
	activeGitHubPub, stickyPub := o.resolveGitHubPublisher(ctx, task)

	if settings.DryRunEnabled || task.RepoNamespace == "" || task.PullNumber <= 0 {
		return
	}
	slopAssessment, customChecks, riskAssessment, approvalState, archReport := o.evaluateHarnessAssessments(
		ctx, task, settings, patches, allFindings, synth, decision, ev, activeGitHubPub, adapter,
	)
	linkedAssessments := o.evaluateLinkedIssues(ctx, task, patches, adapter)
	linkedIssuesMD := issues.RenderLinkedIssuesWalkthroughMarkdown(linkedAssessments)
	if decision.GitHubEvent == "APPROVE" && (autoApproveCleanPRsKillSwitch || ev.SandboxUnavailable || !ev.SandboxVerified || (approvalState != nil && approvalState.Action != ActionApprove && approvalState.Action != ActionDismiss)) {
		decision.GitHubEvent = "COMMENT"
		decision.VerdictLabel = "Comment-Only (Automatic Approval Withheld)"
		if approvalState != nil && approvalState.WithheldReason != "" {
			decision.ApproveBlockedReason = approvalState.WithheldReason
		} else {
			decision.ApproveBlockedReason = "Clean PR auto-approval is hard-disabled by security kill switch (P0-00)."
		}
	}
	allFindings = o.resolveFindingsForPublishing(ctx, task, patches, allFindings)
	if o.streamHub != nil {
		o.streamHub.Broadcast(task.ReviewID, "stage_started", "PUBLISHING_REVIEW", nil)
	}

	isGitHubTask := task.Provider == "" || task.Provider == models.ProviderGitHub
	parts := strings.Split(task.RepoNamespace, "/")
	if isGitHubTask && activeGitHubPub != nil && len(parts) == 2 {
		o.publishGitHubReviewAndChecks(ctx, parts[0], parts[1], task, patches, allFindings, synth, decision, ev, summaryText, summaryMarkdown, conclusion, initialCommentID, hasCriticalOrHigh, activeGitHubPub, stickyPub, checkRunCompleted, slopAssessment, customChecks, riskAssessment, approvalState, archReport, linkedIssuesMD)
	} else if adapter != nil {
		if linkedIssuesMD != "" {
			summaryMarkdown = strings.TrimSpace(summaryMarkdown) + "\n\n" + linkedIssuesMD
		}
		publishPlatformAdapterReview(ctx, adapter, task, filterNonAbstainedFindings(allFindings, synth.failed), summaryMarkdown, summaryText, conclusion, commitStatusState)
	}
	o.syncTriageSignals(ctx, task, patches, filterNonAbstainedFindings(allFindings, synth.failed), riskAssessment, archReport)
}

func (o *Orchestrator) syncTriageSignals(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	riskAssessment *MergeRiskAssessment,
	archReport *archreview.ArchReviewReport,
) {
	if o == nil || o.repo == nil || o.repo.Client() == nil || task.WorkspaceID == uuid.Nil || task.RepositoryID == uuid.Nil || task.PullNumber <= 0 {
		return
	}
	tStore := triage.NewPostgresStore(o.repo.Client())
	if tStore == nil {
		return
	}
	maxSev := "none"
	for _, f := range allFindings {
		switch strings.ToLower(string(f.Severity)) {
		case "critical":
			maxSev = "critical"
		case "high":
			if maxSev != "critical" {
				maxSev = "high"
			}
		case "medium":
			if maxSev != "critical" && maxSev != "high" {
				maxSev = "medium"
			}
		case "low":
			if maxSev == "none" {
				maxSev = "low"
			}
		}
	}
	var secRisk, mergeRisk, blast string
	if riskAssessment != nil {
		mergeRisk = strings.ToLower(string(riskAssessment.RiskLevel))
		secRisk = strings.ToLower(string(riskAssessment.SecurityRisk))
	}
	if archReport != nil && archReport.MaxSecurityRisk != "" {
		secRisk = strings.ToLower(string(archReport.MaxSecurityRisk))
		if len(archReport.TrustBoundaries) > 0 {
			blast = "wide"
		}
	}
	changeType := "chore"
	if len(patches) > 0 {
		changeType = "feature"
	}
	_ = tStore.SyncReviewSignals(ctx, task.WorkspaceID, task.RepositoryID, task.PullNumber, task.HeadSHA, changeType, maxSev, blast, secRisk, mergeRisk, nil, collectPatchPaths(patches))
}

func (o *Orchestrator) evaluateHarnessAssessments(
	ctx context.Context,
	task ExecutionTask,
	settings models.RepositoryReviewSettings,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	synth aiSynthesisOutcome,
	decision ReviewOutcomeDecision,
	ev ReviewOutcomeEvidence,
	activeGitHubPub SCMPublisher,
	adapter platform.SCMAdapter,
) (*SlopAssessment, []gates.CustomCheckResult, *MergeRiskAssessment, *PRApprovalState, *archreview.ArchReviewReport) {
	var labelMgr PRLabelManager
	if lm, ok := activeGitHubPub.(PRLabelManager); ok {
		labelMgr = lm
	}
	slopCfg := SlopDetectionConfig{
		Enabled:         true,
		Threshold:       0.65,
		LabelName:       "needs-human-review",
		EnableLabelSync: labelMgr != nil,
	}
	slopRes, err := EvaluateSlop(ctx, task, patches, slopCfg, o.slopStore, labelMgr, nil)
	if err != nil {
		slog.Debug("Slop assessment skipped or errored", "review_id", task.ReviewID, "error", err)
	}

	// Discover custom `.scandrix/pre-merge-checks/` ONLY from protected BaseBranch (never attacker PR HeadSHA, P0-07).
	var checkDefs []gates.CustomCheckDefinition
	changedFiles := collectPatchPaths(patches)
	if adapter != nil && task.RepoNamespace != "" && strings.TrimSpace(task.BaseBranch) != "" {
		rawCheckFiles := make(map[string][]byte)
		for _, candidate := range []string{
			".scandrix/pre-merge-checks/policy.yaml",
			".scandrix/pre-merge-checks/policy.yml",
			".scandrix/pre-merge-checks/checks.md",
		} {
			if body, fErr := adapter.GetFileContent(ctx, task.RepoNamespace, task.BaseBranch, candidate); fErr == nil && len(body) > 0 {
				rawCheckFiles[candidate] = body
			}
		}
		if len(rawCheckFiles) > 0 {
			if parsed, pErr := gates.ParseCustomCheckFiles(rawCheckFiles); pErr == nil {
				checkDefs = parsed
			}
		}
	}
	var customResults []gates.CustomCheckResult
	if len(checkDefs) > 0 {
		gEng := gates.NewEngine(nil, nil)
		customResults, _ = gEng.EvaluateCustomChecks(ctx, checkDefs, gates.CustomCheckInput{
			WorkspaceID:   task.WorkspaceID,
			RepositoryID:  task.RepositoryID.String(),
			RepoNamespace: task.RepoNamespace,
			PullNumber:    task.PullNumber,
			HeadSHA:       task.HeadSHA,
			Provider:      task.Provider,
			PRTitle:       task.Title,
			ChangedFiles:  changedFiles,
			Findings:      allFindings,
		}, o.checkOverrideStore, nil, nil)
	}

	secInstructions := o.resolveSecurityRiskInstructions(ctx, task, patches)
	symIdx, callGraph := o.buildBlastRadiusGraphIndex(ctx, task, patches)
	var repoIDPtr *uuid.UUID
	if task.RepositoryID != uuid.Nil {
		rid := task.RepositoryID
		repoIDPtr = &rid
	}
	var revIDPtr *uuid.UUID
	if task.ReviewID != uuid.Nil {
		revID := task.ReviewID
		revIDPtr = &revID
	}
	archReport, blastGraph := archreview.Evaluate(archreview.AnalyzeInput{
		WorkspaceID:              task.WorkspaceID,
		ReviewID:                 revIDPtr,
		RepositoryID:             repoIDPtr,
		RepoNamespace:            task.RepoNamespace,
		PullNumber:               task.PullNumber,
		HeadSHA:                  task.HeadSHA,
		Patches:                  patches,
		Findings:                 filterNonAbstainedFindings(allFindings, synth.failed),
		SecurityRiskInstructions: secInstructions,
		SymbolIndex:              symIdx,
		CallGraph:                callGraph,
	})
	if o.secArchStore != nil && task.WorkspaceID != uuid.Nil {
		if archReport != nil {
			_, _ = o.secArchStore.SaveArchReview(ctx, *archReport)
		}
		if blastGraph != nil {
			_, _ = o.secArchStore.SaveBlastRadius(ctx, *blastGraph)
		}
	}

	autoApprovePolicy := ShouldAutoApproveCleanPRs(ctx, o.orgParamReader, task.WorkspaceID, settings)
	mrPolicy := MergeRiskPolicyConfig{
		Enabled:                  true,
		SecurityRiskInstructions: secInstructions,
		AutoApproveEnabled:       autoApprovePolicy,
		MaxAutoApproveRisk:       RiskLow,
	}
	var blastScorePtr *float64
	if blastGraph != nil {
		blastScorePtr = blastGraph.RiskScore
	}
	var extSecRisk RiskLevel
	if archReport != nil {
		extSecRisk = RiskLevel(archReport.MaxSecurityRisk)
	}
	mrInput := MergeRiskInput{
		WorkspaceID:              task.WorkspaceID,
		ReviewID:                 task.ReviewID,
		RepoNamespace:            task.RepoNamespace,
		PullNumber:               task.PullNumber,
		HeadSHA:                  task.HeadSHA,
		Author:                   task.Author,
		DryRun:                   settings.DryRunEnabled,
		AISynthesisFailed:        synth.failed,
		LowCoverage:              ev.LowCoverage,
		Patches:                  patches,
		ChangedFiles:             changedFiles,
		Findings:                 allFindings,
		CustomCheckResults:       customResults,
		BlastRadiusScore:         blastScorePtr,
		ExternalSecurityRisk:     extSecRisk,
		SecurityRiskInstructions: secInstructions,
		SandboxUnavailable:       ev.SandboxUnavailable || !ev.SandboxVerified,
		SlopAssessment:           slopRes,
	}
	riskRes, rErr := EvaluateMergeRisk(ctx, mrInput, mrPolicy, nil, o.riskApprovalStore)
	if rErr != nil {
		slog.Debug("Merge risk assessment warning", "review_id", task.ReviewID, "error", rErr)
		return slopRes, customResults, nil, nil, archReport
	}
	approvalRes, aErr := EvaluateAutoApproval5Gates(ctx, mrInput, mrPolicy, riskRes, o.riskApprovalStore)
	if aErr != nil {
		slog.Debug("5-gate auto approval evaluation warning", "review_id", task.ReviewID, "error", aErr)
	}
	_ = decision
	return slopRes, customResults, riskRes, approvalRes, archReport
}

func (o *Orchestrator) evaluateLinkedIssues(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	adapter platform.SCMAdapter,
) []issues.PRLinkedIssueAssessment {
	if o == nil || o.issueIntelStore == nil || task.WorkspaceID == uuid.Nil || task.RepositoryID == uuid.Nil || task.PullNumber <= 0 {
		return nil
	}
	sourceBranch := strings.TrimSpace(task.SourceBranch)
	prBody := task.PRBody
	if sourceBranch == "" && adapter != nil && task.RepoNamespace != "" {
		if prDet, err := adapter.FetchPullRequest(ctx, task.RepoNamespace, task.PullNumber); err == nil && prDet != nil {
			sourceBranch = strings.TrimSpace(prDet.SourceBranch)
		}
	}
	provider := strings.ToLower(strings.TrimSpace(string(task.Provider)))
	if provider == "" {
		provider = "github"
	}

	connsList, _ := o.issueIntelStore.ListTrackerConnections(ctx, task.WorkspaceID)
	conns := make(map[string]issues.IssueTrackerConnection, len(connsList))
	var allowlist []string
	for _, cn := range connsList {
		conns[cn.Provider] = cn
		allowlist = append(allowlist, cn.ProjectKeyAllowlist...)
	}

	links := issues.ExtractPRIssueLinks(provider, task.Title, sourceBranch, prBody, nil, allowlist)
	if len(links) == 0 {
		return nil
	}

	// Fail-closed: assume public repo unless explicitly marked private on the review task.
	isPublicRepo := true
	if task.IsPrivateRepo != nil && *task.IsPrivateRepo {
		isPublicRepo = false
	}
	visibility := "public"
	if !isPublicRepo {
		visibility = "private"
	}

	changedFiles := collectPatchPaths(patches)
	commitSHA := strings.TrimSpace(task.HeadSHA)
	if commitSHA == "" {
		commitSHA = "HEAD"
	}

	assessments := issues.AssessLinkedIssues(
		ctx, task.WorkspaceID, task.RepositoryID, task.PullNumber, commitSHA, isPublicRepo, conns, links,
		issues.DiffEvidence{
			ChangedFiles: changedFiles,
			CombinedDiff: task.RawDiff,
		},
		func(fCtx context.Context, link issues.ExtractedIssueLink) (*issues.ScopedIssuePayload, error) {
			idx, fErr := o.issueIntelStore.FindIndexedIssueByKey(fCtx, task.WorkspaceID, visibility, link.Key)
			if fErr != nil || idx == nil {
				return &issues.ScopedIssuePayload{
					Accessible:      false,
					InaccessibleMsg: "Linked issue not found in indexed tracker cache — sync or verify tracker permissions.",
				}, nil
			}
			return &issues.ScopedIssuePayload{
				IndexedIssueID: &idx.ID,
				Provider:       idx.Provider,
				Key:            idx.ExternalIssueKey,
				Title:          idx.Title,
				BodyText:       idx.BodyText,
				CustomFields:   idx.CustomFields,
				Accessible:     true,
			}, nil
		},
	)
	if len(assessments) > 0 {
		if sErr := o.issueIntelStore.SaveLinkedIssueAssessments(ctx, assessments); sErr != nil {
			slog.Debug("Linked issue assessment persistence warning", "review_id", task.ReviewID, "error", sErr)
		}
	}
	return assessments
}

func (o *Orchestrator) buildBlastRadiusGraphIndex(ctx context.Context, task ExecutionTask, patches []*diff.FilePatch) (*knowledge.SymbolIndex, *knowledge.CallGraph) {
	if len(patches) == 0 {
		return nil, nil
	}
	idx := knowledge.NewSymbolIndex()
	indexedCount := 0
	for _, p := range patches {
		if p == nil || p.IsBinary || p.IsDeleted {
			continue
		}
		path := strings.TrimSpace(p.NewPath)
		if path == "" || path == "/dev/null" {
			path = strings.TrimSpace(p.OldPath)
		}
		if path == "" {
			continue
		}
		var content string
		if task.SCMAdapter != nil && task.RepoNamespace != "" && task.HeadSHA != "" && indexedCount < 40 {
			if raw, err := task.SCMAdapter.GetFileContent(ctx, task.RepoNamespace, task.HeadSHA, path); err == nil && len(raw) > 0 {
				content = string(raw)
			}
		}
		if content == "" {
			var sb strings.Builder
			for _, hk := range p.Hunks {
				for _, ln := range hk.Lines {
					if ln.Type != diff.LineDeletion {
						sb.WriteString(ln.Content)
						sb.WriteByte('\n')
					}
				}
			}
			content = sb.String()
		}
		if strings.TrimSpace(content) != "" {
			idx.IndexFile(path, content)
			indexedCount++
		}
	}
	if indexedCount == 0 {
		return nil, nil
	}
	return idx, knowledge.BuildFromIndex(idx)
}

func (o *Orchestrator) resolveSecurityRiskInstructions(ctx context.Context, task ExecutionTask, _ []*diff.FilePatch) string {
	if o == nil {
		return ""
	}
	parser := configengine.NewInRepoConfigParser()
	adapter := o.platformAdapter
	if adapter == nil {
		adapter = task.SCMAdapter
	}
	// Security risk policy must load from BaseBranch ONLY so untrusted PRs cannot alter gating (P0-07).
	if adapter != nil && task.RepoNamespace != "" && strings.TrimSpace(task.BaseBranch) != "" {
		for _, cand := range []string{".scandrix.yaml", ".scandrix.yml", ".scandrix/config.yaml", ".scandrix/config.yml"} {
			if raw, err := adapter.GetFileContent(ctx, task.RepoNamespace, task.BaseBranch, cand); err == nil && len(raw) > 0 {
				if parsed, _, pErr := parser.ParseContent(cand, raw); pErr == nil && parsed != nil {
					if s := strings.TrimSpace(parsed.SecurityRiskInstructions); s != "" {
						return s
					}
					if parsed.Reviews != nil && strings.TrimSpace(parsed.Reviews.SecurityRiskInstructions) != "" {
						return strings.TrimSpace(parsed.Reviews.SecurityRiskInstructions)
					}
				}
				break
			}
		}
	}
	if o.orgParamReader == nil || task.WorkspaceID == uuid.Nil {
		return ""
	}
	param, err := o.orgParamReader.GetOrganizationParameter(ctx, task.WorkspaceID, "security_risk_instructions")
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		return ""
	}
	var direct string
	if json.Unmarshal(param.ConfigValue, &direct) == nil && strings.TrimSpace(direct) != "" {
		return strings.TrimSpace(direct)
	}
	var obj struct {
		Instructions             string `json:"instructions"`
		SecurityRiskInstructions string `json:"security_risk_instructions"`
	}
	if json.Unmarshal(param.ConfigValue, &obj) == nil {
		if strings.TrimSpace(obj.SecurityRiskInstructions) != "" {
			return strings.TrimSpace(obj.SecurityRiskInstructions)
		}
		return strings.TrimSpace(obj.Instructions)
	}
	return ""
}

func collectPatchPaths(patches []*diff.FilePatch) []string {
	var paths []string
	for _, p := range patches {
		if p == nil {
			continue
		}
		if t := strings.TrimSpace(p.NewPath); t != "" && t != "/dev/null" {
			paths = append(paths, t)
		} else if t := strings.TrimSpace(p.OldPath); t != "" && t != "/dev/null" {
			paths = append(paths, t)
		}
	}
	return paths
}

const maxLLMRelocationsPerReview = 5

func (o *Orchestrator) resolveFindingsForPublishing(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	findings []models.CodeFinding,
) []models.CodeFinding {
	if o == nil || len(findings) == 0 || len(patches) == 0 {
		return findings
	}
	var ask diff.RelocatePromptFunc
	if o.llmGateway != nil {
		req := llm.ReviewRequest{
			WorkspaceID:   task.WorkspaceID,
			RepoNamespace: task.RepoNamespace,
			PullTitle:     task.Title,
		}
		o.populateBYOKCredentials(ctx, task.WorkspaceID, &req)
		ask = func(callCtx context.Context, sys, usr string) (string, error) {
			text, _, _, err := o.llmGateway.RunSpecialistPrompt(callCtx, req, sys, usr)
			return text, err
		}
	}
	return resolveAndRelocateFindings(ctx, patches, findings, ask)
}

func resolveAndRelocateFindings(
	ctx context.Context,
	patches []*diff.FilePatch,
	findings []models.CodeFinding,
	ask diff.RelocatePromptFunc,
) []models.CodeFinding {
	if len(findings) == 0 || len(patches) == 0 {
		return findings
	}
	patchByPath, intervalsByFile := indexPatchesAndIntervals(patches)
	resolved := make([]models.CodeFinding, len(findings))
	copy(resolved, findings)

	llmBudget := maxLLMRelocationsPerReview
	for i := range resolved {
		f := resolved[i]
		if updated, _, ok := resolveFindingToHunk(patches, patchByPath, intervalsByFile, f); ok {
			resolved[i] = updated
			continue
		}
		if ask == nil || llmBudget <= 0 {
			continue
		}
		patch := patchByPath[f.FilePath]
		if patch == nil || len(patch.Hunks) == 0 {
			continue
		}
		llmBudget--
		existingCode := extractExistingCodeFromFinding(f)
		claim := strings.TrimSpace(f.Title + ": " + f.Description)
		if snippet, s, e, ok := diff.RelocateCommentWithModel(ctx, f.FilePath, patch, existingCode, claim, ask); ok {
			resolved[i].ExistingCode = snippet
			resolved[i].StartLine = s
			resolved[i].EndLine = e
		}
	}
	return resolved
}

func (o *Orchestrator) publishGitHubReviewAndChecks(
	ctx context.Context,
	owner, repoName string,
	task ExecutionTask,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
	synth aiSynthesisOutcome,
	decision ReviewOutcomeDecision,
	ev ReviewOutcomeEvidence,
	summaryText, summaryMarkdown string,
	conclusion platform.ReviewConclusion,
	initialCommentID int64,
	hasCriticalOrHigh bool,
	activeGitHubPub SCMPublisher,
	stickyPub StickyCommentPublisher,
	checkRunCompleted *bool,
	slopAssessment *SlopAssessment,
	customChecks []gates.CustomCheckResult,
	riskAssessment *MergeRiskAssessment,
	approvalState *PRApprovalState,
	archReport *archreview.ArchReviewReport,
	linkedIssuesMD string,
) {
	if stickyPub != nil {
		if o.walkthroughMgr != nil {
			bodyNoMarker := strings.TrimSpace(strings.TrimPrefix(summaryMarkdown, stickyProgressMarker))
			secWalkthrough := ""
			if archReport != nil && archReport.Stage1Triggered {
				secWalkthrough = archReport.WalkthroughMarkdown
			}
			wtSections := WalkthroughSections{
				SlopBanner:         renderNonBlockingSlopBanner(slopAssessment),
				RiskBadge:          RenderRiskAndApprovalBadge(riskAssessment, approvalState),
				SecurityArchReview: secWalkthrough,
				LinkedIssues:       linkedIssuesMD,
				PreMergeChecks:     gates.RenderCustomChecksMarkdown(customChecks),
				BudgetMaxBytes:     GitHubCommentMaxBytes,
			}
			if _, _, _, wErr := o.walkthroughMgr.PublishLivingWalkthrough(
				ctx, task, stickyPub, initialCommentID, stickyProgressMarker,
				[]string{bodyNoMarker}, "", wtSections,
			); wErr != nil {
				slog.Warn("Living walkthrough publish warning, falling back to plain sticky upsert", "review_id", task.ReviewID, "error", wErr)
				_ = o.upsertStickyComment(ctx, stickyPub, owner, repoName, task.PullNumber, initialCommentID, summaryMarkdown)
			}
		} else {
			_ = o.upsertStickyComment(ctx, stickyPub, owner, repoName, task.PullNumber, initialCommentID, summaryMarkdown)
		}
	}

	inlineComments := filterInlineCommentsToDiff(patches, allFindings)
	annotations := buildCheckRunAnnotationsForOutcome(allFindings, synth.failed)
	safeSummaryText := SanitizeMarkdownComment(summaryText)

	event := decision.GitHubEvent
	if event == "" {
		event = "COMMENT"
	}
	if hasCriticalOrHigh {
		event = "REQUEST_CHANGES"
	} else if synth.failed || len(inlineComments) > 0 || len(allFindings) > 0 {
		event = "COMMENT"
	}
	if strings.EqualFold(strings.TrimSpace(event), "APPROVE") && (autoApproveCleanPRsKillSwitch || ev.SandboxUnavailable || !ev.SandboxVerified) {
		event = "COMMENT"
	}

	// Keep shouldSubmitReview active on clean reviews too so GitHub's timeline records an
	// explicit COMMENT or opt-in APPROVE review alongside the Check Run.
	shouldSubmitReview := true
	if shouldSubmitReview {
		var reviewBody string
		if stickyPub != nil && len(inlineComments) == 0 && len(allFindings) == 0 && !synth.failed && !ev.LowCoverage && ev.SemanticRan {
			// Avoid posting a second full summary & walkthrough card on GitHub when the
			// sticky issue comment already holds the complete interactive breakdown.
			reviewBody = SanitizeMarkdownComment(FormatConciseCleanReviewBody(task, decision, ev))
		} else {
			reviewSummaryForEmail := strings.TrimSpace(synth.summary)
			if reviewSummaryForEmail == "" {
				reviewSummaryForEmail = summaryText
			}
			reviewErrForEmail := ""
			if synth.failed {
				reviewErrForEmail = summaryText
			}
			reviewDecision := decision
			reviewDecision.GitHubEvent = event
			reviewBody = SanitizeMarkdownComment(FormatPullRequestReviewBodyWithDecision(
				task, patches, reviewSummaryForEmail, synth.positives, allFindings, len(inlineComments), reviewDecision, ev, reviewErrForEmail, synth.behavior,
			))
		}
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
				Summary:     safeSummaryText,
				Annotations: annotations,
			},
		}
		if err := activeGitHubPub.UpdateCheckRun(ctx, owner, repoName, task.CheckRunID, updateReq); err != nil {
			slog.Warn("Failed updating SCM check run", "error", err)
		} else {
			*checkRunCompleted = true
		}
	}
}

func buildCheckRunAnnotations(allFindings []models.CodeFinding) []github.CheckRunAnnotation {
	return buildCheckRunAnnotationsForOutcome(allFindings, false)
}

func buildCheckRunAnnotationsForOutcome(allFindings []models.CodeFinding, synthFailed bool) []github.CheckRunAnnotation {
	var annotations []github.CheckRunAnnotation
	for _, f := range allFindings {
		if len(annotations) >= 50 {
			break
		}
		if synthFailed && noisefunnel.IsUnverifiedHeuristicFinding(f) {
			annotations = append(annotations, github.CheckRunAnnotation{
				Path:            f.FilePath,
				StartLine:       f.StartLine,
				EndLine:         f.EndLine,
				AnnotationLevel: "notice",
				Title:           llm.RedactSecrets(fmt.Sprintf("[Unverified Hint · %s] %s", cardSeverityLabel(f.Severity), f.Title)),
				Message:         llm.RedactSecrets(f.Description),
			})
			continue
		}
		level := "warning"
		if f.Severity == models.SeverityCritical || f.Severity == models.SeverityHigh {
			level = "failure"
		} else if f.Severity == models.SeverityInfo || f.Severity == models.SeverityLow {
			level = "notice"
		}
		annotations = append(annotations, github.CheckRunAnnotation{
			Path:            f.FilePath,
			StartLine:       f.StartLine,
			EndLine:         f.EndLine,
			AnnotationLevel: level,
			Title:           llm.RedactSecrets(fmt.Sprintf("[%s] %s", cardSeverityLabel(f.Severity), f.Title)),
			Message:         llm.RedactSecrets(f.Description),
		})
	}
	return annotations
}

func publishPlatformAdapterReview(
	ctx context.Context,
	adapter platform.SCMAdapter,
	task ExecutionTask,
	allFindings []models.CodeFinding,
	summaryMarkdown, summaryText string,
	conclusion platform.ReviewConclusion,
	commitStatusState platform.CommitStatusState,
) {
	inlineSpecs := make([]platform.InlineCommentSpec, 0, len(allFindings))
	for _, f := range allFindings {
		startLine, endLine := f.StartLine, f.EndLine
		if _, sStart, sEnd, sOK := extractCommittableSuggestion(f); sOK && sStart > 0 && sEnd >= sStart {
			startLine, endLine = sStart, sEnd
		}
		inlineSpecs = append(inlineSpecs, platform.InlineCommentSpec{
			FilePath:  f.FilePath,
			Line:      endLine,
			StartLine: startLine,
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

func (o *Orchestrator) attestReviewProvenance(ctx context.Context, task ExecutionTask, allFindings []models.CodeFinding, outcomeDecision ReviewOutcomeDecision) {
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

	criticalCount, highCount := countSevereFindings(filterNonAbstainedFindings(allFindings, outcomeDecision.ReviewStatus == "INCOMPLETE"))
	decision := outcomeDecision.ProvenanceDecision
	if decision == "" {
		decision = intoto.DecisionCommentOnly
		if criticalCount > 0 {
			decision = intoto.DecisionBlockedCritical
		} else if highCount > 0 {
			decision = intoto.DecisionChangesRequested
		}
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
		ConsensusScore:        nil,
		Unavailable:           []string{"consensus_score:no_defined_formula"},
		AttestedAt:            time.Now().UTC(),
		ReviewerAgentIdentity: "scandrix-orchestrator-v1",
	}

	if env, err := attestor.AttestAndSign(pred); err != nil {
		slog.Warn("Failed generating in-toto provenance attestation", "review_id", task.ReviewID, "error", err)
	} else {
		slog.Info("Successfully generated in-toto DSSE provenance attestation", "review_id", task.ReviewID, "payload_type", env.PayloadType)
		o.saveAttestation(ctx, task, intoto.PredicateTypeReview, decision, keyID, env, fmt.Sprintf("attestation-intoto-%s.json", task.ReviewID.String()))
	}

	if slsaEnv, err := attestor.AttestAndSignSLSA(pred, task.ReviewID, time.Now().UTC().Add(-1*time.Minute)); err != nil {
		slog.Warn("Failed generating SLSA provenance attestation", "review_id", task.ReviewID, "error", err)
	} else {
		slog.Info("Successfully generated SLSA v1.0 provenance attestation", "review_id", task.ReviewID, "payload_type", slsaEnv.PayloadType)
		o.saveAttestation(ctx, task, intoto.PredicateTypeSLSA, decision, keyID, slsaEnv, fmt.Sprintf("attestation-slsa-%s.json", task.ReviewID.String()))
	}
}

func (o *Orchestrator) saveAttestation(ctx context.Context, task ExecutionTask, predType string, decision intoto.ReviewDecision, keyID string, env *intoto.DSSEEnvelope, artifactName string) {
	if o.repo != nil {
		if err := o.repo.InsertReviewAttestation(ctx, intoto.AttestationRecord{
			WorkspaceID:   task.WorkspaceID,
			ReviewID:      task.ReviewID,
			PredicateType: predType,
			Decision:      decision,
			KeyID:         keyID,
			Envelope:      *env,
			CreatedAt:     time.Now().UTC(),
		}); err != nil {
			slog.Error("Failed persisting review provenance attestation",
				"workspace_id", task.WorkspaceID,
				"review_id", task.ReviewID,
				"predicate_type", predType,
				"error", err,
			)
		}
	}
	if o.artifactClient != nil {
		envJSON, err := json.Marshal(env)
		if err != nil {
			slog.Error("Failed marshaling review provenance attestation artifact",
				"review_id", task.ReviewID, "artifact", artifactName, "error", err)
			return
		}
		if _, err := o.artifactClient.UploadArtifact(ctx, "attestations", uuid.New().String(), artifactName, bytes.NewReader(envJSON)); err != nil {
			slog.Error("Failed uploading review provenance attestation artifact",
				"review_id", task.ReviewID, "artifact", artifactName, "error", err)
		}
	}
}

func filterNonAbstainedFindings(allFindings []models.CodeFinding, synthFailed bool) []models.CodeFinding {
	if !synthFailed || len(allFindings) == 0 {
		return allFindings
	}
	out := make([]models.CodeFinding, 0, len(allFindings))
	for _, f := range allFindings {
		if noisefunnel.IsUnverifiedHeuristicFinding(f) {
			continue
		}
		out = append(out, f)
	}
	return out
}

func countSevereFindings(allFindings []models.CodeFinding) (criticalCount, highCount int) {
	for _, f := range allFindings {
		if f.Severity == models.SeverityCritical {
			criticalCount++
		} else if f.Severity == models.SeverityHigh {
			highCount++
		}
	}
	return criticalCount, highCount
}

var (
	dangerousHTMLTagCloseRe = regexp.MustCompile(`(?is)<\s*/\s*(script|iframe|object|embed|svg|math|form|input|button|meta|link|style|base|picture|source)\s*>`)
	dangerousHTMLTagOpenRe  = regexp.MustCompile(`(?is)<\s*(/?)\s*(script|iframe|object|embed|svg|math|form|input|button|meta|link|style|base|picture|source)\b`)
	dangerousEventErrRe     = regexp.MustCompile(`(?is)\bonerror\s*=`)
	dangerousEventLoadRe    = regexp.MustCompile(`(?is)\bonload\s*=`)
	dangerousEventClickRe   = regexp.MustCompile(`(?is)\bonclick\s*=`)
	dangerousEventHoverRe   = regexp.MustCompile(`(?is)\bonmouseover\s*=`)
	dangerousEventToggleRe  = regexp.MustCompile(`(?is)\bontoggle\s*=`)
	dangerousEventAttrRe    = regexp.MustCompile(`(?is)\bon[a-z]+\s*=`)
	dangerousURISchemeRe    = regexp.MustCompile(`(?is)(?:j[\s\x00-\x1f]*a[\s\x00-\x1f]*v[\s\x00-\x1f]*a[\s\x00-\x1f]*s[\s\x00-\x1f]*c[\s\x00-\x1f]*r[\s\x00-\x1f]*i[\s\x00-\x1f]*p[\s\x00-\x1f]*t|v[\s\x00-\x1f]*b[\s\x00-\x1f]*s[\s\x00-\x1f]*c[\s\x00-\x1f]*r[\s\x00-\x1f]*i[\s\x00-\x1f]*p[\s\x00-\x1f]*t|data\s*:\s*text/html)\s*:`)
	mermaidDirectiveLineRe  = regexp.MustCompile(`(?im)^([ \t]*)(?:click|call)\b[^\n]*`)
	mermaidKeywordRe        = regexp.MustCompile(`(?i)\b(?:click|call)\b`)
	atMentionRe             = regexp.MustCompile(`(^|[^A-Za-z0-9_.\-` + "`" + `])@([A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?(?:/[A-Za-z0-9._-]+)?)`)
	closingIssueKeywordRe   = regexp.MustCompile(`(?i)\b(close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s*:?\s*((?:[A-Za-z0-9._-]+/[A-Za-z0-9._-]+)?#\d+|https?://[^\s)\]>]+/(?:issues|pull)/\d+)\b`)
	bareURLRe               = regexp.MustCompile(`(?i)(https?://[^\s<>\[\]()"` + "'" + `]+|//[A-Za-z0-9.-]+\.[A-Za-z]{2,}[^\s<>\[\]()"` + "'" + `]*)`)
	htmlAnchorTagRe         = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a>`)
	htmlHrefAttrRe          = regexp.MustCompile(`(?is)\bhref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
)

// SanitizeMarkdownComment neutralizes secrets, dangerous HTML tags, event handlers, scripts,
// untrusted external image beacons, unknown external links, bare @mentions, and issue-closing
// keywords across PR comments while preserving ScanDrix branding and backtick code examples.
func SanitizeMarkdownComment(input string) string {
	return SanitizeMarkdownCommentWithAllowedMentions(input)
}

// SanitizeMarkdownCommentWithAllowedMentions neutralizes secrets, dangerous HTML, image beacons,
// unknown external links, issue-closing keywords, and @mentions outside an explicit allowlist of
// verified GitHub/GitLab handles (used for greeting the authenticated discussion commenter).
func SanitizeMarkdownCommentWithAllowedMentions(input string, allowedMentions ...string) string {
	allowedSet := make(map[string]struct{}, len(allowedMentions))
	for _, h := range allowedMentions {
		clean := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(h)), "@")
		if clean != "" {
			allowedSet[clean] = struct{}{}
		}
	}
	sanitized := llm.RedactSecrets(input)
	sanitized = dangerousHTMLTagCloseRe.ReplaceAllString(sanitized, "&lt;/$1&gt;")
	sanitized = dangerousHTMLTagOpenRe.ReplaceAllString(sanitized, "&lt;$1$2")
	sanitized = dangerousEventErrRe.ReplaceAllString(sanitized, "data-blocked-err=")
	sanitized = dangerousEventLoadRe.ReplaceAllString(sanitized, "data-blocked-load=")
	sanitized = dangerousEventClickRe.ReplaceAllString(sanitized, "data-blocked-click=")
	sanitized = dangerousEventHoverRe.ReplaceAllString(sanitized, "data-blocked-hover=")
	sanitized = dangerousEventToggleRe.ReplaceAllString(sanitized, "data-blocked-toggle=")
	sanitized = dangerousEventAttrRe.ReplaceAllString(sanitized, "data-blocked-attr=")
	sanitized = dangerousURISchemeRe.ReplaceAllString(sanitized, "about:blank#blocked:")
	sanitized = sanitizeMarkdownImages(sanitized)
	sanitized = sanitizeHTMLImages(sanitized)
	sanitized = sanitizeHTMLAnchors(sanitized)
	sanitized = sanitizeProseOutsideCodeSpans(sanitized, allowedSet)
	sanitized = mermaidDirectiveLineRe.ReplaceAllStringFunc(sanitized, func(line string) string {
		return mermaidKeywordRe.ReplaceAllString(line, "noop")
	})
	return sanitized
}

func isAllowedCommentLinkURL(raw string) bool {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(cleaned, "<") && strings.HasSuffix(cleaned, ">") && len(cleaned) >= 2 {
		cleaned = strings.TrimSpace(cleaned[1 : len(cleaned)-1])
	}
	cleaned = strings.Trim(cleaned, `"'`)
	if cleaned == "" || strings.ContainsRune(cleaned, '\\') {
		return false
	}
	for i := 0; i < len(cleaned); i++ {
		if cleaned[i] < 0x20 {
			return false
		}
	}
	if strings.HasPrefix(cleaned, "#") {
		return true
	}
	if isAllowedCommentImageURL(cleaned) {
		return true
	}
	u, err := url.Parse(cleaned)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "app.scandrix.dev", "docs.scandrix.dev", "api.scandrix.dev", "cwe.mitre.org":
		return true
	}
	for _, extra := range strings.Split(os.Getenv("SCANDRIX_ALLOWED_LINK_HOSTS"), ",") {
		if h := strings.ToLower(strings.TrimSpace(extra)); h != "" && h == host {
			return true
		}
	}
	return false
}

func sanitizeHTMLAnchors(input string) string {
	return htmlAnchorTagRe.ReplaceAllStringFunc(input, func(full string) string {
		m := htmlAnchorTagRe.FindStringSubmatch(full)
		if len(m) != 3 {
			return "[external link removed]"
		}
		attrs, inner := m[1], m[2]
		hm := htmlHrefAttrRe.FindStringSubmatch(attrs)
		if len(hm) == 0 {
			return inner
		}
		href := hm[1]
		if href == "" {
			href = hm[2]
		}
		if href == "" {
			href = hm[3]
		}
		if isAllowedCommentLinkURL(href) {
			return full
		}
		cleanInner := strings.TrimSpace(inner)
		if cleanInner == "" || strings.Contains(strings.ToLower(cleanInner), "http") {
			return "[external link removed]"
		}
		return cleanInner + " [external link removed]"
	})
}

func sanitizeProseOutsideCodeSpans(input string, allowedMentions map[string]struct{}) string {
	var out strings.Builder
	out.Grow(len(input))
	i := 0
	for i < len(input) {
		// Preserve fenced ``` blocks verbatim (secrets already redacted upfront).
		if strings.HasPrefix(input[i:], "```") {
			if end := strings.Index(input[i+3:], "```"); end >= 0 {
				blockEnd := i + 3 + end + 3
				out.WriteString(input[i:blockEnd])
				i = blockEnd
				continue
			}
		}
		// Preserve single-line inline `...` code spans verbatim so `` `@scandrix review` `` works cleanly.
		if input[i] == '`' {
			nl := strings.IndexByte(input[i+1:], '\n')
			closeTick := strings.IndexByte(input[i+1:], '`')
			if closeTick >= 0 && (nl < 0 || closeTick < nl) {
				spanEnd := i + 1 + closeTick + 1
				out.WriteString(input[i:spanEnd])
				i = spanEnd
				continue
			}
		}
		// Collect chunk up to next backtick so regexes operate on prose only.
		nextTick := strings.IndexByte(input[i:], '`')
		chunkEnd := len(input)
		if nextTick == 0 {
			out.WriteByte('`')
			i++
			continue
		}
		if nextTick > 0 {
			chunkEnd = i + nextTick
		}
		out.WriteString(sanitizeMarkdownProseChunk(input[i:chunkEnd], allowedMentions))
		i = chunkEnd
	}
	return out.String()
}

func sanitizeMarkdownProseChunk(chunk string, allowedMentions map[string]struct{}) string {
	s := sanitizeMarkdownLinks(chunk)
	// Strip unknown bare URLs before keyword neutralization
	s = bareURLRe.ReplaceAllStringFunc(s, func(u string) string {
		trimmed := strings.TrimRight(u, ".,;:!?")
		suffix := u[len(trimmed):]
		if isAllowedCommentLinkURL(trimmed) {
			return u
		}
		return "[external link removed]" + suffix
	})
	s = closingIssueKeywordRe.ReplaceAllString(s, "[issue-ref] $2")
	s = atMentionRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := atMentionRe.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		if _, ok := allowedMentions[strings.ToLower(sub[2])]; ok {
			return match
		}
		return sub[1] + "[at]" + sub[2]
	})
	return s
}

func sanitizeMarkdownLinks(input string) string {
	if !strings.Contains(input, "[") {
		return input
	}
	var out strings.Builder
	out.Grow(len(input))
	i := 0
	for i < len(input) {
		rel := strings.IndexByte(input[i:], '[')
		if rel < 0 {
			out.WriteString(input[i:])
			break
		}
		start := i + rel
		out.WriteString(input[i:start])
		if start > 0 && input[start-1] == '!' {
			out.WriteByte('[')
			i = start + 1
			continue
		}

		// Scan label up to ']'
		j := start + 1
		labelEnd := -1
		for j < len(input) {
			if input[j] == '\\' && j+1 < len(input) {
				j += 2
				continue
			}
			if input[j] == ']' {
				labelEnd = j
				break
			}
			if input[j] == '\n' {
				break
			}
			j++
		}
		if labelEnd < 0 || labelEnd+1 >= len(input) {
			out.WriteByte('[')
			i = start + 1
			continue
		}
		label := input[start+1 : labelEnd]
		next := labelEnd + 1
		if input[next] == '(' {
			k := next + 1
			depth := 1
			inQuote := byte(0)
			targetEnd := -1
			for k < len(input) {
				ch := input[k]
				if ch == '\\' && k+1 < len(input) {
					k += 2
					continue
				}
				if inQuote != 0 {
					if ch == inQuote {
						inQuote = 0
					}
					k++
					continue
				}
				switch ch {
				case '"', '\'':
					inQuote = ch
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 {
						targetEnd = k
					}
				case '\n':
					k = len(input)
					continue
				}
				if targetEnd >= 0 {
					break
				}
				k++
			}
			if targetEnd >= 0 {
				linkURL := extractMarkdownImageURL(input[next+1 : targetEnd])
				if isAllowedCommentLinkURL(linkURL) {
					out.WriteString(input[start : targetEnd+1])
				} else if strings.TrimSpace(label) == "" || strings.Contains(strings.ToLower(label), "http") {
					out.WriteString("[external link removed]")
				} else {
					out.WriteString(strings.TrimSpace(label) + " [external link removed]")
				}
				i = targetEnd + 1
				continue
			}
		}
		out.WriteByte('[')
		i = start + 1
	}
	return out.String()
}

func isAllowedCommentImageURL(raw string) bool {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(cleaned, "<") && strings.HasSuffix(cleaned, ">") && len(cleaned) >= 2 {
		cleaned = strings.TrimSpace(cleaned[1 : len(cleaned)-1])
	}
	cleaned = strings.Trim(cleaned, `"'`)
	if cleaned == "" || strings.ContainsRune(cleaned, '\\') {
		return false
	}
	for i := 0; i < len(cleaned); i++ {
		if cleaned[i] < 0x20 {
			return false
		}
	}
	u, err := url.Parse(cleaned)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	if host == "scandrix.dev" || host == "www.scandrix.dev" || host == "cdn.scandrix.dev" {
		return true
	}
	if host == "img.shields.io" {
		if !strings.HasPrefix(u.Path, "/badge/") || strings.HasPrefix(u.Path, "/badge/dynamic/") {
			return false
		}
		lq := strings.ToLower(u.RawQuery)
		if strings.Contains(lq, "url=") || strings.Contains(lq, "http://") || strings.Contains(lq, "https://") || strings.Contains(lq, "//") {
			return false
		}
		return true
	}
	for _, extra := range strings.Split(os.Getenv("SCANDRIX_ALLOWED_IMAGE_HOSTS"), ",") {
		if h := strings.ToLower(strings.TrimSpace(extra)); h != "" && h == host {
			return true
		}
	}
	return false
}

func formatBlockedImagePlaceholder(alt string) string {
	cleanAlt := strings.NewReplacer("[", "", "]", "", "<", "", ">", "", "\r", " ", "\n", " ", "`", "").Replace(strings.TrimSpace(alt))
	if cleanAlt == "" || strings.Contains(strings.ToLower(cleanAlt), "http") || len(cleanAlt) > 64 {
		return "[external image removed]"
	}
	return "[external image removed: " + cleanAlt + "]"
}

func extractMarkdownImageURL(rawTarget string) string {
	s := strings.TrimSpace(rawTarget)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "<") {
		if end := strings.IndexByte(s[1:], '>'); end >= 0 {
			return s[1 : 1+end]
		}
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '"' || s[i] == '\'' {
			return s[:i]
		}
	}
	return s
}

func sanitizeMarkdownImages(input string) string {
	if !strings.Contains(input, "![") {
		return input
	}
	var out strings.Builder
	out.Grow(len(input))
	i := 0
	for i < len(input) {
		idx := strings.Index(input[i:], "![")
		if idx < 0 {
			out.WriteString(input[i:])
			break
		}
		start := i + idx
		out.WriteString(input[i:start])

		// Scan alt text up to matching ']'
		j := start + 2
		altEnd := -1
		for j < len(input) {
			if input[j] == '\\' && j+1 < len(input) {
				j += 2
				continue
			}
			if input[j] == ']' {
				altEnd = j
				break
			}
			if input[j] == '\n' {
				break
			}
			j++
		}
		if altEnd < 0 || altEnd+1 >= len(input) {
			out.WriteString("![")
			i = start + 2
			continue
		}
		alt := input[start+2 : altEnd]

		next := altEnd + 1
		// Skip optional space between ] and [ for reference images
		if input[next] == '(' {
			// Scan balanced parentheses up to closing ')'
			k := next + 1
			depth := 1
			inQuote := byte(0)
			targetEnd := -1
			for k < len(input) {
				ch := input[k]
				if ch == '\\' && k+1 < len(input) {
					k += 2
					continue
				}
				if inQuote != 0 {
					if ch == inQuote {
						inQuote = 0
					}
					k++
					continue
				}
				switch ch {
				case '"', '\'':
					inQuote = ch
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 {
						targetEnd = k
					}
				case '\n':
					k = len(input) // abort multi-line unclosed image
					continue
				}
				if targetEnd >= 0 {
					break
				}
				k++
			}
			if targetEnd >= 0 {
				rawTarget := input[next+1 : targetEnd]
				imgURL := extractMarkdownImageURL(rawTarget)
				if isAllowedCommentImageURL(imgURL) {
					out.WriteString(input[start : targetEnd+1])
				} else {
					out.WriteString(formatBlockedImagePlaceholder(alt))
				}
				i = targetEnd + 1
				continue
			}
		} else if input[next] == '[' {
			if refClose := strings.IndexByte(input[next+1:], ']'); refClose >= 0 {
				nl := strings.IndexByte(input[next+1:next+1+refClose], '\n')
				if nl < 0 {
					// Reference-style Markdown images can resolve arbitrary footer URLs; neutralize unconditionally.
					out.WriteString(formatBlockedImagePlaceholder(alt))
					i = next + 1 + refClose + 1
					continue
				}
			}
		}

		out.WriteString("![")
		i = start + 2
	}
	return out.String()
}

func sanitizeHTMLImages(input string) string {
	lower := strings.ToLower(input)
	if !strings.Contains(lower, "<img") {
		return input
	}
	var out strings.Builder
	out.Grow(len(input))
	i := 0
	for i < len(input) {
		rel := strings.Index(lower[i:], "<img")
		if rel < 0 {
			out.WriteString(input[i:])
			break
		}
		start := i + rel
		afterTag := start + 4
		if afterTag < len(input) {
			nextCh := input[afterTag]
			if nextCh != ' ' && nextCh != '\t' && nextCh != '\r' && nextCh != '\n' && nextCh != '/' && nextCh != '>' {
				out.WriteString(input[i:afterTag])
				i = afterTag
				continue
			}
		}
		out.WriteString(input[i:start])

		// Scan up to closing '>' outside quotes
		k := afterTag
		quote := byte(0)
		tagEnd := -1
		for k < len(input) {
			ch := input[k]
			if quote != 0 {
				if ch == quote {
					quote = 0
				}
				k++
				continue
			}
			if ch == '"' || ch == '\'' {
				quote = ch
				k++
				continue
			}
			if ch == '>' {
				tagEnd = k
				break
			}
			k++
		}
		if tagEnd < 0 {
			// Unclosed <img tag could span remainder; neutralize tag opener cleanly.
			out.WriteString("[external image removed]")
			i = afterTag
			continue
		}

		tagText := input[start : tagEnd+1]
		if htmlImgHasSafeSrc(tagText) {
			out.WriteString(tagText)
		} else {
			out.WriteString("[external image removed]")
		}
		i = tagEnd + 1
	}
	return out.String()
}

func htmlImgHasSafeSrc(tag string) bool {
	lower := strings.ToLower(tag)
	if strings.Contains(lower, "srcset") {
		return false
	}
	// Find src attribute cleanly outside identifier prefixes (e.g. data-src vs src)
	i := 4
	for i < len(lower) {
		for i < len(lower) && (lower[i] == ' ' || lower[i] == '\t' || lower[i] == '\r' || lower[i] == '\n' || lower[i] == '/') {
			i++
		}
		if i >= len(lower) || lower[i] == '>' {
			break
		}
		nameStart := i
		for i < len(lower) && lower[i] != '=' && lower[i] != ' ' && lower[i] != '\t' && lower[i] != '\r' && lower[i] != '\n' && lower[i] != '>' {
			i++
		}
		attrName := lower[nameStart:i]
		for i < len(lower) && (lower[i] == ' ' || lower[i] == '\t' || lower[i] == '\r' || lower[i] == '\n') {
			i++
		}
		var attrVal string
		if i < len(lower) && lower[i] == '=' {
			i++
			for i < len(lower) && (lower[i] == ' ' || lower[i] == '\t' || lower[i] == '\r' || lower[i] == '\n') {
				i++
			}
			if i < len(tag) && (tag[i] == '"' || tag[i] == '\'') {
				q := tag[i]
				i++
				valStart := i
				for i < len(tag) && tag[i] != q {
					i++
				}
				attrVal = tag[valStart:i]
				if i < len(tag) {
					i++
				}
			} else {
				valStart := i
				for i < len(tag) && tag[i] != ' ' && tag[i] != '\t' && tag[i] != '\r' && tag[i] != '\n' && tag[i] != '>' {
					i++
				}
				attrVal = tag[valStart:i]
			}
		}
		if attrName == "src" {
			return isAllowedCommentImageURL(attrVal)
		}
	}
	return false
}

func sanitizeMarkdownComment(input string) string {
	return SanitizeMarkdownComment(input)
}

func formatCommentBody(f models.CodeFinding) string {
	return SanitizeMarkdownComment(FormatRichInlineComment(f, false))
}
