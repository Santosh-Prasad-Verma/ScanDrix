package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigration064CliReviewsAndInteractionsEnforcesRLSAndGrants(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "064_cli_reviews_and_interactions.sql"))
	require.NoError(t, err)
	sql := string(raw)

	tables := []string{
		"cli_review_runs",
		"cli_session_captures",
		"cli_session_events",
		"interaction_executions",
	}
	for _, tbl := range tables {
		for _, required := range []string{
			"ALTER TABLE public." + tbl + " ENABLE ROW LEVEL SECURITY",
			"ALTER TABLE public." + tbl + " FORCE ROW LEVEL SECURITY",
			"GRANT SELECT, INSERT, UPDATE, DELETE ON public." + tbl + " TO scandrix_app",
			"REVOKE ALL ON public." + tbl + " FROM anon",
			"REVOKE ALL ON public." + tbl + " FROM authenticated",
		} {
			assert.Contains(t, sql, required, "table %s missing %s", tbl, required)
		}
		assert.True(t, RLS_TABLES[tbl], "%s must be registered in RLS_TABLES", tbl)
	}
	assert.Contains(t, sql, "app.current_tenant_id")
	assert.Contains(t, sql, "app.is_system_worker")
}
