package ci

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEvaluateLocalDiffDetectsRealFindings(t *testing.T) {
	tmpDir := t.TempDir()
	diffPath := filepath.Join(tmpDir, "pr.diff")
	diffContent := `diff --git a/handlers/auth.go b/handlers/auth.go
--- a/handlers/auth.go
+++ b/handlers/auth.go
@@ -1,3 +1,5 @@
 package handlers
 func LookupUser(userID string) {
+	query := fmt.Sprintf("SELECT * FROM users WHERE id = '%s'", userID)
+	_ = query
 }
`
	require.NoError(t, os.WriteFile(diffPath, []byte(diffContent), 0644))

	findings, reviewedFiles := EvaluateLocalDiff(HeadlessReviewConfig{
		DiffFilePath: diffPath,
		WorkspaceDir: tmpDir,
	})
	require.Contains(t, reviewedFiles, "handlers/auth.go")
	require.NotEmpty(t, findings, "expected real deterministic rule findings for unsafe SQL interpolation")
}
