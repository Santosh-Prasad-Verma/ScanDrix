package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/codeanalysis/graph"
	"github.com/scandrix/backend/internal/database"
	paramusecases "github.com/scandrix/backend/internal/organization/application/usecases/parameters"
	memberusecases "github.com/scandrix/backend/internal/organization/application/usecases/teammembers"
	paramdomain "github.com/scandrix/backend/internal/organization/domain/parameters"
	memberdomain "github.com/scandrix/backend/internal/organization/domain/teammembers"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonHTTPResponse(status int, payload any) *http.Response {
	b, _ := json.Marshal(payload)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

type onboardingCodeMgmtStub struct {
	connections         map[models.SCMProvider]models.IntegrationConnection
	tracked             []models.TrackedRepository
	updatedProviderCnts map[models.SCMProvider]int
}

func newOnboardingCodeMgmtStub() *onboardingCodeMgmtStub {
	return &onboardingCodeMgmtStub{
		connections:         map[models.SCMProvider]models.IntegrationConnection{},
		updatedProviderCnts: map[models.SCMProvider]int{},
	}
}

func (s *onboardingCodeMgmtStub) ListTrackedRepositories(context.Context, uuid.UUID) ([]models.TrackedRepository, error) {
	return s.tracked, nil
}

func (s *onboardingCodeMgmtStub) GetIntegrationConnection(_ context.Context, _ uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error) {
	conn, ok := s.connections[provider]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	cp := conn
	return &cp, nil
}

func (s *onboardingCodeMgmtStub) GetIntegrationConnectionByID(_ context.Context, _ uuid.UUID, id uuid.UUID) (*models.IntegrationConnection, error) {
	for _, conn := range s.connections {
		if conn.ID == id {
			cp := conn
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (s *onboardingCodeMgmtStub) TrackRepository(_ context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error) {
	tr := models.TrackedRepository{
		ID:            uuid.New(),
		WorkspaceID:   wsID,
		Provider:      provider,
		ExternalID:    externalID,
		NamespacePath: namespacePath,
		DefaultBranch: defaultBranch,
		IsActive:      true,
	}
	s.tracked = append(s.tracked, tr)
	return &tr, nil
}

func (s *onboardingCodeMgmtStub) UpdateIntegrationRepoCount(context.Context, uuid.UUID, int) error {
	return nil
}

func (s *onboardingCodeMgmtStub) UpdateProviderIntegrationRepoCount(_ context.Context, _ uuid.UUID, provider models.SCMProvider, count int) error {
	s.updatedProviderCnts[provider] = count
	return nil
}

func (s *onboardingCodeMgmtStub) UpsertIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider, string, string, bool, int) error {
	return nil
}

func (s *onboardingCodeMgmtStub) DeleteIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider) error {
	return nil
}

func (s *onboardingCodeMgmtStub) UntrackAllRepositories(context.Context, uuid.UUID, models.SCMProvider) error {
	return nil
}

func (s *onboardingCodeMgmtStub) SetWebhookSecretForRepo(context.Context, uuid.UUID, string, string, string) error {
	return nil
}

func (s *onboardingCodeMgmtStub) InsertAuditLog(context.Context, uuid.UUID, string, string, string, string, string, string, []byte) error {
	return nil
}

func (s *onboardingCodeMgmtStub) GetASTNodesByRepository(context.Context, uuid.UUID, uuid.UUID) ([]graph.ASTNode, error) {
	return nil, nil
}

func TestCodeManagement_ListOrgRepositories_AllProvidersAndAuthFailure(t *testing.T) {
	wsID := uuid.New()

	t.Run("provider=all merges GitHub and GitLab repos with provider tags and tracked selection", func(t *testing.T) {
		repo := newOnboardingCodeMgmtStub()
		repo.connections[models.ProviderGitHub] = models.IntegrationConnection{
			ID:             uuid.New(),
			WorkspaceID:    wsID,
			Provider:       models.ProviderGitHub,
			AccountName:    "octo-org",
			IsConnected:    true,
			AccessTokenEnc: "ghp_valid",
		}
		repo.connections[models.ProviderGitLab] = models.IntegrationConnection{
			ID:             uuid.New(),
			WorkspaceID:    wsID,
			Provider:       models.ProviderGitLab,
			AccountName:    "gitlab-org",
			IsConnected:    true,
			AccessTokenEnc: "glpat_valid",
		}
		repo.tracked = []models.TrackedRepository{
			{
				ID:            uuid.New(),
				WorkspaceID:   wsID,
				Provider:      models.ProviderGitHub,
				ExternalID:    "101",
				NamespacePath: "octo-org/core-api",
				DefaultBranch: "main",
				IsActive:      true,
			},
		}

		ctrl := NewCodeManagementController(repo)
		ctrl.httpClient = &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.URL.Host == "api.github.com" && strings.Contains(req.URL.Path, "/user/repos"):
					if req.URL.Query().Get("page") != "" && req.URL.Query().Get("page") != "1" {
						return jsonHTTPResponse(http.StatusOK, []any{}), nil
					}
					return jsonHTTPResponse(http.StatusOK, []map[string]any{
						{
							"id":             101,
							"name":           "core-api",
							"full_name":      "octo-org/core-api",
							"default_branch": "main",
							"html_url":       "https://github.com/octo-org/core-api",
							"language":       "Go",
							"private":        true,
							"pushed_at":      "2026-11-28T10:00:00Z",
							"owner":          map[string]any{"login": "octo-org", "avatar_url": ""},
						},
					}), nil
				case req.URL.Host == "gitlab.com" && strings.Contains(req.URL.Path, "/api/v4/projects"):
					return jsonHTTPResponse(http.StatusOK, []map[string]any{
						{
							"id":                  202,
							"name":                "web-app",
							"path_with_namespace": "gitlab-org/web-app",
							"default_branch":      "main",
							"web_url":             "https://gitlab.com/gitlab-org/web-app",
							"visibility":          "private",
							"last_activity_at":    "2026-11-28T11:00:00Z",
							"namespace":           map[string]any{"full_path": "gitlab-org"},
						},
					}), nil
				default:
					return jsonHTTPResponse(http.StatusNotFound, map[string]string{"error": "unexpected URL"}), nil
				}
			}),
		}

		r := ctrl.Routes()
		req := httptest.NewRequest(http.MethodGet, "/repositories/org?provider=all&sync=true", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var payload struct {
			Data []WebRepositoryItem `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
		require.Len(t, payload.Data, 2)

		byFullName := map[string]WebRepositoryItem{}
		for _, item := range payload.Data {
			byFullName[item.FullName] = item
		}
		assert.Equal(t, "github", byFullName["octo-org/core-api"].Provider)
		assert.True(t, byFullName["octo-org/core-api"].Selected)
		assert.Equal(t, "gitlab", byFullName["gitlab-org/web-app"].Provider)
		assert.False(t, byFullName["gitlab-org/web-app"].Selected)
		assert.Equal(t, 1, repo.updatedProviderCnts[models.ProviderGitHub])
		assert.Equal(t, 1, repo.updatedProviderCnts[models.ProviderGitLab])
	})

	t.Run("provider=github returns 422 when connected token fails upstream auth", func(t *testing.T) {
		repo := newOnboardingCodeMgmtStub()
		repo.connections[models.ProviderGitHub] = models.IntegrationConnection{
			ID:             uuid.New(),
			WorkspaceID:    wsID,
			Provider:       models.ProviderGitHub,
			AccountName:    "expired-org",
			IsConnected:    true,
			AccessTokenEnc: "ghp_expired",
		}

		ctrl := NewCodeManagementController(repo)
		ctrl.httpClient = &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return jsonHTTPResponse(http.StatusUnauthorized, map[string]string{"message": "Bad credentials"}), nil
			}),
		}

		r := ctrl.Routes()
		req := httptest.NewRequest(http.MethodGet, "/repositories/org?provider=github", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		var errPayload struct {
			Error string              `json:"error"`
			Data  []WebRepositoryItem `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errPayload))
		assert.NotEmpty(t, errPayload.Error)
		assert.Empty(t, errPayload.Data)
	})
}

func TestCodeManagement_HandleGetPullRequests_StateAndMetadata(t *testing.T) {
	wsID := uuid.New()
	repo := newOnboardingCodeMgmtStub()
	repo.connections[models.ProviderGitHub] = models.IntegrationConnection{
		ID:             uuid.New(),
		WorkspaceID:    wsID,
		Provider:       models.ProviderGitHub,
		AccountName:    "octo-org",
		IsConnected:    true,
		AccessTokenEnc: "ghp_valid",
	}
	repo.tracked = []models.TrackedRepository{
		{
			ID:            uuid.New(),
			WorkspaceID:   wsID,
			Provider:      models.ProviderGitHub,
			ExternalID:    "101",
			NamespacePath: "octo-org/core-api",
			DefaultBranch: "main",
			IsActive:      true,
		},
	}

	var capturedQuery string
	ctrl := NewCodeManagementController(repo)
	ctrl.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			capturedQuery = req.URL.RawQuery
			return jsonHTTPResponse(http.StatusOK, []map[string]any{
				{
					"number":     42,
					"title":      "Fix onboarding repository sync",
					"state":      "open",
					"html_url":   "https://github.com/octo-org/core-api/pull/42",
					"updated_at": "2026-11-28T12:00:00Z",
					"user":       map[string]any{"login": "alice"},
					"head":       map[string]any{"ref": "fix/onboarding"},
					"base":       map[string]any{"ref": "main"},
				},
			}), nil
		}),
	}

	r := ctrl.Routes()
	req := httptest.NewRequest(http.MethodGet, "/get-prs?state=open", nil)
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, capturedQuery, "state=open")

	var payload struct {
		Data []WebPullRequestItem `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	require.Len(t, payload.Data, 1)
	assert.Equal(t, 42, payload.Data[0].PullNumber)
	assert.Equal(t, "Fix onboarding repository sync", payload.Data[0].Title)
	assert.Equal(t, "open", payload.Data[0].State)
	assert.Equal(t, "alice", payload.Data[0].Author)
	assert.Equal(t, "fix/onboarding", payload.Data[0].SourceBranch)
	assert.Equal(t, "main", payload.Data[0].TargetBranch)
	assert.Equal(t, "octo-org/core-api", payload.Data[0].Repository.Name)
}

type failingParamDomainRepo struct {
	createErr error
}

func (r *failingParamDomainRepo) Find(context.Context, paramdomain.ParametersFilter) ([]*paramdomain.ParametersEntity, error) {
	return nil, nil
}
func (r *failingParamDomainRepo) FindOne(context.Context, paramdomain.ParametersFilter) (*paramdomain.ParametersEntity, error) {
	return nil, nil
}
func (r *failingParamDomainRepo) FindByID(context.Context, uuid.UUID, uuid.UUID) (*paramdomain.ParametersEntity, error) {
	return nil, nil
}
func (r *failingParamDomainRepo) FindByKey(context.Context, uuid.UUID, *uuid.UUID, paramdomain.ParameterKey) (*paramdomain.ParametersEntity, error) {
	return nil, nil
}
func (r *failingParamDomainRepo) Create(context.Context, *paramdomain.ParametersEntity) (*paramdomain.ParametersEntity, error) {
	return nil, r.createErr
}
func (r *failingParamDomainRepo) Update(context.Context, paramdomain.ParametersFilter, *paramdomain.ParametersEntity) (*paramdomain.ParametersEntity, error) {
	return nil, r.createErr
}
func (r *failingParamDomainRepo) CreateNewActiveVersion(context.Context, uuid.UUID, *uuid.UUID, paramdomain.ParameterKey, any, int) (*paramdomain.ParametersEntity, error) {
	return nil, r.createErr
}
func (r *failingParamDomainRepo) CreateActiveVersionIfAbsent(context.Context, uuid.UUID, *uuid.UUID, paramdomain.ParameterKey, any) (*paramdomain.ParametersEntity, error) {
	return nil, r.createErr
}
func (r *failingParamDomainRepo) Delete(context.Context, uuid.UUID, *uuid.UUID, paramdomain.ParameterKey) error {
	return nil
}
func (r *failingParamDomainRepo) DeleteByTeamID(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

type failingParametersRepo struct {
	updateErr error
}

func (r *failingParametersRepo) ListWorkspacesForUser(context.Context, string) ([]models.Workspace, error) {
	return nil, nil
}
func (r *failingParametersRepo) GetWorkspaceParameters(context.Context, uuid.UUID) ([]byte, []byte, error) {
	return nil, nil, nil
}
func (r *failingParametersRepo) UpdateWorkspaceReviewParameters(context.Context, uuid.UUID, []byte) error {
	return r.updateErr
}
func (r *failingParametersRepo) UpdateWorkspaceOrgParameters(context.Context, uuid.UUID, []byte) error {
	return nil
}

func TestParametersController_CreateOrUpdate_FailsLoudlyOnPersistenceError(t *testing.T) {
	wsID := uuid.New()

	t.Run("usecase write error returns 500 instead of fake 200", func(t *testing.T) {
		domainRepo := &failingParamDomainRepo{createErr: errors.New("db write timeout")}
		ctrl := NewParametersController(nil).WithUseCases(
			paramusecases.NewFindByKeyParametersUseCase(domainRepo),
			paramusecases.NewCreateOrUpdateParametersUseCase(domainRepo),
			nil,
		)
		r := ctrl.Routes()

		req := httptest.NewRequest(http.MethodPost, "/create-or-update", strings.NewReader(`{"key":"onboarding_review_mode","configValue":{"mode":"balanced"}}`))
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), `"success":true`)
	})

	t.Run("fallback workspace review parameters write error returns 500", func(t *testing.T) {
		ctrl := NewParametersController(&failingParametersRepo{updateErr: errors.New("pool exhausted")})
		r := ctrl.Routes()

		req := httptest.NewRequest(http.MethodPost, "/create-or-update", strings.NewReader(`{"key":"code_review_config","configValue":{"mode":"strict"}}`))
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), `"success":true`)
	})

	t.Run("missing persistence usecase fails closed with 503 instead of fake 200", func(t *testing.T) {
		ctrl := NewParametersController(&failingParametersRepo{})
		r := ctrl.Routes()

		req := httptest.NewRequest(http.MethodPost, "/create-or-update", strings.NewReader(`{"key":"onboarding_review_mode","configValue":{"mode":"strict"}}`))
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), `"success":true`)
	})
}

type onboardingTeamStubRepo struct {
	teams        []models.Team
	createdNames []string
}

func (s *onboardingTeamStubRepo) CreateTeam(_ context.Context, wsID uuid.UUID, name, description string) (*models.Team, error) {
	s.createdNames = append(s.createdNames, name)
	team := models.Team{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Name:        name,
		Description: description,
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	s.teams = append(s.teams, team)
	return &team, nil
}
func (s *onboardingTeamStubRepo) ListTeams(context.Context, uuid.UUID) ([]models.Team, error) {
	return s.teams, nil
}
func (s *onboardingTeamStubRepo) ListTeamMembers(context.Context, uuid.UUID, uuid.UUID) ([]models.TeamMember, error) {
	return nil, nil
}
func (s *onboardingTeamStubRepo) GetUserByEmail(context.Context, string) (*database.UserRecord, error) {
	return nil, nil
}
func (s *onboardingTeamStubRepo) AddTeamMember(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string, string) error {
	return nil
}
func (s *onboardingTeamStubRepo) RemoveTeamMember(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
	return nil
}
func (s *onboardingTeamStubRepo) ListAPIKeys(context.Context, uuid.UUID) ([]*models.TeamCLIKey, error) {
	return nil, nil
}
func (s *onboardingTeamStubRepo) SaveAPIKey(context.Context, uuid.UUID, uuid.UUID, string, string, string, *time.Time) error {
	return nil
}
func (s *onboardingTeamStubRepo) RevokeAPIKey(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

type onboardingMemberDomainRepoStub struct {
	created []*memberdomain.TeamMemberEntity
}

func (s *onboardingMemberDomainRepoStub) Find(context.Context, memberdomain.TeamMemberFilter) ([]*memberdomain.TeamMemberEntity, error) {
	return nil, nil
}
func (s *onboardingMemberDomainRepoStub) FindOne(context.Context, memberdomain.TeamMemberFilter) (*memberdomain.TeamMemberEntity, error) {
	return nil, nil
}
func (s *onboardingMemberDomainRepoStub) FindByID(context.Context, uuid.UUID, uuid.UUID) (*memberdomain.TeamMemberEntity, error) {
	return nil, nil
}
func (s *onboardingMemberDomainRepoStub) FindManyByWorkspaceID(context.Context, uuid.UUID) ([]*memberdomain.TeamMemberEntity, error) {
	return nil, nil
}
func (s *onboardingMemberDomainRepoStub) FindManyByUserID(context.Context, uuid.UUID, uuid.UUID) ([]*memberdomain.TeamMemberEntity, error) {
	return nil, nil
}
func (s *onboardingMemberDomainRepoStub) FindMembersByCommunicationID(context.Context, uuid.UUID, string) ([]*memberdomain.TeamMemberEntity, error) {
	return nil, nil
}
func (s *onboardingMemberDomainRepoStub) CountByUser(context.Context, uuid.UUID, uuid.UUID, *bool) (int, error) {
	return 0, nil
}
func (s *onboardingMemberDomainRepoStub) CountTeamMembers(context.Context, uuid.UUID, uuid.UUID) (int, error) {
	return 0, nil
}
func (s *onboardingMemberDomainRepoStub) FindManyByOrganizationID(context.Context, uuid.UUID, []string) ([]*memberdomain.TeamMemberEntity, error) {
	return nil, nil
}
func (s *onboardingMemberDomainRepoStub) Create(_ context.Context, entity *memberdomain.TeamMemberEntity) (*memberdomain.TeamMemberEntity, error) {
	s.created = append(s.created, entity)
	return entity, nil
}
func (s *onboardingMemberDomainRepoStub) Update(context.Context, memberdomain.TeamMemberFilter, *memberdomain.TeamMemberEntity) (*memberdomain.TeamMemberEntity, error) {
	return nil, nil
}
func (s *onboardingMemberDomainRepoStub) Delete(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
	return nil
}
func (s *onboardingMemberDomainRepoStub) DeleteMembers(context.Context, uuid.UUID, []uuid.UUID) error {
	return nil
}

func TestTeamController_InviteTeamMembers_AutoResolvesTeamWhenOmitted(t *testing.T) {
	wsID := uuid.New()
	teamRepo := &onboardingTeamStubRepo{}
	memberRepo := &onboardingMemberDomainRepoStub{}

	ctrl := NewTeamController(teamRepo).WithUseCases(
		nil,
		nil,
		nil,
		memberusecases.NewCreateOrUpdateTeamMembersUseCase(memberRepo),
		nil,
		nil,
		nil,
	)

	r := ctrl.TeamMembersRoutes()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"members":[{"email":"teammate@example.com","role":"member","name":"Teammate"}]}`))
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"Engineering"}, teamRepo.createdNames)
	require.Len(t, memberRepo.created, 1)
	assert.Equal(t, teamRepo.teams[0].ID, memberRepo.created[0].TeamID)
	assert.Equal(t, "teammate@example.com", memberRepo.created[0].Email)
}

type onboardingWorkspaceSwitchStub struct {
	switchedUserID uuid.UUID
	switchedEmail  string
	switchedWs     *models.Workspace
	plainCreated   bool
}

func (s *onboardingWorkspaceSwitchStub) CreateWorkspace(context.Context, *models.Workspace) error {
	s.plainCreated = true
	return nil
}
func (s *onboardingWorkspaceSwitchStub) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	return &models.Workspace{ID: id, Name: "Stub"}, nil
}
func (s *onboardingWorkspaceSwitchStub) GetCockpitMetrics(context.Context, uuid.UUID) (*models.CockpitMetrics, error) {
	return &models.CockpitMetrics{}, nil
}
func (s *onboardingWorkspaceSwitchStub) CreateAndSwitchWorkspaceForUser(_ context.Context, ws *models.Workspace, userID uuid.UUID, email string) error {
	s.switchedWs = ws
	s.switchedUserID = userID
	s.switchedEmail = email
	return nil
}

func TestWorkspaceController_CreateWorkspace_InvokesSwitchCreator(t *testing.T) {
	userID := uuid.New()
	oldWsID := uuid.New()
	repo := &onboardingWorkspaceSwitchStub{}
	ctrl := NewWorkspaceController(repo)

	r := ctrl.Routes()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"Fresh Team Workspace","slug":"fresh-team-ws"}`))
	ctx := auth.WithAccountContext(req.Context(), &models.AccountProfile{
		ID:          userID,
		WorkspaceID: oldWsID,
		Email:       "founder@example.com",
		Role:        models.RoleOwner,
	})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.False(t, repo.plainCreated, "authenticated workspace creation should bind and switch via CreateAndSwitchWorkspaceForUser")
	require.NotNil(t, repo.switchedWs)
	assert.Equal(t, userID, repo.switchedUserID)
	assert.Equal(t, "founder@example.com", repo.switchedEmail)
	assert.Equal(t, "Fresh Team Workspace", repo.switchedWs.Name)
	assert.Equal(t, "fresh-team-ws", repo.switchedWs.Slug)
}
