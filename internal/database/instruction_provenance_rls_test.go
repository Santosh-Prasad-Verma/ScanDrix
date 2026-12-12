package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigration086InstructionFileProvenanceEnforcesRLS(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "086_instruction_file_provenance.sql"))
	require.NoError(t, err)
	sql := string(raw)

	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS public.instruction_file_sources",
		"ALTER TABLE public.instruction_file_sources ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE public.instruction_file_sources FORCE ROW LEVEL SECURITY",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON public.instruction_file_sources TO scandrix_app",
		"REVOKE ALL ON public.instruction_file_sources FROM anon",
		"REVOKE ALL ON public.instruction_file_sources FROM authenticated",
		"app.current_tenant_id",
		"app.is_system_worker",
	} {
		assert.Contains(t, sql, required)
	}
	assert.True(t, RLS_TABLES["instruction_file_sources"], "instruction_file_sources must be tracked in RLS_TABLES")
}
