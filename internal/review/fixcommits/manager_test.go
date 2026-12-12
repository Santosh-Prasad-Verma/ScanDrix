package fixcommits_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/review/fixcommits"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubGitCommiter struct {
	lastBranch       string
	commitSHA        string
	revertSHA        string
	protectedBranch  string
	protectionErr    error
	protectedChecked bool
}

func (s *stubGitCommiter) CommitToBranch(_ context.Context, _, targetBranch, _, _, _ string) (string, error) {
	s.lastBranch = targetBranch
	return s.commitSHA, nil
}
func (s *stubGitCommiter) CreateBranchAndCommit(_ context.Context, _, _, newBranch, _, _, _ string) (string, error) {
	s.lastBranch = newBranch
	return s.commitSHA, nil
}
func (s *stubGitCommiter) RevertCommit(_ context.Context, _, _, _, _ string) (string, error) {
	return s.revertSHA, nil
}
func (s *stubGitCommiter) IsBranchProtected(_ context.Context, branch string) (bool, error) {
	s.protectedChecked = true
	if s.protectionErr != nil {
		return false, s.protectionErr
	}
	return s.protectedBranch != "" && branch == s.protectedBranch, nil
}

type fakeSandboxProvider struct {
	available   bool
	exitCode    int
	createErr   error
	runCalls    int
	lastWritten map[string][]byte
}

func (f *fakeSandboxProvider) IsAvailable() bool { return f.available }
func (f *fakeSandboxProvider) CreateSandboxWithRepo(_ context.Context, _ sandboxContracts.CreateSandboxParams) (sandboxContracts.SandboxInstance, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	if f.lastWritten == nil {
		f.lastWritten = make(map[string][]byte)
	}
	return &fakeSandboxInstance{id: uuid.New(), provider: f}, nil
}

type fakeSandboxInstance struct {
	id       uuid.UUID
	provider *fakeSandboxProvider
}

func (s *fakeSandboxInstance) GetID() uuid.UUID                              { return s.id }
func (s *fakeSandboxInstance) GetTier() sandboxContracts.SandboxTier         { return sandboxContracts.TierMicroVM }
func (s *fakeSandboxInstance) GetRepoDir() string                            { return "/workspace/repo" }
func (s *fakeSandboxInstance) GetBaseBranch() string                         { return "main" }
func (s *fakeSandboxInstance) RemoteCommands() sandboxContracts.RemoteCommands { return nil }
func (s *fakeSandboxInstance) ReadFile(relPath string) ([]byte, error)       { return nil, nil }
func (s *fakeSandboxInstance) WriteFile(relPath string, data []byte) error {
	s.provider.lastWritten[relPath] = data
	return nil
}
func (s *fakeSandboxInstance) Cleanup(_ context.Context) error { return nil }
func (s *fakeSandboxInstance) Destroy(_ context.Context) error { return nil }
func (s *fakeSandboxInstance) Run(_ context.Context, _ string, _ map[string]string, _ time.Duration) (*sandboxContracts.SandboxRunResult, error) {
	s.provider.runCalls++
	return &sandboxContracts.SandboxRunResult{ExitCode: s.provider.exitCode}, nil
}
func (s *fakeSandboxInstance) RunCommand(_ context.Context, _ sandboxContracts.CommandRequest) (*sandboxContracts.CommandResult, error) {
	return &sandboxContracts.CommandResult{ExitCode: s.provider.exitCode}, nil
}

func TestFixCommitManager_EnforcesSandboxSecretProtectedAndRevertsWithAttestation(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	t.Setenv("PROVENANCE_SIGNING_KEY", base64.StdEncoding.EncodeToString(priv.Seed()))
	attestor, err := intoto.NewProvenanceAttestorStrictFromEnv("production")
	require.NoError(t, err)

	store := fixcommits.NewMemFixCommitStore()
	git := &stubGitCommiter{commitSHA: "fixsha111", revertSHA: "revsha222", protectedBranch: "release/v1"}
	mgrNoSandbox := fixcommits.NewManager(store, git, nil, attestor)

	wsID := uuid.New()
	ctx := context.Background()

	// 1. Reject traversal & secret literals
	_, err = mgrNoSandbox.ApplyFix(ctx, fixcommits.FixApplyInput{
		WorkspaceID:  wsID,
		TargetBranch: "feature/x",
		FilePath:     "../../etc/passwd",
		Mode:         fixcommits.ModeDryRun,
	})
	require.Error(t, err)

	_, err = mgrNoSandbox.ApplyFix(ctx, fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		TargetBranch:    "feature/x",
		FilePath:        "auth/config.go",
		ReplacementCode: "key := \"ghp_" + "1234567890abcdefghijklmno\"",
		Mode:            fixcommits.ModeDryRun,
	})
	require.ErrorIs(t, err, fixcommits.ErrSecretDetected)

	// 2. Refuse commit modes unconditionally when sandbox provider is unavailable
	_, err = mgrNoSandbox.ApplyFix(ctx, fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		RepositoryID:    "repo-1",
		RepoNamespace:   "acme/api",
		PullNumber:      5,
		TargetBranch:    "feature/auth",
		FilePath:        "auth/login.go",
		ReplacementCode: "hash := sha256.Sum256(b)",
		Mode:            fixcommits.ModeCommitToPR,
	})
	require.ErrorIs(t, err, fixcommits.ErrSandboxNotVerified)

	// Attach real sandbox provider (failing tests initially, then passing)
	sb := &fakeSandboxProvider{available: true, exitCode: 1}
	mgr := fixcommits.NewManager(store, git, nil, attestor).WithSandboxProvider(sb)

	// 3. Sandbox failure (exitCode=1) blocks commit
	_, err = mgr.ApplyFix(ctx, fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		RepositoryID:    "repo-1",
		RepoNamespace:   "acme/api",
		PullNumber:      5,
		TargetBranch:    "feature/auth",
		FilePath:        "auth/login.go",
		ReplacementCode: "hash := sha256.Sum256(b)",
		Mode:            fixcommits.ModeCommitToPR,
	})
	require.ErrorIs(t, err, fixcommits.ErrSandboxNotVerified)
	assert.Equal(t, 1, sb.runCalls)

	sb.exitCode = 0

	// 4. Refuse direct commit_to_pr on default protected main branch AND server-resolved protected branch
	_, err = mgr.ApplyFix(ctx, fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		RepositoryID:    "repo-1",
		RepoNamespace:   "acme/api",
		PullNumber:      5,
		TargetBranch:    "main",
		FilePath:        "auth/login.go",
		ReplacementCode: "hash := sha256.Sum256(b)",
		Mode:            fixcommits.ModeCommitToPR,
	})
	require.ErrorIs(t, err, fixcommits.ErrProtectedBranch)

	_, err = mgr.ApplyFix(ctx, fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		RepositoryID:    "repo-1",
		RepoNamespace:   "acme/api",
		PullNumber:      5,
		TargetBranch:    "release/v1",
		FilePath:        "auth/login.go",
		ReplacementCode: "hash := sha256.Sum256(b)",
		Mode:            fixcommits.ModeCommitToPR,
	})
	require.ErrorIs(t, err, fixcommits.ErrProtectedBranch)
	assert.True(t, git.protectedChecked)

	// Fail closed when remote branch protection lookup fails on commit_to_pr
	git.protectionErr = errors.New("scm api 500")
	_, err = mgr.ApplyFix(ctx, fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		RepositoryID:    "repo-1",
		RepoNamespace:   "acme/api",
		PullNumber:      5,
		TargetBranch:    "feature/auth",
		FilePath:        "auth/login.go",
		ReplacementCode: "hash := sha256.Sum256(b)",
		Mode:            fixcommits.ModeCommitToPR,
	})
	require.ErrorIs(t, err, fixcommits.ErrProtectedBranch)
	git.protectionErr = nil

	// 5. Sandbox-verified apply executes sandbox, attaches DSSE attestation, and supports revert
	prevRuns := sb.runCalls
	applied, err := mgr.ApplyFix(ctx, fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		RepositoryID:    "repo-1",
		RepoNamespace:   "acme/api",
		PullNumber:      5,
		FindingID:       "finding-1",
		TargetBranch:    "feature/auth",
		FilePath:        "auth/login.go",
		ReplacementCode: "hash := sha256.Sum256(b)",
		Mode:            fixcommits.ModeCommitToPR,
		Actor:           "alice@acme.com",
	})
	require.NoError(t, err)
	assert.Equal(t, prevRuns+1, sb.runCalls)
	assert.True(t, applied.SandboxVerified)
	assert.Equal(t, fixcommits.StatusApplied, applied.Status)
	assert.Equal(t, "fixsha111", applied.CommitSHA)
	require.NotNil(t, applied.Attestation)

	// Verify DSSE signature strictly
	stmt, err := attestor.VerifyGenericEnvelope(applied.Attestation, attestor.PublicKey())
	require.NoError(t, err)
	assert.Contains(t, stmt.Subject[0].Name, "auth/login.go")

	// Cross-tenant revert fails cleanly
	_, err = mgr.RevertFix(ctx, uuid.New(), applied.ID, "acme/api", "eve")
	require.ErrorIs(t, err, fixcommits.ErrFixNotFound)

	// Tenant revert succeeds cleanly
	reverted, err := mgr.RevertFix(ctx, wsID, applied.ID, "acme/api", "alice")
	require.NoError(t, err)
	assert.Equal(t, fixcommits.StatusReverted, reverted.Status)
	assert.Equal(t, "revsha222", reverted.RevertCommitSHA)
}
