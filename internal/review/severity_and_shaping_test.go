package review

import (
	"context"
	"strings"
	"testing"

	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReclassifyFindingsSeverity_ProtectsAnalyzersAndDowngradesNits(t *testing.T) {
	findings := []models.CodeFinding{
		{
			FilePath:    "a.go",
			Severity:    models.SeverityCritical, // Weak finder inflated nit
			Category:    "style",
			Title:       "Rename helper",
			Description: "Consider a clearer name.",
		},
		{
			FilePath:    "b.go",
			Severity:    models.SeverityHigh,
			Category:    "security",
			Title:       "Semgrep SQLi",
			Description: "Deterministic rule hit.",
			Evidence:    &models.FindingEvidence{RuleID: "analyzer:semgrep:sql-concat", VerifierVerdict: "verified"},
		},
		{
			FilePath:    "c.go",
			Severity:    models.SeverityCritical,
			Category:    "security",
			Title:       "Unverified Rule Hit",
			Description: "Heuristic regex hit.",
			Evidence:    &models.FindingEvidence{RuleID: "analyzer:rule:SECURITY_SQLI", VerifierVerdict: "unverified"},
		},
	}

	got := ReclassifyFindingsSeverity(context.Background(), findings, func(_ context.Context, _, user string) (string, error) {
		assert.NotContains(t, user, "Semgrep SQLi", "verified analyzer findings must not be sent for severity override")
		assert.Contains(t, user, "Unverified Rule Hit", "unverified heuristic findings must be eligible for reclassification")
		return `{"items":[{"index":0,"severity":"LOW"},{"index":1,"severity":"MEDIUM"}]}`, nil
	})
	require.Len(t, got, 3)
	assert.Equal(t, models.SeverityLow, got[0].Severity)
	assert.Equal(t, models.SeverityHigh, got[1].Severity)
	assert.Equal(t, models.SeverityMedium, got[2].Severity)
}

func TestShapeFindingForComment_AndFixSimplicity(t *testing.T) {
	llmFinding := models.CodeFinding{
		Description: "WHAT: Nil pointer dereference occurs here. WHY: Calling User.Name panics on anonymous traffic. HOW: Guard with if user == nil. Extra third sentence dropped.",
	}
	shaped := ShapeFindingForComment(llmFinding)
	assert.NotContains(t, shaped.Description, "WHAT:")
	assert.NotContains(t, shaped.Description, "WHY:")
	assert.NotContains(t, shaped.Description, "HOW:")
	assert.NotContains(t, shaped.Description, "Extra third sentence")
	assert.Contains(t, shaped.Description, "Nil pointer dereference")

	// Analyzer finding preserved verbatim.
	anFinding := models.CodeFinding{
		Description: "WHAT: exact scanner wording. Sentence two. Sentence three.",
		Evidence:    &models.FindingEvidence{RuleID: "analyzer:go-vet:vet"},
	}
	assert.Equal(t, anFinding.Description, ShapeFindingForComment(anFinding).Description)

	// Fix simplicity rejects sprawling >40-line rewrites.
	bigDiff := "--- a/f.go\n+++ b/f.go\n@@ -1,50 +1,50 @@\n" + strings.Repeat("+line\n", 45)
	simple, reason := CheckFixSimplicity(models.CodeFinding{SuggestedDiff: bigDiff})
	assert.False(t, simple)
	assert.Equal(t, "rewrite_too_large", reason)
}

func TestIsVerifiedDeterministicAnalyzerAgent(t *testing.T) {
	cases := []struct {
		agent string
		want  bool
	}{
		{"analyzer:rule", false},
		{"analyzer:rule:SECURITY_SQLI", false},
		{"analyzer:t0", false},
		{"analyzer:t0:secret-scan", false},
		{"analyzer:semgrep", false},
		{"analyzer:semgrep:sql-concat", false},
		{"analyzer:ast-grep", false},
		{"analyzer:ast-grep:go.err", false},
		{" Analyzer:Rule:UPPER ", false},
		{"analyzer:gosec", true},
		{"analyzer:gosec:G201", true},
		{"analyzer:govet", true},
		{"analyzer:codeql", true},
		{"security", false},
		{"", false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, isVerifiedDeterministicAnalyzerAgent(tc.agent), "agent=%q", tc.agent)
	}
}
