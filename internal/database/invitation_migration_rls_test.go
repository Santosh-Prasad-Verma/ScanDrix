package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigration062TeamInvitationsEnforcesRLSAndGrants(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "062_team_invitations.sql"))
	require.NoError(t, err)
	sql := string(raw)

	for _, required := range []string{
		"ALTER TABLE public.team_invitations ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE public.team_invitations FORCE ROW LEVEL SECURITY",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON public.team_invitations TO scandrix_app",
		"REVOKE ALL ON public.team_invitations FROM anon",
		"REVOKE ALL ON public.team_invitations FROM authenticated",
		"app.current_tenant_id",
		"app.is_system_worker",
	} {
		assert.Contains(t, sql, required)
	}
	assert.True(t, RLS_TABLES["team_invitations"], "team_invitations must be registered in RLS_TABLES")
}
