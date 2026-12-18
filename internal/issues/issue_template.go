package issues

import (
	"fmt"
	"regexp"
	"strings"
)

// IssueCreationContext harvests surrounding PR/review context for `/create_issue` and chat creation.
type IssueCreationContext struct {
	Title         string
	Summary       string
	FilePath      string
	StartLine     int
	EndLine       int
	CodeHunk      string
	ErrorMessage  string
	SourcePRURL   string
	Reporter      string
	ParentIssue   string
}

// SafeJiraDescriptionResult carries rendered prose plus stripped directive warnings.
// Project keys, issue types, labels, assignees, and custom fields remain strictly API-controlled.
type SafeJiraDescriptionResult struct {
	DescriptionMarkdown string   `json:"descriptionMarkdown"`
	PreservedHeadings   []string `json:"preservedHeadings"`
	StrippedDirectives  []string `json:"strippedDirectives,omitempty"`
}

var (
	mdHeadingRe         = regexp.MustCompile(`^(#{1,4})\s+(.+)$`)
	forbiddenOverrideRe = regexp.MustCompile(`(?im)^\s*(?:project[_ ]?key|issue[_ ]?type|customfield_\d+|assignee|labels?)\s*[:=].*$`)
)

// RenderSafeJiraDescription implements `chat.integrations.jira.issue_template`:
// preserves admin Markdown section headings and order while populating content strictly from
// harvested PR/thread context. Any field-override directives inside template text are stripped
// because structured Jira parameters are controlled exclusively via API parameters.
func RenderSafeJiraDescription(templateMD string, ctx IssueCreationContext) SafeJiraDescriptionResult {
	var stripped []string
	cleanedTemplate := forbiddenOverrideRe.ReplaceAllStringFunc(templateMD, func(line string) string {
		stripped = append(stripped, strings.TrimSpace(line))
		return ""
	})

	lines := strings.Split(strings.TrimSpace(cleanedTemplate), "\n")
	var headings []string
	var sb strings.Builder

	populateSection := func(heading string) string {
		low := strings.ToLower(heading)
		switch {
		case strings.Contains(low, "summary") || strings.Contains(low, "overview") || strings.Contains(low, "problem"):
			if strings.TrimSpace(ctx.Summary) != "" {
				return ctx.Summary
			}
			return ctx.Title
		case strings.Contains(low, "context") || strings.Contains(low, "source") || strings.Contains(low, "reference"):
			var parts []string
			if ctx.SourcePRURL != "" {
				parts = append(parts, fmt.Sprintf("- **Source PR:** %s", ctx.SourcePRURL))
			}
			if ctx.FilePath != "" {
				parts = append(parts, fmt.Sprintf("- **Location:** `%s:%d-%d`", ctx.FilePath, ctx.StartLine, ctx.EndLine))
			}
			if ctx.ParentIssue != "" {
				parts = append(parts, fmt.Sprintf("- **Parent Issue:** %s", ctx.ParentIssue))
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n")
			}
		case strings.Contains(low, "reproduc") || strings.Contains(low, "evidence") || strings.Contains(low, "code") || strings.Contains(low, "error"):
			var parts []string
			if ctx.ErrorMessage != "" {
				parts = append(parts, ctx.ErrorMessage)
			}
			if ctx.CodeHunk != "" {
				parts = append(parts, "```\n"+ctx.CodeHunk+"\n```")
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n\n")
			}
		case strings.Contains(low, "acceptance") || strings.Contains(low, "criteria") || strings.Contains(low, "remediation"):
			return "- Address the flagged issue and add regression test coverage."
		}
		return ""
	}

	if strings.TrimSpace(cleanedTemplate) == "" {
		// Default clean Markdown layout when no custom template is configured
		headings = []string{"Summary", "PR Context", "Code Evidence"}
		sb.WriteString("## Summary\n" + nonEmptyText(ctx.Summary, ctx.Title) + "\n\n")
		sb.WriteString("## PR Context\n")
		if ctx.SourcePRURL != "" {
			sb.WriteString(fmt.Sprintf("- Source PR: %s\n", ctx.SourcePRURL))
		}
		if ctx.FilePath != "" {
			sb.WriteString(fmt.Sprintf("- File: `%s:%d-%d`\n", ctx.FilePath, ctx.StartLine, ctx.EndLine))
		}
		if ctx.CodeHunk != "" {
			sb.WriteString("\n## Code Evidence\n```\n" + ctx.CodeHunk + "\n```\n")
		}
		return SafeJiraDescriptionResult{
			DescriptionMarkdown: strings.TrimSpace(sb.String()),
			PreservedHeadings:   headings,
			StrippedDirectives:  stripped,
		}
	}

	for _, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		if m := mdHeadingRe.FindStringSubmatch(line); len(m) == 3 {
			headingTitle := strings.TrimSpace(m[2])
			headings = append(headings, headingTitle)
			sb.WriteString(line + "\n")
			if body := populateSection(headingTitle); body != "" {
				sb.WriteString(body + "\n\n")
			}
			continue
		}
		if strings.TrimSpace(line) != "" {
			// Preserve non-placeholder template guidance lines safely
			rendered := strings.NewReplacer(
				"{{title}}", ctx.Title,
				"{{summary}}", nonEmptyText(ctx.Summary, ctx.Title),
				"{{file_path}}", ctx.FilePath,
				"{{pr_url}}", ctx.SourcePRURL,
				"{{error}}", ctx.ErrorMessage,
			).Replace(line)
			sb.WriteString(rendered + "\n")
		}
	}

	if ctx.SourcePRURL != "" && !strings.Contains(sb.String(), ctx.SourcePRURL) {
		sb.WriteString(fmt.Sprintf("\n---\n_Linked PR: %s_\n", ctx.SourcePRURL))
	}

	return SafeJiraDescriptionResult{
		DescriptionMarkdown: strings.TrimSpace(sb.String()),
		PreservedHeadings:   headings,
		StrippedDirectives:  stripped,
	}
}

func nonEmptyText(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return strings.TrimSpace(fallback)
}
