// tests/edge-cases/diff_edge_cases_test.go
package edgecases_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/agents"
	"github.com/scandrix/backend/internal/codeanalysis/callgraph"
	"github.com/scandrix/backend/internal/pathguard"
	"github.com/scandrix/backend/internal/review/diff"
)

// ═══════════════════════════════════════════════════════════════
// SUITE A: EDGE-CASES — MASSIVE DIFFS, ENCODING & ADVERSARIAL
// ═══════════════════════════════════════════════════════════════

func TestDiff_10000FilePRGracefulCap(t *testing.T) {
	// Synthesize a massive 10,000-file diff stream
	var buf bytes.Buffer
	for i := 0; i < 10000; i++ {
		buf.WriteString(fmt.Sprintf("diff --git a/file_%d.go b/file_%d.go\n", i, i))
		buf.WriteString("index 0000000..1111111 100644\n")
		buf.WriteString(fmt.Sprintf("--- a/file_%d.go\n", i))
		buf.WriteString(fmt.Sprintf("+++ b/file_%d.go\n", i))
		buf.WriteString("@@ -1,2 +1,3 @@\n")
		buf.WriteString(" package main\n")
		buf.WriteString(fmt.Sprintf("+func fn%d() {}\n", i))
		buf.WriteString(" \n")
	}

	start := time.Now()
	patches, err := diff.ParseUnifiedDiff(&buf)
	duration := time.Since(start)

	require.NoError(t, err)
	// Assert the parser capped at MaxDiffFiles (1,000 files) to avoid OOM
	assert.LessOrEqual(t, len(patches), diff.MaxDiffFiles)
	assert.Equal(t, diff.MaxDiffFiles, len(patches))
	assert.Less(t, duration, 2*time.Second, "parsing 10k files must terminate quickly with cap")
}

func TestDiff_15MBSingleLineMinifiedFile(t *testing.T) {
	// Synthesize a 15MB single line string
	var buf bytes.Buffer
	buf.WriteString("diff --git a/bundle.min.js b/bundle.min.js\n")
	buf.WriteString("--- a/bundle.min.js\n")
	buf.WriteString("+++ b/bundle.min.js\n")
	buf.WriteString("@@ -1,1 +1,1 @@\n")
	buf.WriteString("+")

	// 15MB line
	chunk := strings.Repeat("var a=1;function b(){return 2;}", 500000)
	buf.WriteString(chunk)
	buf.WriteString("\n")

	start := time.Now()
	patches, err := diff.ParseUnifiedDiff(&buf)
	duration := time.Since(start)

	require.NoError(t, err)
	require.NotEmpty(t, patches)
	assert.Less(t, duration, 3*time.Second, "minified 15MB line should drain cleanly without ReDoS or memory panic")
}

func TestDiff_ExclusionOfBinaryAndGitLFS(t *testing.T) {
	patchText := `diff --git a/assets/logo.png b/assets/logo.png
new file mode 100644
index 0000000..abcdef1
Binary files /dev/null and b/assets/logo.png differ
diff --git a/data/model.bin b/data/model.bin
new file mode 100644
--- /dev/null
+++ b/data/model.bin
@@ -0,0 +1,3 @@
+version https://git-lfs.github.com/spec/v1
+oid sha256:4d7a214614ab2935c943f9e0ff69d22eca521325ec8f28801623cd10e4b25630
+size 12345678
diff --git a/package-lock.json b/package-lock.json
--- a/package-lock.json
+++ b/package-lock.json
@@ -1,5 +1,5 @@
 {
-  "version": "1.0.0"
+  "version": "1.0.1"
 }
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(patchText))
	require.NoError(t, err)
	require.Len(t, patches, 3)

	// Binary detection
	assert.True(t, patches[0].IsBinary)
	assert.Equal(t, "assets/logo.png", patches[0].NewPath)

	// Git LFS pointer detection
	isLFS := false
	for _, l := range patches[1].Hunks[0].Lines {
		if strings.Contains(l.Content, "https://git-lfs.github.com/spec/v1") {
			isLFS = true
			break
		}
	}
	assert.True(t, isLFS, "Git LFS pointer header must be identified")
}

func TestDiff_EncodingResilience(t *testing.T) {
	t.Run("Mixed CRLF and LF Line Endings", func(t *testing.T) {
		patchText := "diff --git a/mix.txt b/mix.txt\r\n--- a/mix.txt\r\n+++ b/mix.txt\r\n@@ -1,2 +1,3 @@\r\n line1\r\n+line2\n line3\r\n"
		patches, err := diff.ParseUnifiedDiff(strings.NewReader(patchText))
		require.NoError(t, err)
		require.Len(t, patches, 1)
		assert.Equal(t, 1, patches[0].Additions)
	})

	t.Run("Non-UTF-8 and Null Bytes in Diff Stream", func(t *testing.T) {
		raw := []byte("diff --git a/bin.dat b/bin.dat\n--- a/bin.dat\n+++ b/bin.dat\n@@ -1,1 +1,2 @@\n test\n+\x00\xff\xfe\x00\n")
		patches, err := diff.ParseUnifiedDiff(bytes.NewReader(raw))
		require.NoError(t, err)
		require.Len(t, patches, 1)
		assert.Equal(t, 1, patches[0].Additions)
	})

	t.Run("100% Rename Commit Without Content Changes", func(t *testing.T) {
		patchText := `diff --git a/old_name.go b/new_name.go
similarity index 100%
rename from old_name.go
rename to new_name.go
`
		patches, err := diff.ParseExtendedUnifiedDiff(strings.NewReader(patchText))
		require.NoError(t, err)
		require.Len(t, patches, 1)
		p := patches[0]
		assert.True(t, p.IsRename)
		assert.Equal(t, "old_name.go", p.RenameFrom)
		assert.Equal(t, "new_name.go", p.RenameTo)
		assert.Equal(t, 100, p.SimilarityIndex)
		assert.Equal(t, 0, p.Additions)
		assert.Equal(t, 0, p.Deletions)
	})
}

func TestDiff_TrojanSourceDetection(t *testing.T) {
	// Unicode bidirectional overrides: U+202E (RLO), U+2066 (LRI), etc.
	trojanCode := `diff --git a/auth.py b/auth.py
--- a/auth.py
+++ b/auth.py
@@ -1,3 +1,3 @@
-if user.is_admin:
+if user.role != "user` + "\u202E \u2066// Check admin\u2069" + `":
     grant_access()
`
	guard := agents.NewPromptGuard()
	res, err := guard.InspectAndWrapDiff("auth.py", trojanCode)
	require.NoError(t, err)

	assert.Equal(t, agents.RiskCritical, res.HighestRisk)
	assert.NotEmpty(t, res.BlockedAttempts)

	foundTrojan := false
	for _, attempt := range res.BlockedAttempts {
		if strings.Contains(attempt.Description, "Trojan Source") || attempt.Risk == agents.RiskCritical {
			foundTrojan = true
			break
		}
	}
	assert.True(t, foundTrojan, "Trojan Source character U+202E must trigger Critical security finding")
}

func TestPathGuard_CircularSymlinksAndTraversal(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "scandrix_symlink_test_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	linkA := filepath.Join(tmpDir, "link_a")
	linkB := filepath.Join(tmpDir, "link_b")

	// Create circular symlink: link_a -> link_b, link_b -> link_a
	_ = os.Symlink(linkB, linkA)
	_ = os.Symlink(linkA, linkB)

	// pathguard.Resolve should not get stuck in an infinite recursion or panic
	done := make(chan error, 1)
	go func() {
		_, resolveErr := pathguard.Resolve(tmpDir, "link_a", "target.txt")
		done <- resolveErr
	}()

	select {
	case <-done:
		// Succeeded in terminating cleanly (either error or resolved safely)
	case <-time.After(2 * time.Second):
		t.Fatal("pathguard.Resolve hung on circular symlink")
	}

	// Path traversal attempt: ../../../etc/passwd
	_, err = pathguard.Resolve(tmpDir, "../../../etc/passwd")
	assert.Error(t, err)
	assert.True(t, pathguard.IsEscape(err), "relative path traversal must be rejected with ErrEscapes")
}

type memoryFileProvider map[string]string

func (m memoryFileProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if content, ok := m[path]; ok {
		return []byte(content), nil
	}
	return nil, os.ErrNotExist
}

func (m memoryFileProvider) ListFiles(ctx context.Context) ([]string, error) {
	var list []string
	for k := range m {
		list = append(list, k)
	}
	return list, nil
}

func TestAST_CrossFileCallGraphResolution(t *testing.T) {
	analyzer := callgraph.NewImpactAnalyzer()

	diffText := `diff --git a/pkg/auth/token.go b/pkg/auth/token.go
--- a/pkg/auth/token.go
+++ b/pkg/auth/token.go
@@ -10,3 +10,3 @@ package auth
-func GenerateToken(userID string) (string, error) {
+func GenerateToken(userID string, tenantID string) (string, error) {
 	return "token", nil
 }
`
	// Mock file provider with callers in another file
	files := memoryFileProvider{
		"cmd/server/handler.go": `package server
import "pkg/auth"

func HandleLogin(w http.ResponseWriter, r *http.Request) {
	tok, err := auth.GenerateToken(user.ID)
	w.Write([]byte(tok))
}
`,
		"pkg/auth/token.go": `package auth

func GenerateToken(userID string, tenantID string) (string, error) {
	return "token", nil
}
`,
	}

	report, err := analyzer.AnalyzeDiffWithFiles(context.Background(), "repo-123", diffText, files)
	require.NoError(t, err)
	require.NotNil(t, report)

	// Modified symbol should be captured
	assert.NotEmpty(t, report.ModifiedSymbols)
	assert.Equal(t, "GenerateToken", report.ModifiedSymbols[0].SymbolName)

	// Downstream callers should include cmd/server/handler.go
	foundHandler := false
	for _, f := range report.AffectedFiles {
		if strings.Contains(f, "handler.go") {
			foundHandler = true
			break
		}
	}
	assert.True(t, foundHandler, "caller in handler.go must be detected in cross-file impact report")
}
