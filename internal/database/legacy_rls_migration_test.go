package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigration067LegacyRLSAndMCPHardening(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "067_legacy_rls_and_mcp_hardening.sql"))
	require.NoError(t, err)
	sql := string(raw)

	for _, required := range []string{
		"ALTER TABLE IF EXISTS public.organization_parameters FORCE ROW LEVEL SECURITY",
		"ALTER TABLE IF EXISTS public.parameters FORCE ROW LEVEL SECURITY",
		"ALTER TABLE IF EXISTS public.platform_pull_requests FORCE ROW LEVEL SECURITY",
		"ALTER TABLE IF EXISTS public.global_parameters FORCE ROW LEVEL SECURITY",
		"ALTER TABLE IF EXISTS public.inbox_records FORCE ROW LEVEL SECURITY",
		"ALTER TABLE IF EXISTS public.razorpay_webhook_events FORCE ROW LEVEL SECURITY",
		"ALTER TABLE IF EXISTS public.plan_configurations FORCE ROW LEVEL SECURITY",
		"ALTER TABLE public.scandrix_agent_sessions FORCE ROW LEVEL SECURITY",
		`"mcp-manager"."mcp_connections" FORCE ROW LEVEL SECURITY`,
		`"mcp-manager"."mcp_integrations" FORCE ROW LEVEL SECURITY`,
		`"mcp-manager"."mcp_integration_oauth" FORCE ROW LEVEL SECURITY`,
		`REVOKE ALL ON ALL TABLES IN SCHEMA "mcp-manager" FROM anon`,
		`REVOKE ALL ON ALL TABLES IN SCHEMA "mcp-manager" FROM authenticated`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA "mcp-manager" TO scandrix_app`,
	} {
		assert.Contains(t, sql, required)
	}

	for _, tbl := range []string{
		"scandrix_agent_sessions",
		"inbox_records",
		"razorpay_webhook_events",
		"analytics_pull_request_events",
		"plan_configurations",
	} {
		assert.True(t, RLS_TABLES[tbl], "%s must be registered in RLS_TABLES", tbl)
	}
}
