package infrastructure

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/centralizedconfig/domain"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type stubVCSSource struct {
	repo *models.TrackedRepository
	conn *models.IntegrationConnection
}

func (s *stubVCSSource) GetTrackedRepositoryByID(_ context.Context, wsID, repositoryID uuid.UUID) (*models.TrackedRepository, error) {
	if s.repo == nil || s.repo.WorkspaceID != wsID || s.repo.ID != repositoryID {
		return nil, errors.New("not found")
	}
	return s.repo, nil
}

func (s *stubVCSSource) ListTrackedRepositories(_ context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error) {
	if s.repo == nil || s.repo.WorkspaceID != wsID {
		return nil, nil
	}
	return []models.TrackedRepository{*s.repo}, nil
}

func (s *stubVCSSource) GetIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error) {
	if s.conn == nil || s.conn.WorkspaceID != wsID || s.conn.Provider != provider {
		return nil, errors.New("not found")
	}
	return s.conn, nil
}

func TestVCSProvider_GitHubTreeReadCommitAndOpenPR(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()

	var createdBranch string
	var openedPR bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gov":
			_ = json.NewEncoder(w).Encode(map[string]any{"default_branch": "main"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/gov/git/trees/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tree": []map[string]any{
					{"path": "scandrix-config.yaml", "type": "blob", "sha": "abc", "size": 24},
					{"path": ".drixy-rules/sec.yaml", "type": "blob", "sha": "def", "size": 30},
				},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/gov/contents/"):
			encoded := base64.StdEncoding.EncodeToString([]byte("codeReviewVersion: v2\n"))
			_ = json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": encoded})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gov/git/ref/heads/main":
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]any{"sha": "base-sha-1"}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/gov/git/refs":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdBranch, _ = body["ref"].(string)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"ref": createdBranch})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gov/git/ref/heads/scandrix/init-central-config":
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]any{"sha": "base-sha-1"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gov/git/commits/base-sha-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"tree": map[string]any{"sha": "tree-sha-0"}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/gov/git/trees":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": "tree-sha-1"})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/gov/git/commits":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": "commit-sha-2"})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/gov/git/refs/heads/scandrix/init-central-config":
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]any{"sha": "commit-sha-2"}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/gov/pulls":
			openedPR = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"html_url": "https://github.com/acme/gov/pull/77", "number": 77})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gov/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 77, "title": "Init", "html_url": "https://github.com/acme/gov/pull/77", "state": "open", "head": map[string]any{"ref": "scandrix/init-central-config"}, "base": map[string]any{"ref": "main"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/gov/pulls/77":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 77, "title": "Init", "html_url": "https://github.com/acme/gov/pull/77", "state": "open",
				"head": map[string]any{"ref": "scandrix/init-central-config"}, "base": map[string]any{"ref": "main"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := &stubVCSSource{
		repo: &models.TrackedRepository{
			ID:            repoID,
			WorkspaceID:   wsID,
			Provider:      models.ProviderGitHub,
			NamespacePath: "acme/gov",
			DefaultBranch: "main",
			IsActive:      true,
		},
		conn: &models.IntegrationConnection{
			ID:             uuid.New(),
			WorkspaceID:    wsID,
			Provider:       models.ProviderGitHub,
			IsConnected:    true,
			AccessTokenEnc: "ghp_testtoken",
		},
	}

	opts := VCSClientOptions{AllowHTTPLoopbackForTest: true, GitHubAPIBaseURL: srv.URL}
	treeProvider := NewVCSTreeProviderWithOptions(src, nil, opts)
	prClient := NewVCSPRClientWithOptions(src, nil, opts)

	items, err := treeProvider.GetRepositoryTree(context.Background(), wsID.String(), "", repoID.String())
	require.NoError(t, err)
	require.Len(t, items, 2)

	content, err := treeProvider.GetFileContent(context.Background(), wsID.String(), "", repoID.String(), "scandrix-config.yaml")
	require.NoError(t, err)
	require.Contains(t, string(content), "codeReviewVersion: v2")

	prSvc := NewPRService(prClient)
	res, err := prSvc.CreateOrUpdatePR(context.Background(), domain.CentralizedPRRequest{
		OrganizationID: wsID.String(),
		RepositoryID:   repoID.String(),
		BranchName:     "scandrix/init-central-config",
		CommitMessage:  "Initialize central config",
		Title:          "Init",
		Mutations: []domain.FileMutationOp{
			{Action: domain.ActionCreate, Path: "scandrix-config.yaml", Content: "codeReviewVersion: v2\n"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "refs/heads/scandrix/init-central-config", createdBranch)
	require.True(t, openedPR)
	require.Equal(t, "https://github.com/acme/gov/pull/77", res.PRURL)

	prs, err := prClient.ListOpenPullRequests(context.Background(), wsID.String(), "", repoID.String())
	require.NoError(t, err)
	require.Len(t, prs, 1)
	require.Equal(t, 77, prs[0].Number)
}

func TestVCSProvider_GitLabOpenMR(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		escPath := r.URL.EscapedPath()
		switch {
		case r.Method == http.MethodGet && escPath == "/projects/acme%2Fgov":
			_ = json.NewEncoder(w).Encode(map[string]any{"default_branch": "main"})
		case r.Method == http.MethodPost && escPath == "/projects/acme%2Fgov/repository/branches":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "scandrix-cfg"})
		case r.Method == http.MethodPost && escPath == "/projects/acme%2Fgov/repository/commits":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "gl-commit-1"})
		case r.Method == http.MethodPost && escPath == "/projects/acme%2Fgov/merge_requests":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"web_url": "https://gitlab.com/acme/gov/-/merge_requests/12", "iid": 12})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := &stubVCSSource{
		repo: &models.TrackedRepository{
			ID:            repoID,
			WorkspaceID:   wsID,
			Provider:      models.ProviderGitLab,
			NamespacePath: "acme/gov",
			DefaultBranch: "main",
			IsActive:      true,
		},
		conn: &models.IntegrationConnection{
			ID:             uuid.New(),
			WorkspaceID:    wsID,
			Provider:       models.ProviderGitLab,
			IsConnected:    true,
			AccessTokenEnc: "glpat_test",
		},
	}

	opts := VCSClientOptions{AllowHTTPLoopbackForTest: true, GitLabAPIBaseURL: srv.URL}
	prClient := NewVCSPRClientWithOptions(src, nil, opts)
	prSvc := NewPRService(prClient)
	res, err := prSvc.CreateOrUpdatePR(context.Background(), domain.CentralizedPRRequest{
		OrganizationID: wsID.String(),
		RepositoryID:   repoID.String(),
		BranchName:     "scandrix-cfg",
		CommitMessage:  "Sync centralized config",
		Mutations:      []domain.FileMutationOp{{Action: domain.ActionCreate, Path: "scandrix-config.yaml", Content: "a: b"}},
	})
	require.NoError(t, err)
	require.Equal(t, "https://gitlab.com/acme/gov/-/merge_requests/12", res.PRURL)
}

func TestVCSProvider_BlocksSSRFPrivateAndMetadataURLs(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	src := &stubVCSSource{
		repo: &models.TrackedRepository{
			ID:            repoID,
			WorkspaceID:   wsID,
			Provider:      models.ProviderGitLab,
			NamespacePath: "acme/gov",
			IsActive:      true,
		},
		conn: &models.IntegrationConnection{
			ID:             uuid.New(),
			WorkspaceID:    wsID,
			Provider:       models.ProviderGitLab,
			IsConnected:    true,
			AccessTokenEnc: "tok",
		},
	}

	for _, badURL := range []string{
		"http://169.254.169.254/latest/meta-data",
		"https://10.0.1.25/api/v4",
		"https://127.0.0.1/api/v4",
	} {
		provider := NewVCSTreeProviderWithOptions(src, nil, VCSClientOptions{GitLabAPIBaseURL: badURL})
		_, err := provider.GetRepositoryTree(context.Background(), wsID.String(), "", repoID.String())
		require.Error(t, err)
		require.Contains(t, strings.ToLower(err.Error()), "blocked")
	}
}
