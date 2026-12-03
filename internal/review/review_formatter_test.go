package review

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

func TestFormatRichInlineCommentIncludesSuggestionAndAgentPrompt(t *testing.T) {
	body := FormatRichInlineComment(models.CodeFinding{
		FilePath:      "server.js",
		StartLine:     76,
		EndLine:       76,
		Severity:      models.SeverityHigh,
		Category:      "bug",
		Title:         "Date.now() for ID generation can cause collisions",
		Description:   "Concurrent requests can receive identical IDs.",
		Remediation:   "Use crypto.randomUUID().",
		SuggestedDiff: "id: crypto.randomUUID(),",
	}, true)

	for _, want := range []string{
		"⚠️ Potential issue | 🟠 Major",
		"**Date.now() for ID generation can cause collisions**",
		"```suggestion",
		"🤖 Prompt for AI Agents",
		"server.js around line 76-76",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected inline comment to contain %q, got:\n%s", want, body)
		}
	}
}

func TestFormatPullRequestReviewBodyIncludesDetailedEmailDigestAndSHAMarker(t *testing.T) {
	body := FormatPullRequestReviewBody(
		ExecutionTask{
			ReviewID:   uuid.MustParse("7c23fa36-ed44-11f1-9d05-519f81208349"),
			PullNumber: 16,
			HeadSHA:    "e901093f7d0bcce2",
		},
		[]*diff.FilePatch{{NewPath: "package.json", Additions: 1, Deletions: 1}},
		"Updates Vitest devDependency and flags engine compatibility.",
		[]string{"Lockfile updated cleanly"},
		[]models.CodeFinding{{
			FilePath:    "package.json",
			StartLine:   57,
			EndLine:     57,
			Severity:    models.SeverityHigh,
			Category:    "architecture",
			Title:       "Node version constraint incompatible with vitest 5",
			Description: "vitest 5 requires Node >=20 while engines.node allows >=18.",
			Remediation: "Raise engines.node to >=20.0.0.",
		}},
		0,
		"REQUEST_CHANGES",
		"",
	)

	for _, want := range []string{
		"<!-- scandrix-review-sha:e901093f7d0bcce2 -->",
		"Changes Requested (1 finding(s))",
		"### Walkthrough",
		"`package.json`",
		"### Prioritized Findings",
		"Node version constraint incompatible with vitest 5",
		"Raise engines.node to >=20.0.0.",
		"@scandrix review",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected review body to contain %q, got:\n%s", want, body)
		}
	}
}
