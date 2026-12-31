package database

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeGDPRRunner struct {
	queries []string
	args    [][]any
	email   string
	display string
	role    string
	status  string
	orgID   uuid.UUID
}

type fakeGDPRRow struct {
	runner *fakeGDPRRunner
	count  bool
}

func (r *fakeGDPRRow) Scan(dest ...any) error {
	if r.count {
		*dest[0].(*int) = 0
		*dest[1].(*int) = 0
		return nil
	}
	*dest[0].(*string) = r.runner.email
	*dest[1].(*string) = r.runner.display
	*dest[2].(*string) = r.runner.role
	*dest[3].(*string) = r.runner.status
	if r.runner.orgID == uuid.Nil {
		*dest[4].(**uuid.UUID) = nil
	} else {
		orgPtr := r.runner.orgID
		*dest[4].(**uuid.UUID) = &orgPtr
	}
	return nil
}

type fakeGDPRTx struct {
	pgx.Tx
	runner *fakeGDPRRunner
}

func (tx *fakeGDPRTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	tx.runner.queries = append(tx.runner.queries, sql)
	return &fakeGDPRRow{
		runner: tx.runner,
		count:  strings.Contains(sql, "COUNT(*)"),
	}
}

func (tx *fakeGDPRTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.runner.queries = append(tx.runner.queries, sql)
	tx.runner.args = append(tx.runner.args, args)
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (r *fakeGDPRRunner) ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return fn(&fakeGDPRTx{runner: r})
}

func TestDeleteUserAccountGDPR_PseudonymizesAllResidualPIITables(t *testing.T) {
	t.Setenv("GDPR_PSEUDONYM_SECRET", "unit-test-gdpr-salt-secret")

	wsID := uuid.New()
	userID := uuid.New()
	runner := &fakeGDPRRunner{
		email:   "alice@acme.io",
		display: "alice-dev",
		role:    "member",
		status:  "active",
		orgID:   wsID,
	}

	err := deleteUserAccountGDPRWithRunner(context.Background(), runner, userID, wsID)
	require.NoError(t, err)

	joinedSQL := strings.Join(runner.queries, "\n")
	for _, tableCheck := range []string{
		"UPDATE users",
		"UPDATE audit_logs",
		"UPDATE email_dead_letters",
		"UPDATE team_invitations",
		"UPDATE user_referrals",
		"UPDATE pull_request_reviews",
		"INSERT INTO audit_logs",
		"DELETE FROM public.user_scm_oauth_tokens",
		"DELETE FROM public.user_slack_links",
		"DELETE FROM public.email_verification_tokens",
		"DELETE FROM public.email_change_tokens",
		"DELETE FROM public.ide_oauth_codes",
		"DELETE FROM public.in_app_notifications",
		"UPDATE public.ide_reviews",
		"UPDATE public.analytics_pull_request_events",
		"DELETE FROM public.cli_auth_sessions",
		"DELETE FROM public.mcp_oauth_codes",
		"UPDATE public.tunnel_agents",
		"DELETE FROM public.revoked_access_tokens",
		"UPDATE public.cli_review_runs",
		"UPDATE public.pr_slop_assessments",
		"UPDATE public.chat_conversation_refs",
		"UPDATE public.chat_command_audit",
		"UPDATE public.chat_workspace_bindings",
		"DELETE FROM public.user_notifications",
		"DELETE FROM public.user_repository_assignments",
		"DELETE FROM public.drixy_rule_likes",
		"DELETE FROM public.explain_draft_reviews",
		"DELETE FROM public.explain_user_preferences",
		"DELETE FROM public.explain_viewed_files",
		"DELETE FROM public.triage_user_close_ignores",
		"DELETE FROM public.triage_saved_views",
		"DELETE FROM public.triage_user_capacity",
		"DELETE FROM public.triage_slack_subscriptions",
		"UPDATE public.triage_automation_rules",
		"UPDATE public.triage_priority_guidance",
		"UPDATE public.pr_review_preferences",
		"UPDATE public.auto_planning_rulesets",
		"UPDATE public.workspace_config_policies",
		"UPDATE public.verify_user_journeys",
		"UPDATE public.scheduled_reports",
	} {
		assert.Contains(t, joinedSQL, tableCheck, "GDPR erasure must include %s in transaction", tableCheck)
	}

	// Ensure pull_request_reviews scrub runs before team_members/account_profiles deletion
	// so users with NULL organization_id still get displayName scrubbed via prior memberships.
	assert.Less(t,
		strings.Index(joinedSQL, "UPDATE pull_request_reviews"),
		strings.Index(joinedSQL, "DELETE FROM team_members"),
	)
	assert.Less(t,
		strings.Index(joinedSQL, "UPDATE public.pr_slop_assessments"),
		strings.Index(joinedSQL, "DELETE FROM account_profiles"),
	)

	expectedEmail, expectedHandle := computeGDPRPseudonym([]byte("unit-test-gdpr-salt-secret"), userID, "alice@acme.io")
	assert.Contains(t, expectedEmail, "erased-")
	assert.Contains(t, expectedEmail, "@redacted.invalid")
	assert.NotContains(t, expectedEmail, "alice")
	assert.NotContains(t, expectedHandle, "alice")

	// Deterministic HMAC pseudonym across repeated calls with same key
	expectedEmail2, expectedHandle2 := computeGDPRPseudonym([]byte("unit-test-gdpr-salt-secret"), userID, "ALICE@acme.io")
	assert.Equal(t, expectedEmail, expectedEmail2)
	assert.Equal(t, expectedHandle, expectedHandle2)
}

func TestDeleteUserAccountGDPR_NullOrganizationStillScrubsReviews(t *testing.T) {
	t.Setenv("GDPR_PSEUDONYM_SECRET", "unit-test-gdpr-salt-secret")

	userID := uuid.New()
	runner := &fakeGDPRRunner{
		email:   "orphan@acme.io",
		display: "orphan-dev",
		role:    "member",
		status:  "active",
		orgID:   uuid.Nil,
	}

	err := deleteUserAccountGDPRWithRunner(context.Background(), runner, userID, uuid.Nil)
	require.NoError(t, err)

	joinedSQL := strings.Join(runner.queries, "\n")
	assert.Contains(t, joinedSQL, "UPDATE pull_request_reviews")
	assert.Contains(t, joinedSQL, "FROM team_members tm")
	assert.Contains(t, joinedSQL, "FROM account_profiles")
}
