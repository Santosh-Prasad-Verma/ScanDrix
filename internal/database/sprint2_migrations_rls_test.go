package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrations087And090EnforceRLSAndGrants(t *testing.T) {
	root := repoRoot(t)

	checks := []struct {
		file   string
		tables []string
	}{
		{
			file:   "087_command_preferences_and_learnings.sql",
			tables: []string{"pr_review_preferences", "conversation_learnings"},
		},
		{
			file:   "090_webhook_replay_idempotency.sql",
			tables: []string{"webhook_idempotency_keys"},
		},
	}

	for _, tc := range checks {
		raw, err := os.ReadFile(filepath.Join(root, "migrations", tc.file))
		require.NoError(t, err, tc.file)
		sql := string(raw)

		assert.Contains(t, sql, "app.current_tenant_id")
		assert.Contains(t, sql, "app.is_system_worker")

		for _, tbl := range tc.tables {
			assert.Contains(t, sql, "CREATE TABLE IF NOT EXISTS public."+tbl)
			assert.Contains(t, sql, "ALTER TABLE public."+tbl+" ENABLE ROW LEVEL SECURITY")
			assert.Contains(t, sql, "ALTER TABLE public."+tbl+" FORCE ROW LEVEL SECURITY")
			assert.Contains(t, sql, "REVOKE ALL ON public."+tbl+" FROM anon")
			assert.Contains(t, sql, "REVOKE ALL ON public."+tbl+" FROM authenticated")
			assert.Contains(t, sql, "GRANT SELECT, INSERT, UPDATE, DELETE ON public."+tbl+" TO scandrix_app")
			assert.True(t, RLS_TABLES[tbl], "%s must be registered in RLS_TABLES", tbl)
		}
	}
}
