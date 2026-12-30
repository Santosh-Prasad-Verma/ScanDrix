package controllers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/codeanalysis/graph"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type scmSetupRepoStub struct {
	conns   map[models.SCMProvider]models.IntegrationConnection
	params  map[string][]byte
	tracked []models.TrackedRepository
}

func newSCMSetupRepoStub() *scmSetupRepoStub {
	return &scmSetupRepoStub{
		conns:  make(map[models.SCMProvider]models.IntegrationConnection),
		params: make(map[string][]byte),
	}
}

func (s *scmSetupRepoStub) ListIntegrationConnections(_ context.Context, wsID uuid.UUID) ([]models.IntegrationConnection, error) {
	out := make([]models.IntegrationConnection, 0, len(s.conns))
	for _, c := range s.conns {
		if c.WorkspaceID == wsID {
			out = append(out, c)
		}
	}
	return out, nil
}
func (s *scmSetupRepoStub) UpsertIntegrationConnectionWithSecret(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain, _ string, isConnected bool, repoCount int) error {
	return s.UpsertIntegrationConnection(ctx, wsID, provider, accountName, tokenPlain, isConnected, repoCount)
}
func (s *scmSetupRepoStub) UpsertIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain string, isConnected bool, repoCount int) error {
	s.conns[provider] = models.IntegrationConnection{
		ID:             uuid.New(),
		WorkspaceID:    wsID,
		Provider:       provider,
		AccountName:    accountName,
		AccessTokenEnc: tokenPlain,
		IsConnected:    isConnected,
		RepoCount:      repoCount,
	}
	return nil
}
func (s *scmSetupRepoStub) GetIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error) {
	c, ok := s.conns[provider]
	if !ok || c.WorkspaceID != wsID {
		return nil, pgx.ErrNoRows
	}
	cp := c
	return &cp, nil
}
func (s *scmSetupRepoStub) GetIntegrationConnectionByID(_ context.Context, wsID, id uuid.UUID) (*models.IntegrationConnection, error) {
	for _, c := range s.conns {
		if c.WorkspaceID == wsID && c.ID == id {
			cp := c
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}
func (s *scmSetupRepoStub) TrackRepository(_ context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error) {
	tr := models.TrackedRepository{ID: uuid.New(), WorkspaceID: wsID, Provider: provider, ExternalID: externalID, NamespacePath: namespacePath, DefaultBranch: defaultBranch, IsActive: true}
	s.tracked = append(s.tracked, tr)
	return &tr, nil
}
func (s *scmSetupRepoStub) UpdateIntegrationRepoCount(context.Context, uuid.UUID, int) error {
	return nil
}
func (s *scmSetupRepoStub) DeleteIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider) error {
	if c, ok := s.conns[provider]; ok && c.WorkspaceID == wsID {
		delete(s.conns, provider)
	}
	return nil
}
func (s *scmSetupRepoStub) UntrackAllRepositories(context.Context, uuid.UUID, models.SCMProvider) error {
	return nil
}
func (s *scmSetupRepoStub) SetWebhookSecretForRepo(context.Context, uuid.UUID, string, string, string) error {
	return nil
}
func (s *scmSetupRepoStub) InsertAuditLog(context.Context, uuid.UUID, string, string, string, string, string, string, []byte) error {
	return nil
}
func (s *scmSetupRepoStub) GetASTNodesByRepository(context.Context, uuid.UUID, uuid.UUID) ([]graph.ASTNode, error) {
	return nil, nil
}
func (s *scmSetupRepoStub) ListTrackedRepositories(context.Context, uuid.UUID) ([]models.TrackedRepository, error) {
	return s.tracked, nil
}
func (s *scmSetupRepoStub) GetFindingByID(context.Context, uuid.UUID, uuid.UUID) (*models.CodeFinding, error) {
	return nil, nil
}
func (s *scmSetupRepoStub) InsertFindingTicket(context.Context, uuid.UUID, uuid.UUID, string, string, string) error {
	return nil
}
func (s *scmSetupRepoStub) GetTicketsForFinding(context.Context, uuid.UUID, uuid.UUID) ([]database.FindingTicketRecord, error) {
	return nil, nil
}
func (s *scmSetupRepoStub) GetTicketsForReview(context.Context, uuid.UUID, uuid.UUID) ([]database.FindingTicketRecord, error) {
	return nil, nil
}
func (s *scmSetupRepoStub) GetPMAutoTicketConfig(context.Context, uuid.UUID, uuid.UUID) (*database.PMAutoTicketConfig, error) {
	return nil, nil
}
func (s *scmSetupRepoStub) SetPMAutoTicketConfig(context.Context, database.PMAutoTicketConfig) error {
	return nil
}
func (s *scmSetupRepoStub) GetOrganizationParameter(_ context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error) {
	raw, ok := s.params[wsID.String()+":"+key]
	if !ok {
		return nil, nil
	}
	return &models.OrganizationParameter{WorkspaceID: wsID, ConfigKey: key, ConfigValue: raw}, nil
}
func (s *scmSetupRepoStub) SetOrganizationParameter(_ context.Context, wsID uuid.UUID, key string, val []byte, _ string) error {
	s.params[wsID.String()+":"+key] = append([]byte(nil), val...)
	return nil
}

func TestSCMProviders_AzureForgejoBitbucketSetupAndRepoListing(t *testing.T) {
	wsID := uuid.New()
	repo := newSCMSetupRepoStub()

	mockTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "dev.azure.com" && strings.Contains(req.URL.Path, "/_apis/projects"):
			_, pat, ok := req.BasicAuth()
			if !ok || pat != "az-pat-good" {
				return jsonHTTPResponse(http.StatusUnauthorized, map[string]string{"message": "bad pat"}), nil
			}
			return jsonHTTPResponse(http.StatusOK, map[string]any{
				"count": 1,
				"value": []map[string]any{{"id": "proj-1", "name": "Core"}},
			}), nil

		case req.URL.Host == "dev.azure.com" && strings.Contains(req.URL.Path, "/_apis/git/repositories"):
			return jsonHTTPResponse(http.StatusOK, map[string]any{
				"value": []map[string]any{{
					"id":            "az-repo-1",
					"name":          "payments",
					"defaultBranch": "refs/heads/main",
					"webUrl":        "https://dev.azure.com/acme-org/Core/_git/payments",
				}},
			}), nil

		case req.URL.Host == "forgejo.example.test" && req.URL.Path == "/api/v1/user":
			if req.Header.Get("Authorization") != "token fj-pat-good" {
				return jsonHTTPResponse(http.StatusUnauthorized, map[string]string{"message": "bad token"}), nil
			}
			return jsonHTTPResponse(http.StatusOK, map[string]any{"id": 42, "username": "forgejo-bot"}), nil

		case req.URL.Host == "forgejo.example.test" && strings.HasPrefix(req.URL.Path, "/api/v1/user/repos"):
			return jsonHTTPResponse(http.StatusOK, []map[string]any{{
				"id":             77,
				"name":           "scanner",
				"full_name":      "forgejo-bot/scanner",
				"default_branch": "main",
				"html_url":       "https://forgejo.example.test/forgejo-bot/scanner",
				"private":        true,
				"owner":          map[string]any{"login": "forgejo-bot"},
			}}), nil

		case req.URL.Host == "forgejo.example.test" && strings.HasPrefix(req.URL.Path, "/api/v1/user/orgs"):
			return jsonHTTPResponse(http.StatusOK, []any{}), nil

		case req.URL.Host == "api.bitbucket.org" && req.URL.Path == "/2.0/user/permissions/repositories":
			u, p, ok := req.BasicAuth()
			if !ok || u != "bb-admin" || p != "bb-app-pass" {
				return jsonHTTPResponse(http.StatusUnauthorized, map[string]string{"message": "bad basic auth"}), nil
			}
			return jsonHTTPResponse(http.StatusOK, map[string]any{
				"values": []map[string]any{{
					"permission": "read",
					"repository": map[string]any{"full_name": "acme/bb-service"},
				}},
			}), nil

		case req.URL.Host == "api.bitbucket.org" && req.URL.Path == "/2.0/user":
			u, p, ok := req.BasicAuth()
			if !ok || u != "bb-admin" || p != "bb-app-pass" {
				return jsonHTTPResponse(http.StatusUnauthorized, map[string]string{"message": "bad basic auth"}), nil
			}
			return jsonHTTPResponse(http.StatusOK, map[string]any{"username": "bb-admin", "uuid": "{bb-1}"}), nil

		case req.URL.Host == "api.bitbucket.org" && strings.HasPrefix(req.URL.Path, "/2.0/repositories"):
			u, p, ok := req.BasicAuth()
			if !ok || u != "bb-admin" || p != "bb-app-pass" {
				return jsonHTTPResponse(http.StatusUnauthorized, map[string]string{"message": "bad basic auth"}), nil
			}
			return jsonHTTPResponse(http.StatusOK, map[string]any{
				"values": []map[string]any{{
					"uuid":       "{bb-repo-1}",
					"name":       "bb-service",
					"full_name":  "acme/bb-service",
					"is_private": true,
					"mainbranch": map[string]any{"name": "main"},
					"links":      map[string]any{"html": map[string]any{"href": "https://bitbucket.org/acme/bb-service"}},
				}},
			}), nil

		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader(`{"error":"unexpected"}`)),
			}, nil
		}
	})
	mockClient := &http.Client{Transport: mockTransport}

	intCtrl := NewIntegrationController(repo)
	intCtrl.SetTokenValidator(NewTestSCMCloneTokenValidator(mockClient, "https://gitlab.com", "https://api.bitbucket.org"))
	intRoutes := intCtrl.Routes()

	cmCtrl := NewCodeManagementController(repo)
	cmCtrl.httpClient = mockClient
	cmCtrl.scmValidation = &scmValidationConfig{
		httpClient:          mockClient,
		forgejoNetguardOpts: &netguard.Options{AllowHTTPLoopback: true, BlockPrivateNetworks: false},
	}
	cmCtrl.SetTokenValidator(NewTestSCMCloneTokenValidator(mockClient, "https://gitlab.com", "https://api.bitbucket.org"))
	cmRoutes := cmCtrl.Routes()

	doReq := func(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Unknown integrationType must fail with 400 (no silent GitHub fallback)
	badRec := doReq(cmRoutes, http.MethodPost, "/auth-integration", `{"integrationType":"UNKNOWN_SCM","token":"tok"}`)
	require.Equal(t, http.StatusBadRequest, badRec.Code)

	// 2. Azure Repos auth-integration + connection listing + repo listing
	azRec := doReq(cmRoutes, http.MethodPost, "/auth-integration", `{"integrationType":"AZURE_REPOS","orgName":"acme-org","token":"az-pat-good"}`)
	require.Equal(t, http.StatusOK, azRec.Code, azRec.Body.String())

	connRec := doReq(intRoutes, http.MethodGet, "/connections", "")
	require.Equal(t, http.StatusOK, connRec.Code)
	require.Contains(t, connRec.Body.String(), `"platformName":"AZURE_REPOS"`)
	require.Contains(t, connRec.Body.String(), `"category":"CODE_MANAGEMENT"`)

	chkRec := doReq(intRoutes, http.MethodGet, "/check-connection-platform?platform=AZURE_REPOS&category=CODE_MANAGEMENT", "")
	require.Equal(t, http.StatusOK, chkRec.Code)
	require.Contains(t, chkRec.Body.String(), `"hasConnection":true`)

	azReposRec := doReq(cmRoutes, http.MethodGet, "/repositories/org?provider=azure_repos", "")
	require.Equal(t, http.StatusOK, azReposRec.Code, azReposRec.Body.String())
	require.Contains(t, azReposRec.Body.String(), `"full_name":"Core/payments"`)
	require.Contains(t, azReposRec.Body.String(), `"provider":"azure_repos"`)

	// 3. Forgejo requires base URL, verifies user via auth-integration, and lists repos
	fjNoURL := doReq(cmRoutes, http.MethodPost, "/auth-integration", `{"integrationType":"FORGEJO","token":"fj-pat-good"}`)
	require.Equal(t, http.StatusBadRequest, fjNoURL.Code)

	fjRec := doReq(cmRoutes, http.MethodPost, "/auth-integration", `{"integrationType":"FORGEJO","host":"https://forgejo.example.test","token":"fj-pat-good"}`)
	require.Equal(t, http.StatusOK, fjRec.Code, fjRec.Body.String())

	fjReposRec := doReq(cmRoutes, http.MethodGet, "/repositories/org?provider=forgejo", "")
	require.Equal(t, http.StatusOK, fjReposRec.Code, fjReposRec.Body.String())
	require.Contains(t, fjReposRec.Body.String(), `"full_name":"forgejo-bot/scanner"`)

	// 4. Bitbucket Basic Auth (username + App Password) passes P0-08 read-only validation and lists repos
	bbRec := doReq(intRoutes, http.MethodPost, "/connect", `{"provider":"bitbucket","username":"bb-admin","access_token":"bb-app-pass"}`)
	require.Equal(t, http.StatusCreated, bbRec.Code, bbRec.Body.String())

	bbReposRec := doReq(cmRoutes, http.MethodGet, "/repositories/org?provider=bitbucket", "")
	require.Equal(t, http.StatusOK, bbReposRec.Code, bbReposRec.Body.String())
	require.Contains(t, bbReposRec.Body.String(), `"full_name":"acme/bb-service"`)
}

func TestSCMValidation_EnforcesStrictNetguardByDefault(t *testing.T) {
	require.Equal(t, netguard.StrictExternalOptions, forgejoValidationNetguardOpts(nil))

	client := resolveSCMValidationClient(nil, netguard.StrictExternalOptions)
	require.NotNil(t, client)
	require.NotNil(t, client.Transport)
	require.NotNil(t, client.CheckRedirect)
	require.Error(t, client.CheckRedirect(httptest.NewRequest(http.MethodGet, "https://example.com", nil), nil))

	sentinelCalled := false
	sentinelClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			sentinelCalled = true
			return jsonHTTPResponse(http.StatusOK, map[string]any{"id": 1, "username": "nope"}), nil
		}),
	}
	for _, blockedURL := range []string{"http://127.0.0.1:8080", "https://169.254.169.254"} {
		_, fail := validateAndResolveSCM(
			context.Background(),
			sentinelClient,
			nil,
			nil,
			models.ProviderForgejo,
			blockedURL,
			"",
			"",
			"tok",
			"",
		)
		require.NotNil(t, fail)
		require.Equal(t, http.StatusBadRequest, fail.Status)
		require.Equal(t, "DISALLOWED_SCM_HOST", fail.Code)
	}
	require.False(t, sentinelCalled)
}
