package review

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/tokens"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/noisefunnel"
	revieworchestrator "github.com/scandrix/backend/internal/review/orchestrator"
	"github.com/scandrix/backend/internal/review/orchestrator/specialists"
	"github.com/scandrix/backend/internal/review/suggestdiff"
	"github.com/scandrix/backend/pkg/crypto"
	"github.com/scandrix/backend/pkg/models"
)

const stickyProgressMarker = "<!-- scandrix-review-progress -->"

// maxInlineReviewComments bounds how many CRITICAL/HIGH/MEDIUM findings are posted
// as inline comments. Persisted findings and check-run annotations are not capped.
const maxInlineReviewComments = 5

// StickyCommentPublisher supports creating and editing top-level PR comments in-place
// so progress updates become the final summary without spamming the PR thread.
type StickyCommentPublisher interface {
	CreateIssueComment(ctx context.Context, owner, repo string, pullNumber int, body string) (int64, error)
	UpdateIssueComment(ctx context.Context, owner, repo string, commentID int64, body string) error
}

// StickyCommentFinder allows discovering an existing ScanDrix sticky PR comment so
// retries and re-runs edit in place instead of spamming duplicate top-level comments.
type StickyCommentFinder interface {
	FindStickyIssueCommentID(ctx context.Context, owner, repo string, pullNumber int, marker string) (int64, error)
}

// PRReviewLister fetches previously submitted PR reviews for SHA-level idempotency.
type PRReviewLister interface {
	ListPullRequestReviews(ctx context.Context, owner, repo string, pullNumber int) ([]github.PullReviewSummary, error)
}

// CheckRunCreator supports creating initial GitHub Check Runs when a manual review starts.
type CheckRunCreator interface {
	CreateCheckRun(ctx context.Context, owner, repo string, req github.CreateCheckRunRequest) (*github.CheckRunResponse, error)
}

func (o *Orchestrator) newGitHubClient(token string) *github.Client {
	if o.githubAPIBaseURL != "" || o.githubHTTPClient != nil {
		return github.NewClientWithBaseURL(o.githubAPIBaseURL, token, o.githubHTTPClient)
	}
	return github.NewClient(token)
}

// resolveGitHubPublisher resolves a workspace-scoped GitHub API client (via GitHub App
// installation token or decrypted OAuth token) before falling back to o.scmPublisher.
func (o *Orchestrator) resolveGitHubPublisher(ctx context.Context, task ExecutionTask) (SCMPublisher, StickyCommentPublisher) {
	if task.Provider == "" || task.Provider == models.ProviderGitHub {
		if tok := o.resolveSandboxAuthToken(ctx, task); tok != "" {
			cl := o.newGitHubClient(tok)
			return cl, cl
		}
	}
	if o.scmPublisher != nil {
		if sticky, ok := o.scmPublisher.(StickyCommentPublisher); ok {
			return o.scmPublisher, sticky
		}
		return o.scmPublisher, nil
	}
	return nil, nil
}

func formatInitialProgressComment(task ExecutionTask) string {
	shaNote := ""
	if task.HeadSHA != "" {
		shortSHA := task.HeadSHA
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}
		shaNote = fmt.Sprintf(" (`%s`)", shortSHA)
	}
	return fmt.Sprintf(`%s
<img src="https://www.scandrix.dev/drixy/drixy_scanning_pages.png" alt="Drixy" width="52" align="right" />

# PR Summary (Comment created by [Drixy](https://scandrix.dev) 🤖)

## Code Review Started! 🚀

✋ Hi, team! I'm already looking at the changed files%s for PR **#%d** and starting the review to ensure everything is in order. If you need more details, I'm here! [Drixy](https://scandrix.dev)

**Automatic Review**: Drixy reviews this PR automatically on every push.

_This comment will update automatically once the review finishes._`, stickyProgressMarker, shaNote, task.PullNumber)
}

func (o *Orchestrator) upsertStickyComment(ctx context.Context, sticky StickyCommentPublisher, owner, repoName string, prNumber int, existingID int64, body string) int64 {
	if sticky == nil || owner == "" || repoName == "" || prNumber <= 0 {
		return 0
	}
	if existingID > 0 {
		if err := sticky.UpdateIssueComment(ctx, owner, repoName, existingID, body); err == nil {
			return existingID
		} else {
			slog.Warn("Failed updating existing sticky PR comment, attempting lookup/recreate", "comment_id", existingID, "error", err)
		}
	}
	if finder, ok := sticky.(StickyCommentFinder); ok {
		if foundID, err := finder.FindStickyIssueCommentID(ctx, owner, repoName, prNumber, stickyProgressMarker); err == nil && foundID > 0 {
			if uErr := sticky.UpdateIssueComment(ctx, owner, repoName, foundID, body); uErr == nil {
				return foundID
			}
			slog.Warn("Failed updating discovered sticky PR comment", "comment_id", foundID, "error", err)
		}
	}
	id, err := sticky.CreateIssueComment(ctx, owner, repoName, prNumber, body)
	if err != nil {
		slog.Warn("Failed posting sticky PR comment", "owner", owner, "repo", repoName, "pr", prNumber, "error", err)
		return 0
	}
	return id
}

func (o *Orchestrator) postInitialStickyComment(ctx context.Context, sticky StickyCommentPublisher, owner, repoName string, prNumber int, task ExecutionTask) int64 {
	return o.upsertStickyComment(ctx, sticky, owner, repoName, prNumber, 0, formatInitialProgressComment(task))
}

func (o *Orchestrator) failEmptyDiffReview(ctx context.Context, task ExecutionTask, errMsg string) error {
	slog.Error("Failing closed on empty pull request diff", "review_id", task.ReviewID, "repo", task.RepoNamespace, "pr", task.PullNumber, "reason", errMsg)
	if o.repo != nil && task.ReviewID != uuid.Nil && task.WorkspaceID != uuid.Nil {
		_ = o.repo.UpdateReviewState(ctx, task.WorkspaceID, task.ReviewID, models.ReviewStateFailed, 0)
	}
	if o.streamHub != nil {
		o.streamHub.Broadcast(task.ReviewID, "review_failed", "FAILED", map[string]string{"error": errMsg})
	}
	if task.RepoNamespace != "" && task.PullNumber > 0 {
		parts := strings.Split(task.RepoNamespace, "/")
		if len(parts) == 2 {
			activePub, stickyPub := o.resolveGitHubPublisher(ctx, task)
			failBody := fmt.Sprintf("%s\n## ⚠️ ScanDrix Review Failed\n\nCould not analyze pull request **#%d**: %s", stickyProgressMarker, task.PullNumber, SanitizeMarkdownComment(errMsg))
			if stickyPub != nil {
				o.upsertStickyComment(ctx, stickyPub, parts[0], parts[1], task.PullNumber, 0, failBody)
			}
			if task.CheckRunID > 0 && activePub != nil {
				now := time.Now().UTC()
				_ = activePub.UpdateCheckRun(ctx, parts[0], parts[1], task.CheckRunID, github.UpdateCheckRunRequest{
					Status:      "completed",
					Conclusion:  "failure",
					CompletedAt: &now,
					Output: &github.CheckRunOutput{
						Title:   "ScanDrix Review: Failed",
						Summary: SanitizeMarkdownComment(errMsg),
					},
				})
			}
		}
	}
	return fmt.Errorf("%s", errMsg)
}

// filterInlineCommentsToDiff resolves and aligns findings to modified diff hunks (including
// snippet-based line lookup and unique cross-file relocation), dropping comments that still
// fall outside every modified hunk to avoid GitHub 422 "Line could not be resolved" errors.
func filterInlineCommentsToDiff(patches []*diff.FilePatch, findings []models.CodeFinding) []github.ReviewCommentPayload {
	if len(findings) == 0 {
		return nil
	}
	findings, _ = noisefunnel.PartitionForPrecisionTiers(findings, maxInlineReviewComments)
	patchByPath, intervalsByFile := indexPatchesAndIntervals(patches)

	var comments []github.ReviewCommentPayload
	for _, f := range findings {
		resolved, snappedEnd, ok := resolveFindingToHunk(patches, patchByPath, intervalsByFile, f)
		if !ok || snappedEnd <= 0 {
			continue
		}
		startLine := resolved.StartLine
		endLine := snappedEnd
		if _, sStart, sEnd, sOK := extractCommittableSuggestion(resolved); sOK && sStart > 0 && sEnd >= sStart {
			if adjStart, adjEnd, inHunk := snapRangeToIntervals(sStart, sEnd, intervalsByFile[resolved.FilePath]); inHunk {
				startLine = adjStart
				endLine = adjEnd
			}
		}
		comment := github.ReviewCommentPayload{
			Path: resolved.FilePath,
			Line: endLine,
			Side: "RIGHT",
			Body: formatCommentBody(resolved),
		}
		if startLine > 0 && startLine < endLine {
			comment.StartLine = startLine
			comment.StartSide = "RIGHT"
		}
		comments = append(comments, comment)
	}
	return comments
}

func indexPatchesAndIntervals(patches []*diff.FilePatch) (map[string]*diff.FilePatch, map[string][]diff.LineInterval) {
	patchByPath := make(map[string]*diff.FilePatch, len(patches))
	intervalsByFile := make(map[string][]diff.LineInterval, len(patches))
	for _, p := range patches {
		if p == nil {
			continue
		}
		path := p.NewPath
		if path == "" {
			path = p.OldPath
		}
		if path != "" {
			patchByPath[path] = p
			intervalsByFile[path] = diff.ExtractHunkLineBoundaries(p)
		}
		if p.OldPath != "" && p.OldPath != "/dev/null" {
			if _, exists := patchByPath[p.OldPath]; !exists {
				patchByPath[p.OldPath] = p
				intervalsByFile[p.OldPath] = diff.ExtractHunkLineBoundaries(p)
			}
		}
	}
	return patchByPath, intervalsByFile
}

func resolveFindingToHunk(
	patches []*diff.FilePatch,
	patchByPath map[string]*diff.FilePatch,
	intervalsByFile map[string][]diff.LineInterval,
	f models.CodeFinding,
) (models.CodeFinding, int, bool) {
	existingCode := extractExistingCodeFromFinding(f)
	patch := patchByPath[f.FilePath]
	intervals := intervalsByFile[f.FilePath]

	// When line numbers are present and already overlap a modified hunk, accept them directly.
	if f.StartLine > 0 || f.EndLine > 0 {
		if snappedStart, snappedEnd, ok := snapRangeToIntervals(f.StartLine, f.EndLine, intervals); ok {
			f.StartLine = snappedStart
			f.EndLine = snappedEnd
			return f, snappedEnd, true
		}
	}

	// Missing line numbers or drifted range: try verbatim snippet resolution on the target patch first.
	if existingCode != "" && patch != nil {
		if rs, re, ok := diff.ResolveCommentOnPatch(patch, existingCode); ok {
			if snappedStart, snappedEnd, snapped := snapRangeToIntervals(rs, re, intervals); snapped {
				f.StartLine = snappedStart
				f.EndLine = snappedEnd
				return f, snappedEnd, true
			}
		}
	}

	// Next try unique cross-file relocation when the snippet belongs to another changed file.
	if existingCode != "" {
		if newPath, rs, re, ok := diff.RelocateAcrossPatches(f.FilePath, existingCode, patches); ok {
			newIntervals := intervalsByFile[newPath]
			if snappedStart, snappedEnd, snapped := snapRangeToIntervals(rs, re, newIntervals); snapped {
				f.FilePath = newPath
				f.StartLine = snappedStart
				f.EndLine = snappedEnd
				return f, snappedEnd, true
			}
		}
	}

	// No coordinates and no snippet: never invent a location. The finding stays
	// in the stored set as advisory and is not posted inline.
	return f, 0, false
}

func snapRangeToIntervals(startLine, endLine int, intervals []diff.LineInterval) (int, int, bool) {
	if len(intervals) == 0 || (startLine <= 0 && endLine <= 0) {
		return 0, 0, false
	}
	if endLine <= 0 {
		endLine = startLine
	}
	if startLine <= 0 {
		startLine = endLine
	}
	return diff.SnapFindingCoordinates(startLine, endLine, intervals)
}

func extractExistingCodeFromFinding(f models.CodeFinding) string {
	if s := strings.TrimSpace(f.ExistingCode); s != "" {
		return s
	}
	sdiff := strings.TrimSpace(f.SuggestedDiff)
	if sdiff == "" {
		return ""
	}
	// Only extract deleted/context lines when SuggestedDiff is structured as a unified diff.
	hasDiffHeader := strings.Contains(sdiff, "@@") || strings.Contains(sdiff, "\n--- ") || strings.HasPrefix(sdiff, "--- ")
	if !hasDiffHeader {
		return ""
	}
	var lines []string
	for _, raw := range strings.Split(sdiff, "\n") {
		if strings.HasPrefix(raw, "--- ") || strings.HasPrefix(raw, "+++ ") || strings.HasPrefix(raw, "@@") {
			continue
		}
		if strings.HasPrefix(raw, "-") {
			lines = append(lines, strings.TrimPrefix(raw, "-"))
		} else if strings.HasPrefix(raw, " ") {
			lines = append(lines, strings.TrimPrefix(raw, " "))
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func formatScanDrixSummaryComment(
	task ExecutionTask,
	filesAnalyzed int,
	aiSummary string,
	positives []string,
	findings []models.CodeFinding,
	aiSynthesisFailed bool,
	aiErrorMsg string,
	diffTruncated bool,
) string {
	var crit, high, med, low, info int
	for _, f := range findings {
		switch f.Severity {
		case models.SeverityCritical:
			crit++
		case models.SeverityHigh:
			high++
		case models.SeverityMedium:
			med++
		case models.SeverityLow:
			low++
		default:
			info++
		}
	}

	headerBadge := "✅ Passed"
	if aiSynthesisFailed {
		headerBadge = "⚠️ Review Incomplete"
	} else if crit > 0 || high > 0 {
		headerBadge = "❌ Changes Requested"
	} else if len(findings) > 0 {
		headerBadge = "💬 Suggestions Posted"
	}

	var sb strings.Builder
	sb.WriteString(stickyProgressMarker + "\n")
	sb.WriteString(fmt.Sprintf("## 🔍 ScanDrix (Drixy) Code Review — %s\n\n", headerBadge))

	if aiSynthesisFailed {
		sb.WriteString(fmt.Sprintf("⚠️ **AI Review Incomplete:** %s\n\n", SanitizeMarkdownComment(aiErrorMsg)))
	} else if strings.TrimSpace(aiSummary) != "" {
		sb.WriteString("### Summary\n")
		sb.WriteString(SanitizeMarkdownComment(strings.TrimSpace(aiSummary)) + "\n\n")
	} else if len(findings) == 0 {
		sb.WriteString("No actionable issues or policy violations were detected in this pull request.\n\n")
	} else {
		sb.WriteString(fmt.Sprintf("ScanDrix analyzed **%d** file(s) and identified **%d** finding(s) for review.\n\n", filesAnalyzed, len(findings)))
	}

	sb.WriteString("| Metric | Count |\n| :--- | :---: |\n")
	sb.WriteString(fmt.Sprintf("| Files Analyzed | %d |\n", filesAnalyzed))
	sb.WriteString(fmt.Sprintf("| Critical | %d |\n", crit))
	sb.WriteString(fmt.Sprintf("| High | %d |\n", high))
	sb.WriteString(fmt.Sprintf("| Medium | %d |\n", med))
	sb.WriteString(fmt.Sprintf("| Low / Info | %d |\n\n", low+info))

	if len(positives) > 0 {
		sb.WriteString("### Positive Observations\n")
		for _, obs := range positives {
			trimmed := strings.TrimSpace(obs)
			if trimmed != "" {
				sb.WriteString("- " + SanitizeMarkdownComment(trimmed) + "\n")
			}
		}
		sb.WriteString("\n")
	}

	if len(findings) > 0 {
		sb.WriteString("### Findings Overview\n")
		sb.WriteString("| Severity | File | Line | Issue |\n| :--- | :--- | :---: | :--- |\n")
		maxRows := len(findings)
		if maxRows > 15 {
			maxRows = 15
		}
		for i := 0; i < maxRows; i++ {
			f := findings[i]
			line := f.EndLine
			if line <= 0 {
				line = f.StartLine
			}
			sb.WriteString(fmt.Sprintf("| **%s** | `%s` | %d | %s |\n",
				f.Severity,
				SanitizeMarkdownComment(f.FilePath),
				line,
				SanitizeMarkdownComment(strings.ReplaceAll(f.Title, "|", "\\|")),
			))
		}
		if len(findings) > maxRows {
			sb.WriteString(fmt.Sprintf("\n_...and %d additional finding(s) visible in the ScanDrix dashboard._\n", len(findings)-maxRows))
		}
		sb.WriteString("\n")
	}

	if diffTruncated {
		sb.WriteString("> ℹ️ **Notice:** PR diff size exceeded the active model context threshold; high blast-radius files were prioritized.\n\n")
	}

	sb.WriteString(fmt.Sprintf("_Review ID: `%s` • Trigger a re-scan anytime by commenting `@scandrix review`._", task.ReviewID.String()))
	return sb.String()
}

type gatewaySpecialistLLMClient struct {
	gateway     *llm.Gateway
	reqTemplate llm.ReviewRequest
}

func (c *gatewaySpecialistLLMClient) GenerateResponse(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	if c.gateway == nil {
		return "", fmt.Errorf("llm gateway is nil")
	}
	text, _, _, err := c.gateway.RunSpecialistPrompt(ctx, c.reqTemplate, systemPrompt, userPrompt)
	return text, err
}

func (c *gatewaySpecialistLLMClient) ExecuteShard(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	return c.GenerateResponse(ctx, systemPrompt, userPrompt)
}

func (o *Orchestrator) runMultiAgentSpecialistReview(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	llmReq llm.ReviewRequest,
	resolved resolvedReviewGuidance,
) (*llm.ReviewResponse, error) {
	if o.llmGateway == nil {
		return nil, fmt.Errorf("llm gateway is nil")
	}

	client := &gatewaySpecialistLLMClient{
		gateway:     o.llmGateway,
		reqTemplate: llmReq,
	}

	svc := revieworchestrator.NewReviewOrchestratorService(nil, nil, nil, revieworchestrator.ReviewOrchestratorConfig{
		MaxConcurrentAgents: 4,
		AgentTimeout:        3 * time.Minute,
		TotalReviewTimeout:  8 * time.Minute,
	})
	svc.RegisterSpecialist(specialists.NewGeneralistSpecialistAgent(client))
	svc.RegisterSpecialist(specialists.NewBugSpecialistAgent(client))
	svc.RegisterSpecialist(specialists.NewSecuritySpecialistAgent(client))
	svc.RegisterSpecialist(specialists.NewPerformanceSpecialistAgent(client))
	svc.RegisterSpecialist(specialists.NewArchitectureSpecialistAgent(client))
	svc.RegisterSpecialist(specialists.NewBusinessLogicSpecialistAgent(client))
	svc.RegisterSpecialist(specialists.NewDrixyRulesSpecialistAgent(client))

	changedFiles := make([]revieworchestrator.ChangedFile, 0, len(patches))
	for _, p := range patches {
		if p == nil {
			continue
		}
		path := p.NewPath
		if path == "" {
			path = p.OldPath
		}
		var patchBuf strings.Builder
		for _, h := range p.Hunks {
			headerLine := fmt.Sprintf("@@ -%d,%d +%d,%d @@", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
			if h.Header != "" {
				headerLine += " " + h.Header
			}
			patchBuf.WriteString(headerLine + "\n")
			for _, l := range h.Lines {
				prefix := " "
				if l.Type == diff.LineAddition {
					prefix = "+"
				} else if l.Type == diff.LineDeletion {
					prefix = "-"
				}
				patchBuf.WriteString(prefix + l.Content + "\n")
			}
		}
		changedFiles = append(changedFiles, revieworchestrator.ChangedFile{
			Filename:    path,
			OldFilename: p.OldPath,
			Additions:   p.Additions,
			Deletions:   p.Deletions,
			Changes:     p.Additions + p.Deletions,
			Patch:       patchBuf.String(),
			IsBinary:    p.IsBinary,
		})
	}

	opts := revieworchestrator.DefaultReviewOptions()
	if strings.EqualFold(os.Getenv("API_REVIEW_MODE"), "deep") {
		opts.ReviewMode = revieworchestrator.ReviewModeDeep
	}

	out, err := svc.Execute(ctx, revieworchestrator.ReviewAgentInput{
		PRNumber:        task.PullNumber,
		Title:           task.Title,
		RepositoryName:  task.RepoNamespace,
		BaseSHA:         task.BaseSHA,
		HeadSHA:         task.HeadSHA,
		BaseBranch:      task.BaseBranch,
		AuthorUsername:  task.Author,
		ChangedFiles:    changedFiles,
		ReviewOptions:   opts,
		DrixyRules:      resolved.SpecialistRules,
		ExternalContext: resolved.SkillsContext,
		WorkspaceID:     task.WorkspaceID,
		RepositoryID:    task.RepositoryID,
	})
	if err != nil {
		return nil, err
	}
	if len(out.AgentOutputs) == 0 && len(out.Failures) > 0 {
		return nil, fmt.Errorf("all specialist review agents failed: %s", out.Failures[0].Error)
	}
	if len(out.AgentOutputs) == 0 && len(changedFiles) > 0 {
		return nil, fmt.Errorf("specialist review skipped: no active specialist agents executed")
	}
	// A partial run that produced no findings is inconclusive, not clean:
	// failed or timed-out agents may have been exactly the ones that would
	// have caught the bug. Surface it as an error so the caller falls back
	// to full diff synthesis instead of approving on empty evidence.
	if len(out.Findings) == 0 && (len(out.Failures) > 0 || len(out.Incomplete) > 0) {
		return nil, fmt.Errorf("specialist review inconclusive: %d agent failure(s), %d incomplete agent(s), zero findings",
			len(out.Failures), len(out.Incomplete))
	}

	executiveSummary := fmt.Sprintf("Reviewed %d changed file(s)", len(changedFiles))
	if len(out.Findings) == 0 {
		executiveSummary += " — no blocking security, logic, or reliability issues found."
	} else {
		executiveSummary += fmt.Sprintf(" and surfaced %d verified finding(s).", len(out.Findings))
	}

	resp := &llm.ReviewResponse{
		Summary:       executiveSummary,
		ReviewVerdict: string(out.Verdict),
		Findings:      make([]llm.CandidateFindingJSON, 0, len(out.Findings)),
		Usage:         tokens.TokenUsage{OutputTokens: out.TotalTokensConsumed},
		Model:         llmReq.Model,
	}
	for _, f := range out.Findings {
		verVerdict := "unverified"
		if strings.EqualFold(f.ArbiterVerdict, "CONFIRMED") || strings.EqualFold(f.ArbiterVerdict, "ENHANCED") ||
			isVerifiedDeterministicAnalyzerAgent(f.AgentName) {
			verVerdict = "verified"
		}
		resp.Findings = append(resp.Findings, llm.CandidateFindingJSON{
			FilePath:        f.FilePath,
			StartLine:       f.StartLine,
			EndLine:         f.EndLine,
			Severity:        string(f.Severity),
			Category:        f.Category,
			Title:           f.Title,
			Description:     f.Description,
			Remediation:     f.Remediation,
			SuggestedDiff:   f.SuggestedDiff,
			ExistingCode:    f.ExistingCode,
			Confidence:      f.Confidence,
			Blocking:        f.Blocking,
			VerifierVerdict: verVerdict,
		})
	}
	return resp, nil
}

// isVerifiedDeterministicAnalyzerAgent returns true only for non-heuristic analyzer
// agents; heuristic regex/rule/semgrep/ast-grep streams stay unverified until confirmed.
func isVerifiedDeterministicAnalyzerAgent(agentName string) bool {
	name := strings.ToLower(strings.TrimSpace(agentName))
	if !strings.HasPrefix(name, "analyzer") {
		return false
	}
	for _, prefix := range []string{
		"analyzer:rule",
		"analyzer:t0",
		"analyzer:semgrep",
		"analyzer:ast-grep",
	} {
		if name == prefix || strings.HasPrefix(name, prefix+":") {
			return false
		}
	}
	return true
}

func candidateFindingsToModels(task ExecutionTask, candidates []llm.CandidateFindingJSON) []models.CodeFinding {
	out := make([]models.CodeFinding, 0, len(candidates))
	for _, f := range candidates {
		sev := models.SeverityMedium
		switch strings.ToUpper(f.Severity) {
		case "CRITICAL":
			sev = models.SeverityCritical
		case "HIGH":
			sev = models.SeverityHigh
		case "LOW":
			sev = models.SeverityLow
		case "INFO":
			sev = models.SeverityInfo
		}
		suggestedDiff := f.SuggestedDiff
		if suggestedDiff == "" && f.Remediation != "" {
			suggestedDiff = suggestdiff.RenderUnifiedDiff(f.Description, f.Remediation, f.FilePath)
		}
		verdict := strings.ToLower(strings.TrimSpace(f.VerifierVerdict))
		if verdict == "" {
			verdict = "unverified"
		}
		evidence := &models.FindingEvidence{
			RuleID:          f.RuleID,
			VerifierVerdict: verdict,
		}
		if score := confidenceFromCandidate(f); score != nil {
			evidence.Confidence = score
		} else {
			evidence.Unavailable = append(evidence.Unavailable, "confidence")
		}
		out = append(out, models.CodeFinding{
			ID:            uuid.New(),
			ReviewID:      task.ReviewID,
			WorkspaceID:   task.WorkspaceID,
			FilePath:      f.FilePath,
			StartLine:     f.StartLine,
			EndLine:       f.EndLine,
			Severity:      sev,
			Category:      f.Category,
			Title:         f.Title,
			Description:   f.Description,
			Remediation:   f.Remediation,
			SuggestedDiff: suggestedDiff,
			ExistingCode:  f.ExistingCode,
			Evidence:      evidence,
			Fingerprint:   crypto.FingerprintSHA256(f.FilePath + ":" + f.Title + ":" + f.Category),
		})
	}
	return out
}

// confidenceFromCandidate uses only the numeric confidence the model actually
// reported. A categorical label is not converted into an invented number.
func confidenceFromCandidate(f llm.CandidateFindingJSON) *float64 {
	if f.ConfidenceScore <= 0 || f.ConfidenceScore > 1 {
		return nil
	}
	score := f.ConfidenceScore
	return &score
}
