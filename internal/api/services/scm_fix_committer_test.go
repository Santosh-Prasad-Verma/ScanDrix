package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	cmcontracts "github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/internal/review/fixcommits"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubFixSCMRepo struct {
	wsID          uuid.UUID
	repoID        uuid.UUID
	defaultBranch string
}

func (s *stubFixSCMRepo) GetTrackedRepositoryByID(_ context.Context, wsID, repoID uuid.UUID) (*models.TrackedRepository, error) {
	if wsID != s.wsID || repoID != s.repoID {
		return nil, nil
	}
	def := s.defaultBranch
	if def == "" {
		def = "main"
	}
	return &models.TrackedRepository{
		ID:            repoID,
		WorkspaceID:   wsID,
		NamespacePath: "acme/app",
		ExternalID:    "999",
		Provider:      models.ProviderGitHub,
		DefaultBranch: def,
		IsActive:      true,
	}, nil
}

func (s *stubFixSCMRepo) GetIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error) {
	return &models.IntegrationConnection{
		WorkspaceID:    wsID,
		Provider:       provider,
		AccountName:    "acme",
		AuthType:       "pat",
		IsConnected:    true,
		AccessTokenEnc: "ghs_test_token",
	}, nil
}

type fakeCodeSvc struct {
	cmcontracts.ICodeManagementService
	lastBranch    string
	lastOp        string
	lastContent   string
	headSHA       string
	priorContent  string
	defaultBranch string
}

func (f *fakeCodeSvc) GetDefaultBranch(_ context.Context, _ types.OrganizationAndTeamData, _ *types.RepositoryDescriptor) (string, error) {
	if f.defaultBranch != "" {
		return f.defaultBranch, nil
	}
	return "main", nil
}

func (f *fakeCodeSvc) UploadFiles(_ context.Context, _ types.OrganizationAndTeamData, _ types.RepositoryDescriptor, branchName, _, _ string, _ *types.GitActor, files []types.PullRequestFileChange) (bool, error) {
	f.lastBranch = branchName
	if len(files) > 0 {
		f.lastOp = files[0].Operation
		f.lastContent = files[0].Content
	}
	return true, nil
}

func (f *fakeCodeSvc) GetCommits(_ context.Context, _ types.OrganizationAndTeamData, _ *types.RepositoryDescriptor, _, _ string) ([]*types.Commit, error) {
	return []*types.Commit{{SHA: f.headSHA}}, nil
}

func (f *fakeCodeSvc) GetRepositoryContentFile(_ context.Context, _ types.OrganizationAndTeamData, _ *types.RepositoryDescriptor, path, ref string) (*types.RepositoryFile, error) {
	return &types.RepositoryFile{Path: path, Content: f.priorContent}, nil
}

type testSCMFixSandbox struct {
	runCalls int
}

func (s *testSCMFixSandbox) IsAvailable() bool { return true }
func (s *testSCMFixSandbox) CreateSandboxWithRepo(_ context.Context, _ sandboxContracts.CreateSandboxParams) (sandboxContracts.SandboxInstance, error) {
	return &testSCMFixSandboxInst{id: uuid.New(), s: s}, nil
}

type testSCMFixSandboxInst struct {
	id uuid.UUID
	s  *testSCMFixSandbox
}

func (i *testSCMFixSandboxInst) GetID() uuid.UUID                                { return i.id }
func (i *testSCMFixSandboxInst) GetTier() sandboxContracts.SandboxTier           { return sandboxContracts.TierMicroVM }
func (i *testSCMFixSandboxInst) GetRepoDir() string                              { return "/workspace/repo" }
func (i *testSCMFixSandboxInst) GetBaseBranch() string                           { return "main" }
func (i *testSCMFixSandboxInst) RemoteCommands() sandboxContracts.RemoteCommands { return nil }
func (i *testSCMFixSandboxInst) ReadFile(string) ([]byte, error)                 { return nil, nil }
func (i *testSCMFixSandboxInst) WriteFile(string, []byte) error                  { return nil }
func (i *testSCMFixSandboxInst) Cleanup(context.Context) error                   { return nil }
func (i *testSCMFixSandboxInst) Destroy(context.Context) error                   { return nil }
func (i *testSCMFixSandboxInst) Run(_ context.Context, _ string, _ map[string]string, _ time.Duration) (*sandboxContracts.SandboxRunResult, error) {
	i.s.runCalls++
	return &sandboxContracts.SandboxRunResult{ExitCode: 0}, nil
}
func (i *testSCMFixSandboxInst) RunCommand(_ context.Context, _ sandboxContracts.CommandRequest) (*sandboxContracts.CommandResult, error) {
	return &sandboxContracts.CommandResult{ExitCode: 0}, nil
}

func TestSCMFixCommiter_BranchCommitAndRevert(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/app/branches/release/v1/protection" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"enforce_admins":{"enabled":true}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ghSrv.Close()

	svc := &fakeCodeSvc{headSHA: "commit-sha-1", priorContent: "package auth // old", defaultBranch: "develop"}
	resolver := NewSCMContextResolver(
		&stubFixSCMRepo{wsID: wsID, repoID: repoID, defaultBranch: "develop"},
		map[models.SCMProvider]cmcontracts.ICodeManagementService{models.ProviderGitHub: svc},
		nil,
	)
	committer := NewSCMFixCommiter(resolver).WithBranchProtectionEndpoints(ghSrv.Client(), ghSrv.URL, "", "")
	sb := &testSCMFixSandbox{}
	mgr := fixcommits.NewManager(fixcommits.NewMemFixCommitStore(), committer, nil, nil).WithSandboxProvider(sb)

	// Server-resolved default branch ("develop") and remote protected branch ("release/v1") must block commit_to_pr
	_, err := mgr.ApplyFix(context.Background(), fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		RepositoryID:    repoID.String(),
		RepoNamespace:   "acme/app",
		PullNumber:      12,
		Mode:            fixcommits.ModeCommitToPR,
		TargetBranch:    "develop",
		FilePath:        "auth/handler.go",
		ReplacementCode: "package auth // fixed",
	})
	require.ErrorIs(t, err, fixcommits.ErrProtectedBranch)

	_, err = mgr.ApplyFix(context.Background(), fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		RepositoryID:    repoID.String(),
		RepoNamespace:   "acme/app",
		PullNumber:      12,
		Mode:            fixcommits.ModeCommitToPR,
		TargetBranch:    "release/v1",
		FilePath:        "auth/handler.go",
		ReplacementCode: "package auth // fixed",
	})
	require.ErrorIs(t, err, fixcommits.ErrProtectedBranch)

	rec, err := mgr.ApplyFix(context.Background(), fixcommits.FixApplyInput{
		WorkspaceID:     wsID,
		RepositoryID:    repoID.String(),
		RepoNamespace:   "acme/app",
		PullNumber:      12,
		Mode:            fixcommits.ModeNewBranch,
		TargetBranch:    "main",
		NewBranchName:   "scandrix/fix-pr-12",
		FilePath:        "auth/handler.go",
		ReplacementCode: "package auth // fixed",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, sb.runCalls)
	assert.True(t, rec.SandboxVerified)
	assert.Equal(t, "commit-sha-1", rec.CommitSHA)
	assert.Equal(t, "scandrix/fix-pr-12", svc.lastBranch)
	assert.Equal(t, "upsert", svc.lastOp)

	svc.headSHA = "revert-sha-2"
	rev, err := mgr.RevertFix(context.Background(), wsID, rec.ID, "acme/app", "alice@acme.dev")
	require.NoError(t, err)
	assert.Equal(t, "revert-sha-2", rev.RevertCommitSHA)
	assert.Equal(t, "package auth // old", svc.lastContent)

	target, err := committer.ResolveSandboxCloneTarget(fixcommits.WithSCMTarget(context.Background(), wsID, repoID.String(), "auth/handler.go"))
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/acme/app.git", target.CloneURL)
	assert.Equal(t, "ghs_test_token", target.AuthToken)
	assert.Equal(t, models.ProviderGitHub, target.Platform)
}
