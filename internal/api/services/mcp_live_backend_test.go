package services

import (
	"context"
	"testing"

	"github.com/google/uuid"
	cmcontracts "github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeMCPCodeAdapter struct {
	fakeCodeSvc
}

func (f *fakeMCPCodeAdapter) GetRepositoryAllFiles(_ context.Context, _ types.OrganizationAndTeamData, _ types.RepositoryDescriptor, _ string, _, _ []string, _ int) ([]*types.RepositoryFile, error) {
	return []*types.RepositoryFile{
		{Path: "src/main.go"},
		{Path: ".env"},
		{Path: ".git/config"},
		{Path: "pkg/auth.go"},
	}, nil
}

func (f *fakeMCPCodeAdapter) GetFilesByPullRequestId(_ context.Context, _ types.OrganizationAndTeamData, _ *types.RepositoryDescriptor, _ int) ([]*types.PullRequestFile, error) {
	return []*types.PullRequestFile{
		{Filename: "src/main.go", Patch: "@@ -1 +1 @@\n+fmt.Println(\"ok\")"},
		{Filename: ".env", Patch: "SECRET=leaked"},
	}, nil
}

func TestMCPLiveBackend_SCMTenantIsolationAndSensitiveFileFiltering(t *testing.T) {
	wsA := uuid.New()
	wsB := uuid.New()
	repoA := uuid.New()

	adapter := &fakeMCPCodeAdapter{
		fakeCodeSvc: fakeCodeSvc{priorContent: "package main\nfunc main() {}\n"},
	}
	resolver := NewSCMContextResolver(
		&stubFixSCMRepo{wsID: wsA, repoID: repoA},
		map[models.SCMProvider]cmcontracts.ICodeManagementService{models.ProviderGitHub: adapter},
		nil,
	)
	backend := NewMCPLiveBackend(nil, resolver, nil)

	// 1. Listing repository files via SCM filters sensitive paths (.env, .git/config)
	files, err := backend.ListRepositoryFiles(context.Background(), wsA, repoA.String(), "main", "", ".go")
	require.NoError(t, err)
	assert.Equal(t, []string{"src/main.go", "pkg/auth.go"}, files)

	// 2. Reading content via SCM returns repo file and blocks .env / traversal
	content, err := backend.GetRepositoryFileContent(context.Background(), wsA, repoA.String(), "src/main.go", "main")
	require.NoError(t, err)
	assert.Contains(t, content, "package main")

	_, err = backend.GetRepositoryFileContent(context.Background(), wsA, repoA.String(), ".env", "main")
	require.Error(t, err)
	_, err = backend.GetRepositoryFileContent(context.Background(), wsA, repoA.String(), "../../etc/passwd", "main")
	require.Error(t, err)

	// 3. Diff omits sensitive files (.env)
	diffText, err := backend.GetPullRequestDiff(context.Background(), wsA, repoA.String(), 7, "")
	require.NoError(t, err)
	assert.Contains(t, diffText, "diff --git a/src/main.go b/src/main.go")
	assert.NotContains(t, diffText, "SECRET=leaked")

	// 4. Cross-tenant access to repoA from wsB fails
	_, err = backend.GetRepositoryFileContent(context.Background(), wsB, repoA.String(), "src/main.go", "main")
	require.Error(t, err)
}
