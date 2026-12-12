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
		"🟠 Major · bug",
		"**Date.now() for ID generation can cause collisions**",
		"```suggestion",
		"<summary>Warning</summary>",
		"<summary>Prompt for LLM</summary>",
		"File server.js, line 76:",
		"Reply with `@drixy` to discuss this finding.",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected inline comment to contain %q, got:\n%s", want, body)
		}
	}
}

func TestFormatCommentBodyOmitsExpandedAgentPrompt(t *testing.T) {
	body := formatCommentBody(models.CodeFinding{
		Severity:    models.SeverityHigh,
		Category:    "bug",
		Title:       "Unexpected state",
		Description: "The state is not validated.",
		Remediation: "Validate the state before continuing.",
	})
	if strings.Contains(body, "Prompt for LLM") {
		t.Fatal("expected the published inline comment to omit the duplicated agent prompt")
	}
	if !strings.Contains(body, "Validate the state before continuing.") {
		t.Fatal("expected the published inline comment to retain actionable remediation")
	}
}

func TestFormatPullRequestReviewBodyKeepsConciseDigestAndSHAMarker(t *testing.T) {
	body := FormatPullRequestReviewBody(
		ExecutionTask{
			ReviewID:   uuid.MustParse("7c23fa36-ed44-11f1-9d05-519f81208349"),
			PullNumber: 16,
			HeadSHA:    "e901093f7d0bcce2",
		},
		[]*diff.FilePatch{{NewPath: "package.json", OldPath: "package.json", Additions: 1, Deletions: 1}},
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
		"## Changes requested",
		"Drixy takes this request back once the findings above are resolved.",
		"Reviewed 1 changed file(s).",
		"Node version constraint incompatible with vitest 5",
		"Raise engines.node to >=20.0.0.",
		"@scandrix review",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected review body to contain %q, got:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Changed Files") || strings.Contains(body, "Review Evidence & Verdict Audit") {
		t.Fatalf("expected the review body to omit bulky tables, got:\n%s", body)
	}
}
