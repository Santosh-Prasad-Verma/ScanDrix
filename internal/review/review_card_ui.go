package review

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/review/behavior"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/noisefunnel"
	"github.com/scandrix/backend/pkg/models"
)

func (o *Orchestrator) publishBotSkipNotice(ctx context.Context, task ExecutionTask, settings models.RepositoryReviewSettings) {
	if o == nil || settings.DryRunEnabled || task.RepoNamespace == "" || task.PullNumber <= 0 {
		return
	}
	if task.Provider != "" && task.Provider != models.ProviderGitHub {
		return
	}
	parts := strings.Split(task.RepoNamespace, "/")
	if len(parts) != 2 {
		return
	}
	activePub, stickyPub := o.resolveGitHubPublisher(ctx, task)
	if stickyPub == nil {
		return
	}
	_ = o.upsertStickyComment(ctx, stickyPub, parts[0], parts[1], task.PullNumber, 0, formatBotSkippedStickyComment(task))
	if task.CheckRunID > 0 && activePub != nil {
		now := time.Now().UTC()
		_ = activePub.UpdateCheckRun(ctx, parts[0], parts[1], task.CheckRunID, github.UpdateCheckRunRequest{
			Status:      "completed",
			Conclusion:  "neutral",
			CompletedAt: &now,
			Output: &github.CheckRunOutput{
				Title:   "ScanDrix Review: Skipped (Bot PR)",
				Summary: fmt.Sprintf("Skipped automated review for bot author `%s`. Comment `@scandrix review` on the PR to run a single on-demand review.", SanitizeMarkdownComment(task.Author)),
			},
		})
	}
}

func formatBotSkippedStickyComment(task ExecutionTask) string {
	authorDisplay := strings.TrimSpace(task.Author)
	if authorDisplay == "" {
		authorDisplay = "bot"
	}
	var sb strings.Builder
	sb.WriteString(stickyProgressMarker + "\n")
	sb.WriteString("<img src=\"https://www.scandrix.dev/drixy/drixy_hugging_knees_waiting.png\" alt=\"Drixy\" width=\"48\" align=\"right\" />\n\n")
	sb.WriteString("> [!NOTE]\n")
	sb.WriteString("> ### ⏭️ ScanDrix Review Skipped — Bot Author Detected\n>\n")
	sb.WriteString(fmt.Sprintf("> Pull request **#%d** was authored by automated account **`@%s`** and skipped automatically to save review credits.\n>\n", task.PullNumber, SanitizeMarkdownComment(authorDisplay)))
	sb.WriteString("> To run a single on-demand review anyway, comment **`@scandrix review`** or **`@drixy review`** on this PR.\n\n")
	sb.WriteString("<details>\n<summary>⚙️ Bot Filtering & Configuration</summary>\n\n")
	sb.WriteString("- **Why skipped:** Repository setting `IgnoreBots` excludes automated dependency and CI PRs unless explicitly requested.\n")
	sb.WriteString("- **Trigger single review:** Comment `@scandrix review` or `@drixy review`\n")
	sb.WriteString("- **Review bot PRs automatically:** Disable **Ignore Bots** in [Repository Settings](https://app.scandrix.dev/settings/git) inside ScanDrix.\n")
	sb.WriteString("\n</details>\n")
	return sb.String()
}

// FormatConciseApprovalReviewBody builds a lightweight GitHub Pull Request review
// body when the sticky issue comment already carries the full walkthrough & metrics.
func FormatConciseApprovalReviewBody(task ExecutionTask) string {
	var sb strings.Builder
	if marker := ReviewSHAMarker(task.HeadSHA); marker != "" {
		sb.WriteString(marker + "\n")
	}
	sb.WriteString("> ✅ **Drixy Approved** — Automated security, AST, and specialist checks passed with zero blocking findings. Full review details are in the summary comment above.")
	return sb.String()
}

// FormatConciseCleanReviewBody builds a lightweight GitHub Pull Request review body for clean
// or comment-only reviews when the sticky issue comment already carries the full summary card.
func FormatConciseCleanReviewBody(task ExecutionTask, decision ReviewOutcomeDecision, ev ReviewOutcomeEvidence) string {
	if !autoApproveCleanPRsKillSwitch && strings.EqualFold(decision.GitHubEvent, "APPROVE") && !ev.SandboxUnavailable && ev.SandboxVerified {
		return FormatConciseApprovalReviewBody(task)
	}
	var sb strings.Builder
	if marker := ReviewSHAMarker(task.HeadSHA); marker != "" {
		sb.WriteString(marker + "\n")
	}
	modelLabel := ev.ModelUsed
	if modelLabel == "" {
		modelLabel = "deterministic"
	}
	covLabel := fmt.Sprintf("%d/%d", ev.TouchedTargets, ev.TotalTargets)
	sb.WriteString(fmt.Sprintf(
		"> ℹ️ **Drixy Review: %s** — Submitted as `%s` (model: `%s`, diff coverage: `%s`). Full details are in the summary comment above.",
		SanitizeMarkdownComment(decision.VerdictLabel),
		decision.GitHubEvent,
		SanitizeMarkdownComment(modelLabel),
		covLabel,
	))
	return sb.String()
}

func formatScanDrixSummaryCommentWithPatches(
	task ExecutionTask,
	patches []*diff.FilePatch,
	summary string,
	positives []string,
	findings []models.CodeFinding,
	aiSynthesisFailed bool,
	aiErrorMsg string,
	diffTruncated bool,
) string {
	return formatScanDrixSummaryCommentWithBehavior(
		task, patches, summary, positives, findings, aiSynthesisFailed, aiErrorMsg, diffTruncated, nil,
	)
}

func formatScanDrixSummaryCommentWithBehavior(
	task ExecutionTask,
	patches []*diff.FilePatch,
	summary string,
	positives []string,
	findings []models.CodeFinding,
	aiSynthesisFailed bool,
	aiErrorMsg string,
	diffTruncated bool,
	behaviorAnalysis *behavior.BehaviorAnalysis,
) string {
	synth := aiSynthesisOutcome{
		failed:        aiSynthesisFailed,
		errorMsg:      aiErrorMsg,
		summary:       summary,
		positives:     positives,
		diffTruncated: diffTruncated,
		semanticRan:   !aiSynthesisFailed,
	}
	decision, ev := ResolveReviewOutcomeDecision(patches, findings, 0, synth, false)
	return formatScanDrixSummaryCommentWithDecision(
		task, patches, summary, positives, findings, aiSynthesisFailed, aiErrorMsg, diffTruncated, behaviorAnalysis, decision, ev,
	)
}

func formatScanDrixSummaryCommentWithDecision(
	task ExecutionTask,
	patches []*diff.FilePatch,
	summary string,
	positives []string,
	findings []models.CodeFinding,
	aiSynthesisFailed bool,
	aiErrorMsg string,
	diffTruncated bool,
	behaviorAnalysis *behavior.BehaviorAnalysis,
	decision ReviewOutcomeDecision,
	ev ReviewOutcomeEvidence,
) string {
	fileCount := len(patches)
	critical, high, medium, low := 0, 0, 0, 0
	for _, f := range findings {
		switch f.Severity {
		case models.SeverityCritical:
			critical++
		case models.SeverityHigh:
			high++
		case models.SeverityMedium:
			medium++
		default:
			low++
		}
	}

	alertKind := decision.AlertKind
	if alertKind == "" {
		alertKind = "NOTE"
	}
	verdictLabel := decision.VerdictLabel
	if verdictLabel == "" {
		verdictLabel = "Comments Only"
	}

	cleanSummary := SanitizeMarkdownComment(strings.TrimSpace(summary))
	if cleanSummary == "" {
		switch {
		case aiSynthesisFailed:
			cleanSummary = "Deep AI semantic synthesis did not complete cleanly; the review failed closed so no potentially unsafe change is auto-approved."
		case ev.LowCoverage:
			cleanSummary = fmt.Sprintf("Diff coverage was incomplete (%d/%d files inspected); formal approval was withheld so uninspected changes are not signed off.", ev.TouchedTargets, ev.TotalTargets)
		case fileCount > 0 && !ev.SemanticRan:
			cleanSummary = fmt.Sprintf("Only deterministic/AST checks ran across %d changed file(s); no semantic AI analysis executed, so formal approval was withheld.", fileCount)
		case len(findings) == 0:
			cleanSummary = fmt.Sprintf("ScanDrix analyzed %d changed file(s) across AST rules and specialist verification with no blocking issues detected.", fileCount)
		default:
			cleanSummary = fmt.Sprintf("ScanDrix analyzed %d changed file(s) and surfaced %d actionable finding(s).", fileCount, len(findings))
		}
	}

	mascotURL := "https://www.scandrix.dev/drixy/drixy_happy_celebrating.png"
	if aiSynthesisFailed || ev.LowCoverage || (fileCount > 0 && !ev.SemanticRan) {
		mascotURL = "https://www.scandrix.dev/drixy/drixy_shocked_alert.png"
	} else if len(findings) > 0 {
		mascotURL = "https://www.scandrix.dev/drixy/drixy_thinking_analyzing.png"
	}

	var sb strings.Builder
	sb.WriteString(stickyProgressMarker + "\n")
	sb.WriteString(fmt.Sprintf("<img src=\"%s\" alt=\"Drixy\" width=\"54\" align=\"right\" />\n\n", mascotURL))

	switch {
	case aiSynthesisFailed:
		sb.WriteString("## Code Review Could Not Complete ⚠️\n\n")
		sb.WriteString("The review failed before deep semantic synthesis could complete.\n\n")
		if errText := strings.TrimSpace(aiErrorMsg); errText != "" {
			sb.WriteString("**Reason:** " + SanitizeMarkdownComment(strings.ReplaceAll(errText, "\n", " ")) + "\n\n")
		}
		sb.WriteString("After fixing the issue, comment `@scandrix review` on this PR to re-run the review.\n\n")
	case len(findings) > 0:
		sb.WriteString("## Code Review Completed! 🔥\n\n")
		sb.WriteString("The code review was successfully completed based on your current configurations.\n\n")
		sb.WriteString(fmt.Sprintf(
			"**Verdict:** `%s` · **Files Reviewed:** `%d` · **Critical:** `%d` · **High:** `%d` · **Medium:** `%d` · **Low / Info:** `%d`\n\n",
			verdictLabel, fileCount, critical, high, medium, low,
		))
		sb.WriteString(fmt.Sprintf("> [!%s]\n", alertKind))
		for _, line := range strings.Split(cleanSummary, "\n") {
			sb.WriteString("> " + line + "\n")
		}
		sb.WriteString("\n")
	case ev.LowCoverage:
		sb.WriteString("## Code Review Incomplete: Low Diff Coverage ⚠️\n\n")
		sb.WriteString(fmt.Sprintf("**Verdict:** `%s` · **Diff Coverage:** `%d/%d` file(s)\n\n", verdictLabel, ev.TouchedTargets, ev.TotalTargets))
		sb.WriteString(fmt.Sprintf("> [!%s]\n", alertKind))
		for _, line := range strings.Split(cleanSummary, "\n") {
			sb.WriteString("> " + line + "\n")
		}
		sb.WriteString("\n")
	case fileCount > 0 && !ev.SemanticRan:
		sb.WriteString("## Static & AST Review Completed (AI Semantic Review Did Not Run) ℹ️\n\n")
		sb.WriteString(fmt.Sprintf("**Verdict:** `%s` · **Files Scanned:** `%d`\n\n", verdictLabel, fileCount))
		sb.WriteString(fmt.Sprintf("> [!%s]\n", alertKind))
		for _, line := range strings.Split(cleanSummary, "\n") {
			sb.WriteString("> " + line + "\n")
		}
		sb.WriteString("\n")
	case ev.SandboxUnavailable:
		sb.WriteString("## Unverified Review (Sandbox Unavailable) ⚠️\n\n")
		sb.WriteString(fmt.Sprintf("**Verdict:** `%s` · **Files Reviewed:** `%d`\n\n", verdictLabel, fileCount))
		sb.WriteString(fmt.Sprintf("> [!%s]\n", alertKind))
		for _, line := range strings.Split(cleanSummary, "\n") {
			sb.WriteString("> " + line + "\n")
		}
		sb.WriteString("\n")
	default:
		if !autoApproveCleanPRsKillSwitch && strings.EqualFold(decision.GitHubEvent, "APPROVE") && !ev.SandboxUnavailable && ev.SandboxVerified {
			sb.WriteString("# Drixy Review Complete — Approved 🎉\nNo issues were found that match your current review configurations.\n\nKeep up the excellent work! 🚀\n\n")
		} else {
			sb.WriteString("# Drixy Review Complete (Comment-Only)\nNo blocking issues were found across the analyzed changes (submitted as `COMMENT` per repository approval settings).\n\n")
		}
		sb.WriteString(fmt.Sprintf("**Verdict:** `%s` · **Files Reviewed:** `%d`\n\n", verdictLabel, fileCount))
		if strings.TrimSpace(summary) != "" {
			sb.WriteString(fmt.Sprintf("> [!%s]\n", alertKind))
			for _, line := range strings.Split(cleanSummary, "\n") {
				sb.WriteString("> " + line + "\n")
			}
			sb.WriteString("\n")
		}
	}

	if diffTruncated {
		sb.WriteString("> [!NOTE]\n> Diff size exceeded the 250KB context window; highest blast-radius files and security paths were prioritized.\n\n")
	}

	if aiSynthesisFailed && strings.TrimSpace(aiErrorMsg) != "" {
		sb.WriteString("> [!WARNING]\n> **Synthesis Diagnostics:**\n")
		for _, line := range strings.Split(SanitizeMarkdownComment(strings.TrimSpace(aiErrorMsg)), "\n") {
			if strings.TrimSpace(line) == "" {
				sb.WriteString(">\n")
			} else {
				sb.WriteString("> " + line + "\n")
			}
		}
		sb.WriteString("\n")
	}

	if len(findings) > 0 {
		inlineTier, collapsedTier := noisefunnel.PartitionForPrecisionTiers(findings, maxInlineReviewComments)
		sorted := make([]models.CodeFinding, len(inlineTier))
		copy(sorted, inlineTier)
		sort.SliceStable(sorted, func(i, j int) bool {
			return cardFindingSeverityRank(sorted[i].Severity) < cardFindingSeverityRank(sorted[j].Severity)
		})
		if len(sorted) > 0 {
			openAttr := ""
			if len(sorted) <= 8 {
				openAttr = " open"
			}
			sb.WriteString(fmt.Sprintf("<details%s>\n<summary>🔎 Verified Inline Findings (%d)</summary>\n\n", openAttr, len(sorted)))
			sb.WriteString("| Severity | Rule / Finding | Location |\n|---|---|---|\n")
			limit := len(sorted)
			if limit > 25 {
				limit = 25
			}
			for _, f := range sorted[:limit] {
				loc := fmt.Sprintf("`%s`", SanitizeMarkdownComment(f.FilePath))
				if f.StartLine > 0 {
					loc = fmt.Sprintf("`%s:%d`", SanitizeMarkdownComment(f.FilePath), f.StartLine)
				}
				title := strings.TrimSpace(f.Title)
				if title == "" {
					title = strings.TrimSpace(f.Category)
				}
				sb.WriteString(fmt.Sprintf("| **%s** | %s | %s |\n", strings.ToUpper(string(f.Severity)), SanitizeMarkdownComment(title), loc))
			}
			if len(sorted) > limit {
				sb.WriteString(fmt.Sprintf("\n_Showing top %d of %d findings._\n", limit, len(sorted)))
			}
			sb.WriteString("\n</details>\n\n")
		}
		if len(collapsedTier) > 0 {
			sb.WriteString(fmt.Sprintf("<details>\n<summary>📝 Additional Notes & Unverified Candidates (%d, non-blocking)</summary>\n\n", len(collapsedTier)))
			sb.WriteString("| Severity | Status | Note | Location |\n|---|---|---|---|\n")
			limit := len(collapsedTier)
			if limit > 25 {
				limit = 25
			}
			for _, f := range collapsedTier[:limit] {
				status := "low/info"
				if f.Evidence != nil && strings.EqualFold(strings.TrimSpace(f.Evidence.VerifierVerdict), "unverified") {
					status = "unverified"
				} else if f.Severity != models.SeverityLow && f.Severity != models.SeverityInfo {
					status = "overflow_cap"
				}
				loc := fmt.Sprintf("`%s`", SanitizeMarkdownComment(f.FilePath))
				if f.StartLine > 0 {
					loc = fmt.Sprintf("`%s:%d`", SanitizeMarkdownComment(f.FilePath), f.StartLine)
				}
				title := strings.TrimSpace(f.Title)
				if title == "" {
					title = strings.TrimSpace(f.Category)
				}
				sb.WriteString(fmt.Sprintf("| **%s** | `%s` | %s | %s |\n", strings.ToUpper(string(f.Severity)), status, SanitizeMarkdownComment(title), loc))
			}
			if len(collapsedTier) > limit {
				sb.WriteString(fmt.Sprintf("\n_Showing top %d of %d additional notes._\n", limit, len(collapsedTier)))
			}
			sb.WriteString("\n</details>\n\n")
		}
	}

	if section := behavior.FormatPRSection(behaviorAnalysis); section != "" {
		sb.WriteString(section)
		sb.WriteString("\n")
	}

	if len(patches) > 0 {
		sb.WriteString(RenderCollapsibleWalkthrough(patches))
		sb.WriteString("\n")
		sb.WriteString(RenderChangeSummaryAccordion(patches))
		sb.WriteString("\n")
	}

	if skippedMD := RenderSkippedFilesAccordion(task.SkippedFiles); skippedMD != "" {
		sb.WriteString(skippedMD)
		sb.WriteString("\n")
	}

	if len(positives) > 0 {
		sb.WriteString(fmt.Sprintf("<details>\n<summary>✨ Highlights & Verified Good Patterns (%d)</summary>\n\n", len(positives)))
		for _, p := range positives {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				sb.WriteString("- " + SanitizeMarkdownComment(trimmed) + "\n")
			}
		}
		sb.WriteString("\n</details>\n\n")
	}

	sb.WriteString(FormatReviewEvidenceSection(decision, ev))
	sb.WriteString("\n")

	// Exact Kodus configuration & usage guide accordion adapted for Drixy & ScanDrix
	sb.WriteString("<details>\n<summary>Drixy Guide: Usage and Configuration</summary>\n\n")
	sb.WriteString("<details>\n<summary>Interacting with Drixy</summary>\n\n")
	sb.WriteString("- **Request a Review:** Ask Drixy to review your PR manually by adding a comment with the `@scandrix review` (or `@drixy start-review`) command at the root of your PR.\n\n")
	sb.WriteString("- **Security or Targeted Commands:** Ask for security focus with `@scandrix security`, PR walkthrough with `@scandrix explain`, or fix suggestions with `@scandrix fix`.\n\n")
	sb.WriteString("- **Provide Feedback:** Help Drixy learn and improve by reacting to its comments with a 👍 for helpful suggestions or a 👎 if improvements are needed.\n\n")
	sb.WriteString("</details>\n\n")
	sb.WriteString("<details>\n<summary>Current ScanDrix Configuration</summary>\n\n")
	sb.WriteString("The following review checks are active for this repository:\n\n")
	sb.WriteString("| Options | Enabled |\n|---|---|\n")
	sb.WriteString("| **Security & Secrets** | ✅ |\n")
	sb.WriteString("| **Bug & Logic Detection** | ✅ |\n")
	sb.WriteString("| **Performance & Reliability** | ✅ |\n")
	sb.WriteString("| **AST Call-Graph Analysis** | ✅ |\n\n")
	sb.WriteString("**[Access your configuration settings here.](https://app.scandrix.dev/settings/code-review/global/general)**\n\n")
	sb.WriteString("</details>\n\n")
	sb.WriteString("</details>\n\n")

	reviewIDText := "pending"
	if task.ReviewID != uuid.Nil {
		reviewIDText = task.ReviewID.String()
	}
	shortSHA := strings.TrimSpace(task.HeadSHA)
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	if shortSHA != "" {
		sb.WriteString(fmt.Sprintf("<sub>Review ID: `%s` · Commit: `%s` · Powered by [ScanDrix](https://scandrix.dev)</sub>", reviewIDText, SanitizeMarkdownComment(shortSHA)))
	} else {
		sb.WriteString(fmt.Sprintf("<sub>Review ID: `%s` · Powered by [ScanDrix](https://scandrix.dev)</sub>", reviewIDText))
	}
	return sb.String()
}

// RenderStickySummaryCommentPreview renders the redesigned primary sticky PR summary
// comment through the exact production sanitization path for local preview tools.
func RenderStickySummaryCommentPreview(
	task ExecutionTask,
	patches []*diff.FilePatch,
	summary string,
	positives []string,
	findings []models.CodeFinding,
	aiSynthesisFailed bool,
	aiErrorMsg string,
	diffTruncated bool,
) string {
	return SanitizeMarkdownComment(
		formatScanDrixSummaryCommentWithPatches(task, patches, summary, positives, findings, aiSynthesisFailed, aiErrorMsg, diffTruncated),
	)
}

// RenderBotSkippedCommentPreview renders the bot-PR skip notice for local previews.
func RenderBotSkippedCommentPreview(task ExecutionTask) string {
	return SanitizeMarkdownComment(formatBotSkippedStickyComment(task))
}

// RenderInitialProgressCommentPreview renders the live in-progress comment for local previews.
func RenderInitialProgressCommentPreview(task ExecutionTask) string {
	return SanitizeMarkdownComment(formatInitialProgressComment(task))
}

func cardFindingSeverityRank(sev models.FindingSeverity) int {
	switch sev {
	case models.SeverityCritical:
		return 0
	case models.SeverityHigh:
		return 1
	case models.SeverityMedium:
		return 2
	case models.SeverityLow:
		return 3
	default:
		return 4
	}
}
