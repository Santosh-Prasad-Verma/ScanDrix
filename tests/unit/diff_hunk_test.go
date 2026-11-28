// tests/unit/diff_hunk_test.go
package unit_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/core/observability"
	"github.com/scandrix/backend/internal/review/configengine"
	"github.com/scandrix/backend/internal/review/diff"
)

// ═══════════════════════════════════════════════════════════════
// SUITE A: DIFF PARSER, HUNK MAPPING & CONTEXT ENGINE
// ═══════════════════════════════════════════════════════════════

func TestDiffParser_ExactLeftRightLineMapping(t *testing.T) {
	t.Run("Single-Line Addition", func(t *testing.T) {
		patchText := `diff --git a/main.go b/main.go
index 1234567..89abcdef 100644
--- a/main.go
+++ b/main.go
@@ -10,3 +10,4 @@ package main
 func run() {
 	setup()
+	execute()
 }
`
		patches, err := diff.ParseUnifiedDiff(strings.NewReader(patchText))
		require.NoError(t, err)
		require.Len(t, patches, 1)

		patch := patches[0]
		assert.Equal(t, "main.go", patch.NewPath)
		assert.Equal(t, 1, patch.Additions)
		assert.Equal(t, 0, patch.Deletions)
		require.Len(t, patch.Hunks, 1)

		hunk := patch.Hunks[0]
		assert.Equal(t, 10, hunk.OldStart)
		assert.Equal(t, 10, hunk.NewStart)

		// Line 1: context func run() { -> old=10, new=10
		assert.Equal(t, diff.LineContext, hunk.Lines[0].Type)
		assert.Equal(t, 10, hunk.Lines[0].OldLineNo)
		assert.Equal(t, 10, hunk.Lines[0].NewLineNo)

		// Line 2: context setup() -> old=11, new=11
		assert.Equal(t, diff.LineContext, hunk.Lines[1].Type)
		assert.Equal(t, 11, hunk.Lines[1].OldLineNo)
		assert.Equal(t, 11, hunk.Lines[1].NewLineNo)

		// Line 3: addition execute() -> old=0, new=12
		assert.Equal(t, diff.LineAddition, hunk.Lines[2].Type)
		assert.Equal(t, 12, hunk.Lines[2].NewLineNo)

		// Line 4: context } -> old=12, new=13
		assert.Equal(t, diff.LineContext, hunk.Lines[3].Type)
		assert.Equal(t, 12, hunk.Lines[3].OldLineNo)
		assert.Equal(t, 13, hunk.Lines[3].NewLineNo)
	})

	t.Run("Single-Line Deletion", func(t *testing.T) {
		patchText := `diff --git a/app.go b/app.go
index 1111111..2222222 100644
--- a/app.go
+++ b/app.go
@@ -5,4 +5,3 @@ package app
 func start() {
-	deprecatedInit()
 	healthyInit()
 }
`
		patches, err := diff.ParseUnifiedDiff(strings.NewReader(patchText))
		require.NoError(t, err)
		require.Len(t, patches, 1)

		hunk := patches[0].Hunks[0]
		assert.Equal(t, 0, patches[0].Additions)
		assert.Equal(t, 1, patches[0].Deletions)

		// Line 2: deletion deprecatedInit() -> old=6, new=0
		assert.Equal(t, diff.LineDeletion, hunk.Lines[1].Type)
		assert.Equal(t, 6, hunk.Lines[1].OldLineNo)
		assert.Equal(t, 0, hunk.Lines[1].NewLineNo)

		// Line 3: context healthyInit() -> old=7, new=6
		assert.Equal(t, diff.LineContext, hunk.Lines[2].Type)
		assert.Equal(t, 7, hunk.Lines[2].OldLineNo)
		assert.Equal(t, 6, hunk.Lines[2].NewLineNo)
	})

	t.Run("Multi-Line Addition and Deletion (Replacement)", func(t *testing.T) {
		patchText := `diff --git a/auth.go b/auth.go
index 3333333..4444444 100644
--- a/auth.go
+++ b/auth.go
@@ -20,5 +20,6 @@ func verify() {
-	if token == "" {
-		return false
-	}
+	if len(token) < 32 {
+		logAuditFailure()
+		return false
+	}
 	return true
`
		patches, err := diff.ParseUnifiedDiff(strings.NewReader(patchText))
		require.NoError(t, err)
		require.Len(t, patches, 1)

		patch := patches[0]
		assert.Equal(t, 4, patch.Additions)
		assert.Equal(t, 3, patch.Deletions)

		boundaries := diff.ExtractHunkLineBoundaries(patch)
		require.Len(t, boundaries, 1)
		assert.Equal(t, 20, boundaries[0].StartLine)
		assert.Equal(t, 25, boundaries[0].EndLine)
	})

	t.Run("Context-Shifted Multi-Hunk Patch", func(t *testing.T) {
		patchText := `diff --git a/handler.go b/handler.go
index 5555555..6666666 100644
--- a/handler.go
+++ b/handler.go
@@ -5,3 +5,4 @@ import "fmt"
 func a() {
+	fmt.Println("a")
 }
@@ -50,3 +51,4 @@ func b() {
+	fmt.Println("b")
 }
`
		patches, err := diff.ParseUnifiedDiff(strings.NewReader(patchText))
		require.NoError(t, err)
		require.Len(t, patches, 1)
		require.Len(t, patches[0].Hunks, 2)

		boundaries := diff.ExtractHunkLineBoundaries(patches[0])
		require.Len(t, boundaries, 2)
		assert.Equal(t, 5, boundaries[0].StartLine)
		assert.Equal(t, 8, boundaries[0].EndLine)
		assert.Equal(t, 51, boundaries[1].StartLine)
		assert.Equal(t, 54, boundaries[1].EndLine)
	})
}

func TestHunkLineBoundaries_SnapFindingCoordinates(t *testing.T) {
	patchText := `diff --git a/service.go b/service.go
--- a/service.go
+++ b/service.go
@@ -100,5 +100,7 @@ func process(req Request) error {
 	validate(req)
+	// sanitize user input before db write
+	req.Name = html.EscapeString(req.Name)
 	return save(req)
 }
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(patchText))
	require.NoError(t, err)
	require.Len(t, patches, 1)

	intervals := diff.ExtractHunkLineBoundaries(patches[0])
	require.NotEmpty(t, intervals)

	t.Run("Valid Finding Within Hunk Bounds", func(t *testing.T) {
		// Finding reported at lines 101-103 (inside hunk 100-106)
		start, end, ok := diff.SnapFindingCoordinates(101, 103, intervals)
		assert.True(t, ok)
		assert.Equal(t, 101, start)
		assert.Equal(t, 103, end)
	})

	t.Run("Hallucinated Line Far Outside Modified Hunks (Suppression)", func(t *testing.T) {
		// Finding reported at line 45 (outside hunk 100-106)
		_, _, ok := diff.SnapFindingCoordinates(45, 45, intervals)
		assert.False(t, ok, "findings on untouched legacy code must be rejected to avoid SCM 422 errors")
	})

	t.Run("Partially Overlapping Finding Snaps to Hunk Boundary", func(t *testing.T) {
		// Finding spans 95 to 102
		start, end, ok := diff.SnapFindingCoordinates(95, 102, intervals)
		assert.True(t, ok)
		assert.Equal(t, 100, start) // Clamped to hunk start
		assert.Equal(t, 102, end)
	})
}

func TestConfigParser_InRepoConfigurations(t *testing.T) {
	parser := configengine.NewInRepoConfigParser()

	t.Run("Recognizes Standard & Alternative In-Repo Files", func(t *testing.T) {
		assert.True(t, parser.IsConfigFilePath(".scandrix.yaml"))
		assert.True(t, parser.IsConfigFilePath(".scandrix.yml"))
		assert.True(t, parser.IsConfigFilePath(".scandrix.json"))
		assert.True(t, parser.IsConfigFilePath(".coderabbit.yaml"))
		assert.True(t, parser.IsConfigFilePath(".coderabbit.yml"))
		assert.True(t, parser.IsConfigFilePath(".kodus.yaml"))
		assert.True(t, parser.IsConfigFilePath(".kodus.yml"))
		assert.True(t, parser.IsConfigFilePath(".scandrix/config.json"))
		assert.False(t, parser.IsConfigFilePath("src/main.go"))
	})

	t.Run("Parses YAML with Review Strictness and Limits", func(t *testing.T) {
		yamlContent := `
version: "1.0"
review_mode: "deep"
strictness: "STRICT"
max_comments_per_review: 25
committable_suggestions: true
ignored_file_patterns:
  - "**/*.min.js"
  - "vendor/**"
  - "go.sum"
`
		cfg, warnings, err := parser.ParseContent(".scandrix.yaml", []byte(yamlContent))
		require.NoError(t, err)
		assert.Empty(t, warnings)
		require.NotNil(t, cfg.ReviewMode)
		assert.Equal(t, configengine.ModeDeep, *cfg.ReviewMode)
		require.NotNil(t, cfg.MaxCommentsPerReview)
		assert.Equal(t, 25, *cfg.MaxCommentsPerReview)
		assert.True(t, *cfg.CommittableSuggestions)
		assert.Contains(t, cfg.IgnoredFilePatterns, "**/*.min.js")
		assert.Contains(t, cfg.IgnoredFilePatterns, "vendor/**")
	})

	t.Run("Clamps Excessive Comments", func(t *testing.T) {
		yamlContent := `
max_comments_per_review: 500
`
		cfg, warnings, err := parser.ParseContent(".coderabbit.yaml", []byte(yamlContent))
		require.NoError(t, err)
		assert.NotEmpty(t, warnings)
		assert.Equal(t, 100, *cfg.MaxCommentsPerReview, "should clamp to 100 comments max")
	})
}

func TestSecretRedactor_DLPPatterns(t *testing.T) {
	sanitizer := observability.NewSanitizationProcessor(func(c *observability.SanitizationConfig) {
		c.RedactionToken = "[REDACTED]"
		c.RedactionStyle = observability.RedactionStyleFull
	})

	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "AI Key Token Redaction",
			input:    "OPENAI_KEY=" + "sk-proj-" + "1234567890abcdef1234567890abcdef12345678",
			expected: "[REDACTED]",
		},
		{
			name:     "Bearer Authorization Header",
			input:    "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.t-IDcSemACt8x4iTMCda8Yhe3iZaWbvV5XKSTbuAn0M",
			expected: "Authorization: Bearer [REDACTED]",
		},
		{
			name:     "ScanDrix API Key",
			input:    "api_key: scandrix_live_99182746152433214567",
			expected: "api_key: [REDACTED]",
		},
		{
			name:     "GitHub Token",
			input:    "token = \"" + "ghp_" + "123456789012345678901234567890123456\"",
			expected: "[REDACTED]",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			output := sanitizer.SanitizeString(tc.input)
			assert.Contains(t, output, "[REDACTED]")
			assert.NotContains(t, output, "99182746152433214567")
		})
	}
}
