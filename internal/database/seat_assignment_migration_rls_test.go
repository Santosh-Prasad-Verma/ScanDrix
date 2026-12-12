package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigration063NormalizedSeatAssignmentsEnforcesRLSAndGrants(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "063_normalized_seat_assignments.sql"))
	require.NoError(t, err)
	sql := string(raw)

	for _, required := range []string{
		"ALTER TABLE public.license_seat_assignments ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE public.license_seat_assignments FORCE ROW LEVEL SECURITY",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON public.license_seat_assignments TO scandrix_app",
		"REVOKE ALL ON public.license_seat_assignments FROM anon",
		"REVOKE ALL ON public.license_seat_assignments FROM authenticated",
		"app.current_tenant_id",
		"app.is_system_worker",
	} {
		assert.Contains(t, sql, required)
	}
	assert.True(t, RLS_TABLES["license_seat_assignments"], "license_seat_assignments must be registered in RLS_TABLES")
}
