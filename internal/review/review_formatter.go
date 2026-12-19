package review

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/scandrix/backend/internal/review/behavior"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

const reviewSHAMarkerPrefix = "<!-- scandrix-review-sha:"

// ReviewSHAMarker embeds an idempotent per-commit marker inside PR reviews so
// duplicate webhook/queue deliveries never double-submit review emails for the same SHA.
func ReviewSHAMarker(headSHA string) string {
	sha := strings.TrimSpace(headSHA)
	if sha == "" {
		return ""
	}
	return reviewSHAMarkerPrefix + sha + " -->"
}

func severityBadgeLabel(sev models.FindingSeverity) string {
	switch sev {
	case models.SeverityCritical:
		return "🔴 Critical"
	case models.SeverityHigh:
		return "🟠 Major"
	case models.SeverityMedium:
		return "🟡 Moderate"
	case models.SeverityLow:
		return "🔵 Minor"
	case models.SeverityInfo:
		return "ℹ️ Info"
	default:
		return "🟡 Moderate"
	}
}

// extractCommittableSuggestion returns replacement code and optional tightened 1-based line
// bounds for a GitHub/GitLab committable ```suggestion``` block. Supports raw replacement snippets
// and single-hunk unified diffs; returns ok=false for multi-hunk diffs or unanchored additions.
func extractCommittableSuggestion(f models.CodeFinding) (replacement string, startLine int, endLine int, ok bool) {
	sdiff := strings.TrimSpace(f.SuggestedDiff)
	if sdiff == "" {
		return "", 0, 0, false
	}

	isUnified := strings.HasPrefix(sdiff, "@@") ||
		strings.Contains(sdiff, "\n@@") ||
		strings.HasPrefix(sdiff, "--- ") ||
		strings.HasPrefix(sdiff, "+++ ") ||
		strings.HasPrefix(sdiff, "-") ||
		strings.HasPrefix(sdiff, "+") ||
		strings.Contains(sdiff, "\n-") ||
		strings.Contains(sdiff, "\n+")
	if !isUnified {
		return sdiff, f.StartLine, f.EndLine, true
	}

	return parseSingleHunkUnifiedSuggestion(sdiff, f.StartLine, f.EndLine)
}

func parseSingleHunkUnifiedSuggestion(raw string, fallbackStart, fallbackEnd int) (string, int, int, bool) {
	type diffEntry struct {
		kind     byte
		text     string
		headLine int
	}

	rawLines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	hunkCount := 0
	curLine := 0
	inBody := false
	entries := make([]diffEntry, 0, len(rawLines))

	for _, line := range rawLines {
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, `\ No newline`) {
			continue
		}
		if strings.HasPrefix(line, "@@") {
			hunkCount++
			if hunkCount > 1 {
				return "", 0, 0, false
			}
			inBody = true
			if parsed := parseHunkOldStart(line); parsed > 0 {
				curLine = parsed
			}
			continue
		}
		if !inBody && (strings.HasPrefix(line, "-") || strings.HasPrefix(line, "+") || strings.HasPrefix(line, " ")) {
			inBody = true
			if curLine == 0 && fallbackStart > 0 {
				curLine = fallbackStart
			}
		}
		if !inBody {
			continue
		}
		if line == "" {
			entries = append(entries, diffEntry{kind: ' ', text: "", headLine: curLine})
			if curLine > 0 {
				curLine++
			}
			continue
		}
		prefix := line[0]
		if prefix != ' ' && prefix != '-' && prefix != '+' {
			return "", 0, 0, false
		}
		entries = append(entries, diffEntry{kind: prefix, text: line[1:], headLine: curLine})
		if prefix != '+' && curLine > 0 {
			curLine++
		}
	}

	firstChange, lastChange := -1, -1
	hasMinus := false
	for i, e := range entries {
		if e.kind == '-' || e.kind == '+' {
			if firstChange < 0 {
				firstChange = i
			}
			lastChange = i
			if e.kind == '-' {
				hasMinus = true
			}
		}
	}
	if firstChange < 0 {
		return "", 0, 0, false
	}

	// For pure insertions, anchor onto the immediately preceding context line so
	// GitHub's ```suggestion``` block replaces that line with context + new lines.
	if !hasMinus {
		if firstChange > 0 && entries[firstChange-1].kind == ' ' {
			firstChange--
		} else {
			return "", 0, 0, false
		}
	}

	origStart, origEnd := 0, 0
	replacement := make([]string, 0, lastChange-firstChange+1)
	for _, e := range entries[firstChange : lastChange+1] {
		if e.kind != '+' && e.headLine > 0 {
			if origStart == 0 {
				origStart = e.headLine
			}
			origEnd = e.headLine
		}
		if e.kind != '-' {
			replacement = append(replacement, e.text)
		}
	}
	if len(replacement) == 0 {
		return "", 0, 0, false
	}
	if origStart == 0 {
		origStart = fallbackStart
		origEnd = fallbackEnd
		if origEnd < origStart {
			origEnd = origStart
		}
	}
	return strings.Join(replacement, "\n"), origStart, origEnd, true
}

func parseHunkOldStart(header string) int {
	idx := strings.Index(header, "-")
	if idx < 0 {
		return 0
	}
	rest := header[idx+1:]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// FormatRichInlineComment renders a clean, structured, actionable inline PR comment
// with native one-click committable ```suggestion``` blocks when applicable.
func FormatRichInlineComment(f models.CodeFinding, includeAgentPrompt bool) string {
	f = ShapeFindingForComment(f)
	var sb strings.Builder

	title := strings.TrimSpace(f.Title)
	if title == "" {
		title = "Issue detected in changed code"
	}
	category := strings.TrimSpace(f.Category)
	if category == "" {
		sb.WriteString(fmt.Sprintf("**%s** — **%s**\n\n", severityBadgeLabel(f.Severity), title))
	} else {
		sb.WriteString(fmt.Sprintf("**%s · `%s`** — **%s**\n\n", severityBadgeLabel(f.Severity), category, title))
	}

	if desc := strings.TrimSpace(f.Description); desc != "" {
		sb.WriteString(desc + "\n\n")
	}

	isSimpleFix, _ := CheckFixSimplicity(f)
	suggestionCode, _, _, canSuggest := extractCommittableSuggestion(f)
	if !isSimpleFix {
		canSuggest = false
	}
	if rem := strings.TrimSpace(f.Remediation); rem != "" && !canSuggest {
		sb.WriteString(fmt.Sprintf("**Fix:** %s\n\n", rem))
	} else if rem != "" && canSuggest {
		sb.WriteString(fmt.Sprintf("**Why / Fix:** %s\n\n", rem))
	}

	if canSuggest {
		sb.WriteString("```suggestion\n")
		sb.WriteString(suggestionCode)
		sb.WriteString("\n```\n\n")
	} else if sdiff := strings.TrimSpace(f.SuggestedDiff); sdiff != "" {
		sb.WriteString("<details>\n<summary>Suggested diff</summary>\n\n````diff\n")
		sb.WriteString(sdiff)
		sb.WriteString("\n````\n\n</details>\n\n")
	}

	if includeAgentPrompt {
		sb.WriteString("<details>\n<summary>Prompt for LLM</summary>\n\n````text\n")
		if f.FilePath != "" && f.StartLine > 0 {
			if f.EndLine > f.StartLine {
				sb.WriteString(fmt.Sprintf("File %s, lines %d-%d:\n\n", f.FilePath, f.StartLine, f.EndLine))
			} else {
				sb.WriteString(fmt.Sprintf("File %s, line %d:\n\n", f.FilePath, f.StartLine))
			}
		}
		sb.WriteString(title + "\n")
		if desc := strings.TrimSpace(f.Description); desc != "" {
			sb.WriteString(desc + "\n")
		}
		if rem := strings.TrimSpace(f.Remediation); rem != "" {
			sb.WriteString("\nFix: " + rem + "\n")
		}
		if sdiff := strings.TrimSpace(f.SuggestedDiff); sdiff != "" {
			sb.WriteString("\nSuggested code:\n\n" + sdiff + "\n")
		}
		sb.WriteString("````\n\n</details>\n\n")
	}

	sb.WriteString("<sub>Reply with `@drixy` to discuss · React 👍/👎 to tune future reviews</sub>")

	return strings.TrimSpace(sb.String())
}

// FormatPullRequestReviewBody builds the formal Pull Request Review event body
// aligned with Kodus's crisp Request-Changes / Approval / Incomplete digests
// branded for ScanDrix & Drixy while keeping PR email alerts directly actionable.
func FormatPullRequestReviewBody(
	task ExecutionTask,
	patches []*diff.FilePatch,
	summaryText string,
	positives []string,
	findings []models.CodeFinding,
	inlineAnchoredCount int,
	reviewEvent string,
	reviewErrorSummary string,
) string {
	return FormatPullRequestReviewBodyWithBehavior(
		task, patches, summaryText, positives, findings, inlineAnchoredCount, reviewEvent, reviewErrorSummary, nil,
	)
}

// FormatPullRequestReviewBodyWithBehavior renders the PR review body including a dedicated
// Runtime Behavior & Caller Impact section separated from defect findings.
func FormatPullRequestReviewBodyWithBehavior(
	task ExecutionTask,
	patches []*diff.FilePatch,
	summaryText string,
	positives []string,
	findings []models.CodeFinding,
	inlineAnchoredCount int,
	reviewEvent string,
	reviewErrorSummary string,
	behaviorAnalysis *behavior.BehaviorAnalysis,
) string {
	synth := aiSynthesisOutcome{
		failed:      strings.TrimSpace(reviewErrorSummary) != "",
		errorMsg:    reviewErrorSummary,
		summary:     summaryText,
		positives:   positives,
		semanticRan: strings.TrimSpace(reviewErrorSummary) == "",
	}
	decision, ev := ResolveReviewOutcomeDecision(patches, findings, inlineAnchoredCount, synth, false)
	if strings.EqualFold(strings.TrimSpace(reviewEvent), "REQUEST_CHANGES") {
		decision.GitHubEvent = "REQUEST_CHANGES"
	} else if strings.EqualFold(strings.TrimSpace(reviewEvent), "COMMENT") || strings.EqualFold(strings.TrimSpace(reviewEvent), "APPROVE") {
		decision.GitHubEvent = "COMMENT"
	}
	return FormatPullRequestReviewBodyWithDecision(
		task, patches, summaryText, positives, findings, inlineAnchoredCount, decision, ev, reviewErrorSummary, behaviorAnalysis,
	)
}

// FormatPullRequestReviewBodyWithDecision renders the PR review body using computed verdict
// decision and execution evidence alongside dedicated Runtime Behavior & Caller Impact analysis.
func FormatPullRequestReviewBodyWithDecision(
	task ExecutionTask,
	patches []*diff.FilePatch,
	summaryText string,
	positives []string,
	findings []models.CodeFinding,
	inlineAnchoredCount int,
	decision ReviewOutcomeDecision,
	ev ReviewOutcomeEvidence,
	reviewErrorSummary string,
	behaviorAnalysis *behavior.BehaviorAnalysis,
) string {
	var sb strings.Builder
	reviewEvent := decision.GitHubEvent
	if marker := ReviewSHAMarker(task.HeadSHA); marker != "" {
		sb.WriteString(marker + "\n")
	}

	isRequestChanges := strings.EqualFold(strings.TrimSpace(reviewEvent), "REQUEST_CHANGES")
	switch {
	case strings.TrimSpace(reviewErrorSummary) != "":
		sb.WriteString("## Code Review Could Not Complete ⚠️\n\n")
		sb.WriteString(strings.TrimSpace(reviewErrorSummary) + "\n\n")
	case isRequestChanges:
		sb.WriteString("## Changes requested\n\n")
	case ev.LowCoverage:
		sb.WriteString("## Code Review Incomplete: Low Diff Coverage ⚠️\n\n")
	case len(patches) > 0 && !ev.SemanticRan && len(findings) == 0:
		sb.WriteString("## Static & AST Review Completed (AI Semantic Review Did Not Run) ℹ️\n\n")
	case ev.SandboxUnavailable:
		sb.WriteString("## Unverified Review (Sandbox Unavailable) ⚠️\n\n")
	case strings.EqualFold(strings.TrimSpace(reviewEvent), "APPROVE") && !autoApproveCleanPRsKillSwitch:
		sb.WriteString("# Drixy Review Complete — Approved 🎉\nNo issues were found that match your current review configurations.\n\n")
	case len(findings) > 0:
		sb.WriteString(fmt.Sprintf("## Code Review Completed — %d Finding(s)\n\n", len(findings)))
	default:
		sb.WriteString("# Drixy Review Complete (Comment-Only)\nNo blocking issues were found across the analyzed changes (submitted as `COMMENT` per repository approval policy).\n\n")
	}

	if s := strings.TrimSpace(summaryText); s != "" && !isRequestChanges {
		sb.WriteString(s + "\n\n")
	}

	if len(findings) > 0 {
		var critCnt, highCnt, medCnt, lowCnt int
		for _, f := range findings {
			switch f.Severity {
			case models.SeverityCritical:
				critCnt++
			case models.SeverityHigh:
				highCnt++
			case models.SeverityMedium:
				medCnt++
			default:
				lowCnt++
			}
		}
		sb.WriteString(fmt.Sprintf("**Summary:** 🔴 %d Critical · 🟠 %d Major · 🟡 %d Moderate · 🔵 %d Minor\n\n", critCnt, highCnt, medCnt, lowCnt))

		maxListed := len(findings)
		if maxListed > 10 {
			maxListed = 10
		}
		sb.WriteString("| Severity | Finding | Location | Recommended Fix |\n")
		sb.WriteString("| :--- | :--- | :--- | :--- |\n")
		for _, f := range findings[:maxListed] {
			lineRef := fmt.Sprintf("`%s`", sanitizeTableCell(f.FilePath))
			if f.StartLine > 0 {
				if f.EndLine > f.StartLine {
					lineRef = fmt.Sprintf("`%s:%d-%d`", sanitizeTableCell(f.FilePath), f.StartLine, f.EndLine)
				} else {
					lineRef = fmt.Sprintf("`%s:%d`", sanitizeTableCell(f.FilePath), f.StartLine)
				}
			}
			rem := strings.TrimSpace(f.Remediation)
			if rem == "" {
				rem = strings.TrimSpace(f.Description)
			}
			sb.WriteString(fmt.Sprintf("| %s | **%s** | %s | %s |\n",
				severityBadgeLabel(f.Severity),
				sanitizeTableCell(f.Title),
				lineRef,
				sanitizeTableCell(rem),
			))
		}
		if len(findings) > maxListed {
			sb.WriteString(fmt.Sprintf("\n*(Showing top %d of %d findings. See inline review comments for the rest.)*\n", maxListed, len(findings)))
		}
		sb.WriteString("\n")
		if isRequestChanges {
			sb.WriteString("Drixy takes this request back once the findings above are resolved.\n\n")
		}
	}

	if section := behavior.FormatPRSection(behaviorAnalysis); section != "" {
		sb.WriteString(section)
		sb.WriteString("\n")
	}

	if len(positives) > 0 && !isRequestChanges {
		sb.WriteString("**Also reviewed**\n\n")
		limit := len(positives)
		if limit > 3 {
			limit = 3
		}
		for _, positive := range positives[:limit] {
			sb.WriteString("- " + positive + "\n")
		}
		if len(positives) > limit {
			sb.WriteString(fmt.Sprintf("- %d more review highlight(s)\n", len(positives)-limit))
		}
		sb.WriteString("\n")
	}

	if len(patches) > 0 {
		sb.WriteString(fmt.Sprintf("Reviewed %d changed file(s).\n\n", len(patches)))
	}

	sb.WriteString("---\n")
	sb.WriteString(fmt.Sprintf("_Review ID: `%s` • Trigger a re-scan anytime by commenting `@scandrix review`._", task.ReviewID.String()))
	return sb.String()
}

// RenderCollapsibleWalkthrough renders Kodus's Changed Files accordion with File, Status,
// Additions, Deletions, and Total Changes columns inside a single collapsible <details> block.
func RenderCollapsibleWalkthrough(patches []*diff.FilePatch) string {
	if len(patches) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("<details>\n<summary>📂 Changed Files (%d)</summary>\n\n", len(patches)))
	sb.WriteString("| File | Status | ➕ Additions | ➖ Deletions | 🔄 Changes |\n")
	sb.WriteString("| :--- | :--- | :---: | :---: | :---: |\n")
	limit := len(patches)
	if limit > 30 {
		limit = 30
	}
	for _, p := range patches[:limit] {
		name := p.NewPath
		status := "modified"
		if p.OldPath == "" || p.OldPath == "/dev/null" {
			status = "added"
		} else if name == "" || name == "/dev/null" {
			name = p.OldPath
			status = "deleted"
		}
		changes := p.Additions + p.Deletions
		sb.WriteString(fmt.Sprintf("| `%s` | %s | %d | %d | %d |\n", name, status, p.Additions, p.Deletions, changes))
	}
	if len(patches) > limit {
		sb.WriteString(fmt.Sprintf("| *...and %d more file(s)* | | | | |\n", len(patches)-limit))
	}
	sb.WriteString("\n</details>\n")
	return sb.String()
}

// RenderChangeSummaryAccordion renders Kodus's Summary of Changes collapsible block.
func RenderChangeSummaryAccordion(patches []*diff.FilePatch) string {
	if len(patches) == 0 {
		return ""
	}
	var totalAdd, totalDel int
	for _, p := range patches {
		totalAdd += p.Additions
		totalDel += p.Deletions
	}
	totalChanges := totalAdd + totalDel
	var sb strings.Builder
	sb.WriteString("<details>\n<summary>📊 Summary of Changes</summary>\n\n")
	sb.WriteString(fmt.Sprintf("- **Total Files**: %d\n", len(patches)))
	sb.WriteString(fmt.Sprintf("- **Total Lines Added**: %d\n", totalAdd))
	sb.WriteString(fmt.Sprintf("- **Total Lines Removed**: %d\n", totalDel))
	sb.WriteString(fmt.Sprintf("- **Total Changes**: %d\n", totalChanges))
	sb.WriteString("\n</details>\n")
	return sb.String()
}

func classifyWalkthroughGroup(path string) string {
	lower := strings.ToLower(path)
	switch {
	case strings.Contains(lower, "_test.") || strings.Contains(lower, ".spec.") || strings.Contains(lower, ".test."):
		return "Tests"
	case strings.Contains(lower, "migration") || strings.HasSuffix(lower, ".sql"):
		return "Database"
	case strings.Contains(lower, "controller") || strings.Contains(lower, "router") || strings.Contains(lower, "webhook") || strings.HasPrefix(lower, "app/api"):
		return "API & Ingestion"
	case strings.Contains(lower, "dashboard") || strings.HasSuffix(lower, ".tsx") || strings.HasSuffix(lower, ".css"):
		return "Frontend"
	default:
		return "Core"
	}
}

func sanitizeTableCell(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return s
}
