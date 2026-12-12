package ingestion_test

import (
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/stretchr/testify/assert"
)

func TestIsReviewTriggerComment_TriggerPhrases(t *testing.T) {
	phrases := []string{
		"@scandrix review",
		"@scandrix full review",
		"@scandrix re-review",
		"@scandrix rescan",
		"@scandrix-code-review review",
		"@scandrix-code-review full review",
		"@drixy review",
		"@drixy full review",
		"/scandrix review",
		"/review",
	}
	for _, p := range phrases {
		t.Run(p, func(t *testing.T) {
			assert.True(t, ingestion.IsReviewTriggerComment(p, "alice"))
		})
	}
}

func TestIsReviewTriggerComment_CaseAndPlacement(t *testing.T) {
	cases := map[string]string{
		"upper case":      "@SCANDRIX REVIEW",
		"mixed case":      "@Drixy Review",
		"leading space":   "   @scandrix review   ",
		"mid sentence":    "Thanks! Could you please @scandrix review this again?",
		"multiline":       "LGTM otherwise\n\n/review",
		"with directive":  "@drixy review focus on auth",
		"unicode context": "👍 merci — @scandrix rescan",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			assert.True(t, ingestion.IsReviewTriggerComment(body, "alice"))
		})
	}
}

func TestIsReviewTriggerComment_NotTriggered(t *testing.T) {
	cases := map[string]string{
		"empty":             "",
		"whitespace only":   "   \n\t ",
		"plain comment":     "looks good to me",
		"mention only":      "@scandrix",
		"unknown command":   "@scandrix explain this function",
		"dismiss command":   "@scandrix dismiss",
		"other bot name":    "@otherbot review",
		"missing slash":     "review",
		"split word":        "@scan drix review",
		"zero width inside": "@scand\u200brix review",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			assert.False(t, ingestion.IsReviewTriggerComment(body, "alice"))
		})
	}
}

func TestIsReviewTriggerComment_AntiLoop(t *testing.T) {
	t.Run("bot suffix author is ignored", func(t *testing.T) {
		assert.False(t, ingestion.IsReviewTriggerComment("@scandrix review", "dependabot[bot]"))
	})
	t.Run("bot author check is case-insensitive and trims", func(t *testing.T) {
		assert.False(t, ingestion.IsReviewTriggerComment("@scandrix review", "  GitHub-Actions[BOT] "))
	})
	t.Run("sticky marker in body is ignored", func(t *testing.T) {
		body := "<!-- scandrix-review -->\n## Review\nrun /review to retry"
		assert.False(t, ingestion.IsReviewTriggerComment(body, "alice"))
	})
	t.Run("human author with empty login still triggers", func(t *testing.T) {
		assert.True(t, ingestion.IsReviewTriggerComment("@scandrix review", ""))
	})
}

func TestIsReviewTriggerComment_LargeBody(t *testing.T) {
	big := strings.Repeat("x", 200_000)
	assert.False(t, ingestion.IsReviewTriggerComment(big, "alice"))
	assert.True(t, ingestion.IsReviewTriggerComment(big+" /review", "alice"))
}

func TestIsBotAuthor(t *testing.T) {
	assert.True(t, ingestion.IsBotAuthor("renovate[bot]"))
	assert.False(t, ingestion.IsBotAuthor("alice"))
	assert.False(t, ingestion.IsBotAuthor(""))
	assert.False(t, ingestion.IsBotAuthor("   "))
}
