package database

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserAvatarReferralMigration060_EnforcesRLSAndGrants(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "060_rls_user_avatars_and_referrals.sql"))
	require.NoError(t, err)
	sql := string(raw)

	for _, required := range []string{
		"ALTER TABLE public.user_avatars ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE public.user_avatars FORCE ROW LEVEL SECURITY",
		"ALTER TABLE public.user_referrals ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE public.user_referrals FORCE ROW LEVEL SECURITY",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON public.user_avatars, public.user_referrals TO scandrix_app",
		"REVOKE ALL ON public.user_avatars, public.user_referrals FROM anon",
		"REVOKE ALL ON public.user_avatars, public.user_referrals FROM authenticated",
		"app.current_user_id",
		"app.current_tenant_id",
		"app.is_system_worker",
	} {
		assert.Contains(t, sql, required)
	}

	assert.True(t, RLS_TABLES["user_avatars"], "user_avatars must be tracked in RLS_TABLES")
	assert.True(t, RLS_TABLES["user_referrals"], "user_referrals must be tracked in RLS_TABLES")

	// Confirm user_avatar_referral_repository uses session-bound ExecWithUser for referral reads/writes.
	repoSrc, err := os.ReadFile(filepath.Join(root, "internal", "database", "user_avatar_referral_repository.go"))
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(repoSrc), "ExecWithUser"),
		"user_avatar_referral_repository.go must use session-bound ExecWithUser rather than blanket ExecAsSystem on referrals")
}
