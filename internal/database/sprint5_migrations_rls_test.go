package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigration089CMEKBindingsAndFixCommitsEnforcesRLS(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "089_cmek_bindings_and_fix_commits.sql"))
	require.NoError(t, err)
	sql := string(raw)

	assert.Contains(t, sql, "zero_retention_enabled")
	assert.Contains(t, sql, "app.current_tenant_id")
	assert.Contains(t, sql, "app.is_system_worker")

	for _, tbl := range []string{"workspace_kms_bindings", "fix_commits"} {
		assert.Contains(t, sql, "CREATE TABLE IF NOT EXISTS public."+tbl)
		assert.Contains(t, sql, "ALTER TABLE public."+tbl+" ENABLE ROW LEVEL SECURITY")
		assert.Contains(t, sql, "ALTER TABLE public."+tbl+" FORCE ROW LEVEL SECURITY")
		assert.Contains(t, sql, "REVOKE ALL ON public."+tbl+" FROM anon")
		assert.Contains(t, sql, "REVOKE ALL ON public."+tbl+" FROM authenticated")
		assert.Contains(t, sql, "GRANT SELECT, INSERT, UPDATE, DELETE ON public."+tbl+" TO scandrix_app")
		assert.True(t, RLS_TABLES[tbl], "%s must be registered in RLS_TABLES", tbl)
	}
}
