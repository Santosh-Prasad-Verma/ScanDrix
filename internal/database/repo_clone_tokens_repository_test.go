package database

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/pkg/models"
)

func TestRepoCloneToken_NilAndValidationGuards(t *testing.T) {
	ctx := context.Background()
	repo := NewRepository(nil)
	wsID := uuid.New()
	repoID := uuid.New()

	if _, err := repo.GetWorkspaceSandboxPolicy(ctx, wsID); err == nil {
		t.Fatal("expected error calling GetWorkspaceSandboxPolicy on nil client")
	}
	if _, err := repo.UpdateWorkspaceSandboxPolicy(ctx, wsID, nil, nil, nil); err == nil {
		t.Fatal("expected error calling UpdateWorkspaceSandboxPolicy on nil client")
	}
	if err := repo.UpsertRepoReadOnlyCloneToken(ctx, wsID, repoID, models.ProviderGitLab, "read_repository", "tok"); err == nil {
		t.Fatal("expected error calling UpsertRepoReadOnlyCloneToken on nil client")
	}
	if _, _, _, err := repo.GetDecryptedRepoReadOnlyCloneToken(ctx, wsID, repoID); err == nil {
		t.Fatal("expected error calling GetDecryptedRepoReadOnlyCloneToken on nil client")
	}
	if items, err := repo.ListRepoCloneTokenStatuses(ctx, wsID); err != nil || len(items) != 0 {
		t.Fatalf("expected empty non-error slice on nil client list, got items=%v err=%v", items, err)
	}
}

func TestPG16_RepoCloneTokenKMSAndTenantRLS(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("SCANDRIX_E2E_RUNTIME_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("SCANDRIX_TEST_DATABASE_URL"))
	}
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to run live PG16 P0-08 token + RLS tests")
	}
	if err := ValidateSafeTestDSN(dsn); err != nil {
		t.Skipf("unsafe test dsn: %v", err)
	}

	var ephemeralMaster [32]byte
	if _, err := rand.Read(ephemeralMaster[:]); err != nil {
		t.Fatalf("rand master key: %v", err)
	}
	t.Setenv("INTEGRATION_ENCRYPTION_KEY", hex.EncodeToString(ephemeralMaster[:]))

	ctx := context.Background()
	client, err := NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test db: %v", err)
	}
	defer client.Close()
	repo := NewRepository(client)

	wsA := uuid.New()
	wsB := uuid.New()
	repoGL := uuid.New()
	repoBB := uuid.New()
	repoOther := uuid.New()

	defer func() {
		_ = client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM public.workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()

	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.workspaces (id, slug, name) VALUES
				($1, $3, 'P008 Tenant A'),
				($2, $4, 'P008 Tenant B')
		`, wsA, wsB, "p008-a-"+wsA.String()[:8], "p008-b-"+wsB.String()[:8]); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.tracked_repositories (id, workspace_id, provider, external_id, namespace_path, default_branch, is_active) VALUES
				($1, $2, 'gitlab', 'ext-gl-1', 'acme/gl-service', 'main', true),
				($3, $2, 'bitbucket', 'ext-bb-1', 'acme/bb-lib', 'main', true),
				($4, $5, 'gitlab', 'ext-gl-other', 'other/secret-repo', 'main', true)
		`, repoGL, wsA, repoBB, repoOther, wsB)
		return err
	}); err != nil {
		t.Fatalf("seed workspaces & tracked_repositories: %v", err)
	}

	// 1. Workspace sandbox allowlist + pause policy persistence
	enableGLBB := true
	pauseSbx := true
	reason := "manual test pause"
	pol, err := repo.UpdateWorkspaceSandboxPolicy(ctx, wsA, &enableGLBB, &pauseSbx, &reason)
	if err != nil {
		t.Fatalf("UpdateWorkspaceSandboxPolicy: %v", err)
	}
	if !pol.GLBBSandboxEnabled || !pol.SandboxPaused || pol.SandboxPausedReason != reason || pol.SandboxPausedAt == nil {
		t.Fatalf("unexpected updated policy: %+v", pol)
	}
	gotPol, err := repo.GetWorkspaceSandboxPolicy(ctx, wsA)
	if err != nil || !gotPol.GLBBSandboxEnabled || !gotPol.SandboxPaused {
		t.Fatalf("GetWorkspaceSandboxPolicy mismatch: got=%+v err=%v", gotPol, err)
	}

	// 2. Reject GitHub provider for per-repo GL/BB RO clone token API
	if err := repo.UpsertRepoReadOnlyCloneToken(ctx, wsA, repoGL, models.ProviderGitHub, "repo", "ghs_bad"); err == nil {
		t.Fatal("expected error saving github provider into per-repo GL/BB RO store")
	}

	// 3. Upsert & decrypt GL token bound to (wsA, repoGL)
	const secretGL = "glpat-p008-repo-readonly-secret"
	if err := repo.UpsertRepoReadOnlyCloneToken(ctx, wsA, repoGL, models.ProviderGitLab, "read_repository", secretGL); err != nil {
		t.Fatalf("UpsertRepoReadOnlyCloneToken: %v", err)
	}

	var storedEnc string
	if err := client.ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COALESCE(ro_clone_token_enc, '') FROM public.tracked_repositories WHERE id = $1`, repoGL).Scan(&storedEnc)
	}); err != nil {
		t.Fatalf("query stored ciphertext: %v", err)
	}
	if storedEnc == "" || strings.Contains(storedEnc, secretGL) {
		t.Fatalf("expected non-empty sealed envelope not containing plaintext secret")
	}

	prov, dec, scopes, err := repo.GetDecryptedRepoReadOnlyCloneToken(ctx, wsA, repoGL)
	if err != nil || prov != models.ProviderGitLab || dec != secretGL || scopes != "read_repository" {
		t.Fatalf("GetDecryptedRepoReadOnlyCloneToken mismatch: prov=%q decMatch=%v scopes=%q err=%v", prov, dec == secretGL, scopes, err)
	}

	// 4. Cross-repo KMS AAD / EncryptionContext protection: transplanting ciphertext onto repoBB MUST fail decryption
	if err := client.ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.tracked_repositories SET ro_clone_token_enc = $1 WHERE id = $2`, storedEnc, repoBB)
		return err
	}); err != nil {
		t.Fatalf("transplant ciphertext onto repoBB: %v", err)
	}
	if _, plain, _, err := repo.GetDecryptedRepoReadOnlyCloneToken(ctx, wsA, repoBB); err == nil || plain != "" {
		t.Fatalf("expected KMS AAD mismatch decrypting repoGL ciphertext under repoBB context, got plainLen=%d err=%v", len(plain), err)
	}

	// 5. Cross-tenant RLS isolation: wsB cannot view or mutate wsA repo tokens
	statusesB, err := repo.ListRepoCloneTokenStatuses(ctx, wsB)
	if err != nil || len(statusesB) != 1 || statusesB[0].RepositoryID != repoOther || statusesB[0].Configured {
		t.Fatalf("expected only wsB unconfigured repo visible to wsB, got %+v err=%v", statusesB, err)
	}
	if err := repo.UpsertRepoReadOnlyCloneToken(ctx, wsB, repoGL, models.ProviderGitLab, "read_repository", "evil"); !errors.Is(err, ErrTrackedRepositoryNotFound) {
		t.Fatalf("expected ErrTrackedRepositoryNotFound for cross-tenant upsert, got %v", err)
	}
	if err := repo.RevokeRepoReadOnlyCloneToken(ctx, wsB, repoGL); !errors.Is(err, ErrTrackedRepositoryNotFound) {
		t.Fatalf("expected ErrTrackedRepositoryNotFound for cross-tenant revoke, got %v", err)
	}

	// 6. Bulk revocation clears all configured GL/BB tokens in wsA
	statusesA, err := repo.ListRepoCloneTokenStatuses(ctx, wsA)
	if err != nil || len(statusesA) != 2 {
		t.Fatalf("expected 2 GL/BB repos in wsA, got %d err=%v", len(statusesA), err)
	}
	revoked, err := repo.RevokeAllGLBBRepoCloneTokens(ctx, wsA)
	if err != nil || revoked != 2 {
		t.Fatalf("expected 2 revoked rows (repoGL + transplanted repoBB), got %d err=%v", revoked, err)
	}
	_, decAfter, _, err := repo.GetDecryptedRepoReadOnlyCloneToken(ctx, wsA, repoGL)
	if err != nil || decAfter != "" {
		t.Fatalf("expected empty token after RevokeAllGLBBRepoCloneTokens, got len=%d err=%v", len(decAfter), err)
	}
}
