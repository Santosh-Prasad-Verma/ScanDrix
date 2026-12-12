package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigration065OnboardingSurveysAndUserProfileEnforcesRLS(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "065_onboarding_surveys_and_user_profile.sql"))
	require.NoError(t, err)
	sql := string(raw)

	assert.Contains(t, sql, "ADD COLUMN IF NOT EXISTS display_name")
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS public.onboarding_surveys",
		"ALTER TABLE public.onboarding_surveys ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE public.onboarding_surveys FORCE ROW LEVEL SECURITY",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON public.onboarding_surveys TO scandrix_app",
		"REVOKE ALL ON public.onboarding_surveys FROM anon",
		"REVOKE ALL ON public.onboarding_surveys FROM authenticated",
		"app.current_tenant_id",
		"app.is_system_worker",
	} {
		assert.Contains(t, sql, required)
	}
	assert.True(t, RLS_TABLES["onboarding_surveys"], "onboarding_surveys must be registered in RLS_TABLES")
}
