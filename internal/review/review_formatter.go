package review

import (
	"fmt"
	"strings"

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

func categoryBadgeLabel(category string) string {
	cat := strings.ToLower(strings.TrimSpace(category))
	switch {
	case strings.Contains(cat, "sec") || strings.Contains(cat, "auth") || strings.Contains(cat, "priv") || strings.Contains(cat, "vuln"):
		return "🔒 Security & Privacy"
	case strings.Contains(cat, "perf") || strings.Contains(cat, "latenc") || strings.Contains(cat, "mem"):
		return "⚡ Performance"
	case strings.Contains(cat, "refactor") || strings.Contains(cat, "style") || strings.Contains(cat, "clean") || strings.Contains(cat, "maint"):
		return "🛠️ Refactor suggestion"
	case strings.Contains(cat, "arch") || strings.Contains(cat, "design"):
		return "🏗️ Architecture"
	default:
		return "⚠️ Potential issue"
	}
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

// FormatRichInlineComment renders a CodeRabbit/Kodus-inspired inline diff comment
// including category/severity badges, clear impact/remediation, committable or diff fix,
// and an optional collapsible AI-agent prompt.
func FormatRichInlineComment(f models.CodeFinding, includeAgentPrompt bool) string {
	var sb strings.Builder
	badge := categoryBadgeLabel(f.Category)
	sev := severityBadgeLabel(f.Severity)
	sb.WriteString(fmt.Sprintf("%s | %s\n\n", badge, sev))

	title := strings.TrimSpace(f.Title)
	if title == "" {
		title = "Issue detected in changed code"
	}
	sb.WriteString(fmt.Sprintf("**%s**\n\n", title))

	if desc := strings.TrimSpace(f.Description); desc != "" {
		sb.WriteString(desc + "\n\n")
	}

	if rem := strings.TrimSpace(f.Remediation); rem != "" {
		sb.WriteString(fmt.Sprintf("**Suggested fix:** %s\n\n", rem))
	}

	if sdiff := strings.TrimSpace(f.SuggestedDiff); sdiff != "" {
		// If suggested diff is raw replacement lines (no unified diff +/- prefixes), emit GitHub committable suggestion block
		if !strings.Contains(sdiff, "\n+") && !strings.Contains(sdiff, "\n-") && !strings.HasPrefix(sdiff, "+") && !strings.HasPrefix(sdiff, "-") {
			sb.WriteString("🔎 **Proposed fix**\n\n```suggestion\n")
			sb.WriteString(sdiff)
			sb.WriteString("\n```\n\n")
		} else {
			sb.WriteString("Apply this diff to resolve:\n\n```diff\n")
			sb.WriteString(sdiff)
			sb.WriteString("\n```\n\n")
		}
	}

	if includeAgentPrompt {
		sb.WriteString("<details>\n<summary>🤖 Prompt for AI Agents</summary>\n\n```text\n")
		sb.WriteString(fmt.Sprintf("Verify the issue in %s around line %d-%d: %s.\n", f.FilePath, f.StartLine, f.EndLine, title))
		if desc := strings.TrimSpace(f.Description); desc != "" {
			sb.WriteString(desc + "\n")
		}
		if rem := strings.TrimSpace(f.Remediation); rem != "" {
			sb.WriteString("Fix: " + rem + "\n")
		}
		sb.WriteString("```\n\n</details>")
	}

	return strings.TrimSpace(sb.String())
}

// FormatPullRequestReviewBody builds a rich, email-friendly Pull Request review body
// submitted via GitHub's Pull Request Reviews API. Because GitHub emails ONLY this Body
// (and inline comments), keeping it detailed and structured makes review emails immediately
// actionable like CodeRabbit/Kodus without requiring extra clicks.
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
	var sb strings.Builder

	if marker := ReviewSHAMarker(task.HeadSHA); marker != "" {
		sb.WriteString(marker + "\n")
	}

	var critical, high, medium, low int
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

	if strings.TrimSpace(reviewErrorSummary) != "" {
		sb.WriteString("## ⚠️ ScanDrix AI Review: Incomplete\n\n")
		sb.WriteString(strings.TrimSpace(reviewErrorSummary) + "\n\n")
	} else {
		switch strings.ToUpper(strings.TrimSpace(reviewEvent)) {
		case "REQUEST_CHANGES":
			sb.WriteString(fmt.Sprintf("## 🛑 ScanDrix AI Review — Changes Requested (%d finding(s))\n\n", len(findings)))
		case "APPROVE":
			sb.WriteString("## ✅ ScanDrix AI Review — Approved\n\n")
		default:
			if len(findings) > 0 {
				sb.WriteString(fmt.Sprintf("## 💬 ScanDrix AI Review — %d Finding(s) Identified\n\n", len(findings)))
			} else {
				sb.WriteString("## ✅ ScanDrix AI Review — Looks Good\n\n")
			}
		}
	}

	if s := strings.TrimSpace(summaryText); s != "" {
		sb.WriteString("### Summary\n")
		sb.WriteString(s + "\n\n")
	}

	if len(patches) > 0 {
		sb.WriteString("### Walkthrough\n")
		sb.WriteString("| File | Changes |\n")
		sb.WriteString("| :--- | :--- |\n")
		limit := len(patches)
		if limit > 20 {
			limit = 20
		}
		for _, p := range patches[:limit] {
			name := p.NewPath
			if name == "" || name == "/dev/null" {
				name = p.OldPath
			}
			sb.WriteString(fmt.Sprintf("| `%s` | `+%d / -%d` |\n", name, p.Additions, p.Deletions))
		}
		if len(patches) > limit {
			sb.WriteString(fmt.Sprintf("| *...and %d more file(s)* | |\n", len(patches)-limit))
		}
		sb.WriteString("\n")
	}

	sb.WriteString("### Review Metrics\n")
	sb.WriteString(fmt.Sprintf("- **Files Analyzed:** %d\n", len(patches)))
	sb.WriteString(fmt.Sprintf("- **Findings:** %d total (🔴 Critical: %d · 🟠 High: %d · 🟡 Medium: %d · 🔵 Low/Info: %d)\n",
		len(findings), critical, high, medium, low))
	if len(findings) > inlineAnchoredCount {
		sb.WriteString(fmt.Sprintf("- **Inline Comments:** %d anchored on diff lines (%d surfaced below outside modified hunks)\n",
			inlineAnchoredCount, len(findings)-inlineAnchoredCount))
	}
	sb.WriteString("\n")

	if len(findings) > 0 {
		sb.WriteString("### Prioritized Findings\n\n")
		maxListed := len(findings)
		if maxListed > 15 {
			maxListed = 15
		}
		for i, f := range findings[:maxListed] {
			lineRef := fmt.Sprintf("`%s:%d`", f.FilePath, f.StartLine)
			if f.EndLine > f.StartLine {
				lineRef = fmt.Sprintf("`%s:%d-%d`", f.FilePath, f.StartLine, f.EndLine)
			}
			sb.WriteString(fmt.Sprintf("%d. **%s — %s** (%s)\n", i+1, severityBadgeLabel(f.Severity), f.Title, lineRef))
			if desc := strings.TrimSpace(f.Description); desc != "" {
				sb.WriteString(fmt.Sprintf("   - **Impact:** %s\n", strings.ReplaceAll(desc, "\n", " ")))
			}
			if rem := strings.TrimSpace(f.Remediation); rem != "" {
				sb.WriteString(fmt.Sprintf("   - **Fix:** %s\n", strings.ReplaceAll(rem, "\n", " ")))
			}
		}
		if len(findings) > maxListed {
			sb.WriteString(fmt.Sprintf("\n*(Showing top %d of %d findings — see inline comments and dashboard for full details.)*\n", maxListed, len(findings)))
		}
		sb.WriteString("\n")
	}

	if len(positives) > 0 {
		sb.WriteString("### Highlights\n")
		for _, p := range positives {
			sb.WriteString("- ✅ " + p + "\n")
		}
		sb.WriteString("\n")
	}

	sb.WriteString("---\n")
	sb.WriteString(fmt.Sprintf("_Review ID: `%s` • Trigger a re-scan anytime by commenting `@scandrix review`._", task.ReviewID.String()))
	return sb.String()
}
