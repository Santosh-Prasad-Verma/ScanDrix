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
	revieworchestrator "github.com/scandrix/backend/internal/review/orchestrator"
	"github.com/scandrix/backend/internal/review/orchestrator/specialists"
	"github.com/scandrix/backend/internal/review/suggestdiff"
	"github.com/scandrix/backend/pkg/crypto"
	"github.com/scandrix/backend/pkg/models"
)

const stickyProgressMarker = "<!-- scandrix-review-progress -->"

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
## ⏳ ScanDrix (Drixy) Review in Progress

ScanDrix has picked up pull request **#%d**%s and is running automated analysis:

- Parsing unified diff hunks and dependency call graphs
- Checking security, reliability, performance, and repository rules
- Preparing inline code suggestions and summary report

_This comment will update automatically once the review finishes._`, stickyProgressMarker, task.PullNumber, shaNote)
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

// filterInlineCommentsToDiff drops inline comments whose target line falls outside every modified
// hunk in the parsed diff, avoiding GitHub 422 "Line could not be resolved" errors.
func filterInlineCommentsToDiff(patches []*diff.FilePatch, findings []models.CodeFinding) []github.ReviewCommentPayload {
	if len(findings) == 0 {
		return nil
	}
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
			intervalsByFile[path] = diff.ExtractHunkLineBoundaries(p)
		}
	}

	var comments []github.ReviewCommentPayload
	for _, f := range findings {
		intervals, exists := intervalsByFile[f.FilePath]
		if !exists || len(intervals) == 0 {
			continue
		}
		targetEnd := f.EndLine
		if targetEnd <= 0 {
			targetEnd = f.StartLine
		}
		startLine := f.StartLine
		if startLine <= 0 {
			startLine = targetEnd
		}
		_, snappedEnd, ok := diff.SnapFindingCoordinates(startLine, targetEnd, intervals)
		if !ok || snappedEnd <= 0 {
			continue
		}
		comments = append(comments, github.ReviewCommentPayload{
			Path: f.FilePath,
			Line: snappedEnd,
			Side: "RIGHT",
			Body: formatCommentBody(f),
		})
	}
	return comments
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
		sb.WriteString("> ℹ️ **Notice:** PR diff size exceeded the 250KB context threshold; high blast-radius files were prioritized.\n\n")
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

func (o *Orchestrator) runMultiAgentSpecialistReview(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	llmReq llm.ReviewRequest,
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
			Filename:  path,
			OldFilename: p.OldPath,
			Additions: p.Additions,
			Deletions: p.Deletions,
			Changes:   p.Additions + p.Deletions,
			Patch:     patchBuf.String(),
			IsBinary:  p.IsBinary,
		})
	}

	opts := revieworchestrator.DefaultReviewOptions()
	if strings.EqualFold(os.Getenv("API_REVIEW_MODE"), "deep") {
		opts.ReviewMode = revieworchestrator.ReviewModeDeep
	}

	out, err := svc.Execute(ctx, revieworchestrator.ReviewAgentInput{
		PRNumber:       task.PullNumber,
		Title:          task.Title,
		RepositoryName: task.RepoNamespace,
		BaseSHA:        task.BaseSHA,
		HeadSHA:        task.HeadSHA,
		BaseBranch:     task.BaseBranch,
		AuthorUsername: task.Author,
		ChangedFiles:   changedFiles,
		ReviewOptions:  opts,
		WorkspaceID:    task.WorkspaceID,
		RepositoryID:   task.RepositoryID,
	})
	if err != nil {
		return nil, err
	}
	if len(out.AgentOutputs) == 0 && len(out.Failures) > 0 {
		return nil, fmt.Errorf("all specialist review agents failed: %s", out.Failures[0].Error)
	}

	executiveSummary := fmt.Sprintf("Specialist review completed across %d file(s)", len(changedFiles))
	if len(out.DeliberationMetadata.PersonasConsulted) > 0 {
		executiveSummary += fmt.Sprintf(" with personas `%s`", strings.Join(out.DeliberationMetadata.PersonasConsulted, "`, `"))
	}
	if len(out.Findings) == 0 {
		executiveSummary += "; no blocking security, correctness, or architectural issues remained after skeptical verification."
	} else {
		executiveSummary += fmt.Sprintf("; %d verified finding(s) surfaced (%d initial candidates filtered by skeptical arbiter).", len(out.Findings), out.DeliberationMetadata.FindingsRemovedByArbiter)
	}

	resp := &llm.ReviewResponse{
		Summary:       executiveSummary,
		ReviewVerdict: string(out.Verdict),
		Findings:      make([]llm.CandidateFindingJSON, 0, len(out.Findings)),
		Usage:         tokens.TokenUsage{OutputTokens: out.TotalTokensConsumed},
		Model:         llmReq.Model,
	}
	for _, f := range out.Findings {
		resp.Findings = append(resp.Findings, llm.CandidateFindingJSON{
			FilePath:      f.FilePath,
			StartLine:     f.StartLine,
			EndLine:       f.EndLine,
			Severity:      string(f.Severity),
			Category:      f.Category,
			Title:         f.Title,
			Description:   f.Description,
			Remediation:   f.Remediation,
			SuggestedDiff: f.SuggestedDiff,
			Confidence:    f.Confidence,
			Blocking:      f.Blocking,
		})
	}
	return resp, nil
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
			Fingerprint:   crypto.FingerprintSHA256(f.FilePath + ":" + f.Title + ":" + f.Category),
		})
	}
	return out
}
