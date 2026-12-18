package review

import (
	"context"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

func TestFilterInlineCommentsToDiff_ResolvesAndRelocates(t *testing.T) {
	rawDiff := `diff --git a/api/handler.go b/api/handler.go
--- a/api/handler.go
+++ b/api/handler.go
@@ -1,3 +1,4 @@
 package api
+func Handle() { callRepo() }
diff --git a/repo/users.go b/repo/users.go
--- a/repo/users.go
+++ b/repo/users.go
@@ -20,2 +20,4 @@
 package repo
+func callRepo(id string) {
+	db.Exec("SELECT * FROM users WHERE id = " + id)
+}
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	if err != nil {
		t.Fatalf("ParseUnifiedDiff: %v", err)
	}

	findings := []models.CodeFinding{
		// 1. Missing line numbers, resolved from ExistingCode in repo/users.go
		{
			FilePath:     "repo/users.go",
			Title:        "SQL Injection",
			Severity:     models.SeverityCritical,
			Description:  "Unsanitized query",
			ExistingCode: `db.Exec("SELECT * FROM users WHERE id = " + id)`,
		},
		// 2. Filed under caller api/handler.go with wrong line 99, relocated to repo/users.go line 22
		{
			FilePath:     "api/handler.go",
			StartLine:    99,
			EndLine:      99,
			Title:        "SQL Injection (caller)",
			Severity:     models.SeverityHigh,
			Description:  "Unsanitized query in callee",
			ExistingCode: `db.Exec("SELECT * FROM users WHERE id = " + id)`,
		},
		// 3. No ExistingCode, only unified SuggestedDiff carrying '-' line in api/handler.go
		{
			FilePath:      "api/handler.go",
			Title:         "Handler call",
			Severity:      models.SeverityMedium,
			Description:   "Check handler",
			SuggestedDiff: "@@ -2,1 +2,1 @@\n-func Handle() { callRepo() }\n+func Handle() { callRepoSafe() }",
		},
	}

	comments := filterInlineCommentsToDiff(patches, findings)
	if len(comments) != 3 {
		t.Fatalf("got %d comments, want 3: %+v", len(comments), comments)
	}
	if comments[0].Path != "repo/users.go" || comments[0].Line != 22 {
		t.Errorf("comment[0] = (%q, %d), want (repo/users.go, 22)", comments[0].Path, comments[0].Line)
	}
	if comments[1].Path != "repo/users.go" || comments[1].Line != 22 {
		t.Errorf("comment[1] relocated = (%q, %d), want (repo/users.go, 22)", comments[1].Path, comments[1].Line)
	}
	if comments[2].Path != "api/handler.go" || comments[2].Line != 2 {
		t.Errorf("comment[2] = (%q, %d), want (api/handler.go, 2)", comments[2].Path, comments[2].Line)
	}
}

func TestResolveAndRelocateFindings_ModelFallbackAndBudgetCap(t *testing.T) {
	rawDiff := `diff --git a/auth.go b/auth.go
--- a/auth.go
+++ b/auth.go
@@ -10,3 +10,4 @@
 func Verify(tok string) bool {
+	return tok == "hardcoded"
 }
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	if err != nil {
		t.Fatalf("ParseUnifiedDiff: %v", err)
	}

	findings := make([]models.CodeFinding, maxLLMRelocationsPerReview+2)
	for i := range findings {
		findings[i] = models.CodeFinding{
			FilePath:     "auth.go",
			StartLine:    999, // outside modified hunk
			EndLine:      999,
			Title:        "Hardcoded secret",
			Description:  "Token compared to literal",
			ExistingCode: "return tok == secretLiteral", // slightly drifted
		}
	}

	calls := 0
	out := resolveAndRelocateFindings(context.Background(), patches, findings, func(_ context.Context, _ string, _ string) (string, error) {
		calls++
		return "```go\nreturn tok == \"hardcoded\"\n```", nil
	})

	if calls != maxLLMRelocationsPerReview {
		t.Fatalf("LLM relocation calls = %d, want budget cap %d", calls, maxLLMRelocationsPerReview)
	}
	for i := 0; i < maxLLMRelocationsPerReview; i++ {
		if out[i].StartLine != 11 || out[i].EndLine != 11 {
			t.Errorf("out[%d] lines = (%d, %d), want (11, 11)", i, out[i].StartLine, out[i].EndLine)
		}
	}
	if out[maxLLMRelocationsPerReview].StartLine != 999 {
		t.Errorf("finding past budget cap unexpectedly modified: %+v", out[maxLLMRelocationsPerReview])
	}
}
