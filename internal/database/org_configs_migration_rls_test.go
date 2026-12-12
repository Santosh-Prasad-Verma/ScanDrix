package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigration066NormalizeOrgConfigsEnforcesRLSAndGrants(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "066_normalize_org_configs.sql"))
	require.NoError(t, err)
	sql := string(raw)

	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS public.organization_configs",
		"ALTER TABLE public.organization_configs ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE public.organization_configs FORCE ROW LEVEL SECURITY",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON public.organization_configs TO scandrix_app",
		"REVOKE ALL ON public.organization_configs FROM anon",
		"REVOKE ALL ON public.organization_configs FROM authenticated",
		"app.current_tenant_id",
		"app.is_system_worker",
	} {
		assert.Contains(t, sql, required)
	}
	assert.True(t, RLS_TABLES["organization_configs"], "organization_configs must be registered in RLS_TABLES")
}
