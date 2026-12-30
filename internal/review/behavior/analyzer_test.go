// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package behavior

import (
	"context"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/review/diff"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnalyze_DeterministicASTFallbackAndLLMWithCitations(t *testing.T) {
	rawDiff := `diff --git a/auth/session.go b/auth/session.go
--- a/auth/session.go
+++ b/auth/session.go
@@ -1,3 +1,5 @@
 package auth
+func VerifyToken(tok string, strict bool) bool {
+	return strict && tok != ""
+}
diff --git a/api/handler.go b/api/handler.go
--- a/api/handler.go
+++ b/api/handler.go
@@ -1,2 +1,4 @@
 package api
+func LoginHandler() bool {
+	return VerifyToken("abc", true)
+}
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	require.NoError(t, err)

	// 1. Deterministic AST-only mode (execFn == nil) reports ast_only accurately even with zero bug findings
	astOnly, err := Analyze(context.Background(), "acme/api", "Tighten VerifyToken strict flag", patches, nil, AnalyzerConfig{}, nil)
	require.NoError(t, err)
	assert.Equal(t, "ast_only", astOnly.Status)
	assert.Equal(t, "behavior_llm_unconfigured", astOnly.UnavailableReason)
	require.Len(t, astOnly.Scope, 2)
	require.NotEmpty(t, astOnly.CallerImpacts)
	assert.Contains(t, astOnly.Markdown, "VerifyToken")
	prSection := FormatPRSection(astOnly)
	assert.Contains(t, prSection, "Runtime Behavior & Caller Impact")
	assert.Contains(t, prSection, "Modified 2 file(s)")
	assert.NotContains(t, prSection, "auth/session.go")
	assert.NotContains(t, prSection, "Caller & Symbol Impact")

	// 2. LLM mode with grounded citation + stripping of hallucinated observation IDs
	groundedObsID := astOnly.Observations[0].ID
	withLLM, err := Analyze(context.Background(), "acme/api", "Tighten VerifyToken strict flag", patches, nil, AnalyzerConfig{
		MaxTokensBudget: 10000,
	}, func(_ context.Context, _, _ string, _ int, out *LLMStructuredOutput) (int64, int64, error) {
		*out = LLMStructuredOutput{
			ExecutiveSummary: "Updated `VerifyToken` signature to enforce explicit strict mode in login checks.",
			RuntimeChanges: []BehaviorDelta{
				{
					Area:                "auth",
					Summary:             "Requires second strict boolean argument on `VerifyToken`.",
					CitedObservationIDs: []string{groundedObsID, "obs-999999"},
				},
			},
			BreakingRisks:      []string{"Callers passing only 1 arg to VerifyToken will fail compilation."},
			DeclaredCompletion: "complete",
		}
		return 300, 120, nil
	})
	require.NoError(t, err)
	assert.Equal(t, "completed", withLLM.Status)
	assert.Equal(t, int64(420), withLLM.TotalTokens)
	assert.Contains(t, withLLM.CitedObservations, groundedObsID)
	assert.NotContains(t, withLLM.Markdown, "[[obs-999999]]")
	assert.NotEmpty(t, withLLM.Warnings, "ungrounded obs-999999 should produce diagnostic warning")
}

func TestAnalyze_BudgetExhaustionFailsClosedToAST(t *testing.T) {
	rawDiff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,0 +1,1 @@\n+package a\n"
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	require.NoError(t, err)

	called := false
	res, err := Analyze(context.Background(), "acme/a", "tiny", patches, nil, AnalyzerConfig{
		MaxTokensBudget: 10,
	}, func(_ context.Context, _, _ string, _ int, _ *LLMStructuredOutput) (int64, int64, error) {
		called = true
		return 0, 0, nil
	})
	require.NoError(t, err)
	assert.False(t, called)
	assert.Equal(t, "budget_exhausted", res.Status)
	assert.Equal(t, "token_budget_exhausted", res.UnavailableReason)
}
