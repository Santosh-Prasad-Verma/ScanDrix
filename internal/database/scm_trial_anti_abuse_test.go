package database

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scmClaimStubTx struct {
	pgx.Tx
	claimed        map[string]uuid.UUID
	markedInelig   map[uuid.UUID]bool
	lastQueryCount int
}

func newSCMClaimStubTx() *scmClaimStubTx {
	return &scmClaimStubTx{
		claimed:      make(map[string]uuid.UUID),
		markedInelig: make(map[uuid.UUID]bool),
	}
}

func (s *scmClaimStubTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "INSERT INTO public.workspace_trials") && len(args) >= 1 {
		if ws, ok := args[0].(uuid.UUID); ok {
			s.markedInelig[ws] = true
		}
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (s *scmClaimStubTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	s.lastQueryCount++
	switch {
	case strings.Contains(sql, "to_regclass('public.trial_scm_identities')"):
		return &stubPgxRow{scanFn: func(dest ...any) error {
			*(dest[0].(*bool)) = true
			return nil
		}}
	case strings.Contains(sql, "to_regclass('public.workspace_trials')"):
		return &stubPgxRow{scanFn: func(dest ...any) error {
			*(dest[0].(*bool)) = true
			return nil
		}}
	case strings.Contains(sql, "INSERT INTO public.trial_scm_identities"):
		prov := args[0].(string)
		idType := args[1].(string)
		hash := args[2].(string)
		ws := args[3].(uuid.UUID)
		k := prov + "|" + idType + "|" + hash
		if _, exists := s.claimed[k]; exists {
			return &stubPgxRow{scanFn: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		s.claimed[k] = ws
		return &stubPgxRow{scanFn: func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = ws
			return nil
		}}
	case strings.Contains(sql, "SELECT first_workspace_id"):
		prov := args[0].(string)
		idType := args[1].(string)
		hash := args[2].(string)
		k := prov + "|" + idType + "|" + hash
		owner, exists := s.claimed[k]
		if !exists {
			return &stubPgxRow{scanFn: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return &stubPgxRow{scanFn: func(dest ...any) error {
			cp := owner
			*(dest[0].(**uuid.UUID)) = &cp
			return nil
		}}
	default:
		return &stubPgxRow{scanFn: func(dest ...any) error { return pgx.ErrNoRows }}
	}
}

func TestHashSCMIdentityIsCanonicalAndCaseInsensitive(t *testing.T) {
	a := HashSCMIdentity("GitHub", "Account", "  123456 ")
	b := HashSCMIdentity("github", "account", "123456")
	c := HashSCMIdentity("github", "installation", "123456")

	assert.Equal(t, a, b)
	assert.Len(t, a, 64)
	assert.NotEqual(t, a, c)
}

func TestClaimTrialSCMIdentitiesBlocksMultiGmailReuse(t *testing.T) {
	ctx := context.Background()
	tx := newSCMClaimStubTx()

	wsGmail1 := uuid.New()
	wsGmail2 := uuid.New()

	// 1. First Gmail workspace connects GitHub user + installation + repo -> eligible.
	eligible1, prior1, err := claimTrialSCMIdentitiesTx(ctx, tx, wsGmail1, []SCMIdentityClaim{
		{Provider: "github", IdentityType: "oauth_user", ExternalID: "42"},
		{Provider: "github", IdentityType: "installation", ExternalID: "9988"},
		{Provider: "github", IdentityType: "repository", ExternalID: "777001"},
	})
	require.NoError(t, err)
	assert.True(t, eligible1)
	assert.Equal(t, uuid.Nil, prior1)
	assert.False(t, tx.markedInelig[wsGmail1])

	// 2. Re-syncing the same GitHub assets within wsGmail1 remains eligible.
	eligible1Again, prior1Again, err := claimTrialSCMIdentitiesTx(ctx, tx, wsGmail1, []SCMIdentityClaim{
		{Provider: "github", IdentityType: "installation", ExternalID: "9988"},
	})
	require.NoError(t, err)
	assert.True(t, eligible1Again)
	assert.Equal(t, uuid.Nil, prior1Again)

	// 3. Second Gmail workspace tries linking same GitHub user or repo (even with a new installation ID)
	// -> ineligible and immediately revokes trial on wsGmail2.
	eligible2, prior2, err := claimTrialSCMIdentitiesTx(ctx, tx, wsGmail2, []SCMIdentityClaim{
		{Provider: "github", IdentityType: "oauth_user", ExternalID: "42"},
		{Provider: "github", IdentityType: "installation", ExternalID: "10099"},
	})
	require.NoError(t, err)
	assert.False(t, eligible2)
	assert.Equal(t, wsGmail1, prior2)
	assert.True(t, tx.markedInelig[wsGmail2], "reused GitHub identity must mark second workspace trial ineligible")
}

func TestMigration091SCMTrialAntiAbuseEnforcesRLSAndGrants(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "091_scm_trial_anti_abuse_and_ownership.sql"))
	require.NoError(t, err)
	sql := string(raw)

	assert.Contains(t, sql, "ENABLE ROW LEVEL SECURITY")
	assert.Contains(t, sql, "FORCE ROW LEVEL SECURITY")
	assert.Contains(t, sql, "app.is_system_worker")
	assert.Contains(t, sql, "app.current_tenant_id")
	assert.Contains(t, sql, "uq_integration_connections_active_installation")
	assert.Contains(t, sql, "uq_integration_connections_active_ext_account")
	assert.Contains(t, sql, "uq_tracked_repositories_active_external")
	assert.Contains(t, sql, "uq_trial_scm_identities")
	assert.Contains(t, sql, "REVOKE ALL ON TABLE public.trial_scm_identities FROM anon")
	assert.Contains(t, sql, "REVOKE ALL ON TABLE public.trial_scm_identities FROM authenticated")
}
