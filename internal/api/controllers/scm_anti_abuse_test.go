package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type antiAbuseControllerRepo struct {
	stubGitHubAppRepo
	claimed       map[string]uuid.UUID
	ineligibleWS  map[uuid.UUID]bool
	usersByEmail  map[string]*database.UserRecord
	failNextStart bool
}

func newAntiAbuseControllerRepo() *antiAbuseControllerRepo {
	return &antiAbuseControllerRepo{
		claimed:      make(map[string]uuid.UUID),
		ineligibleWS: make(map[uuid.UUID]bool),
		usersByEmail: make(map[string]*database.UserRecord),
	}
}

func (r *antiAbuseControllerRepo) UpsertGitHubAppInstallationWithAccount(
	_ context.Context,
	wsID uuid.UUID,
	accountName, externalAccountID string,
	installationID int64,
	repoCount int,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.connections {
		if c.Provider == models.ProviderGitHub && c.IsConnected && c.WorkspaceID != wsID {
			if (installationID > 0 && c.InstallationID == installationID) ||
				(externalAccountID != "" && c.ExternalAccountID == externalAccountID) {
				return &database.SCMConflictError{
					BaseErr:       database.ErrSCMAlreadyConnectedOtherWorkspace,
					Provider:      "github",
					ResourceType:  "installation",
					WorkspaceID:   c.WorkspaceID,
					WorkspaceName: "First Workspace",
				}
			}
		}
	}
	conn := models.IntegrationConnection{
		ID:                uuid.New(),
		WorkspaceID:       wsID,
		Provider:          models.ProviderGitHub,
		AccountName:       accountName,
		ExternalAccountID: externalAccountID,
		AuthType:          "app",
		InstallationID:    installationID,
		IsConnected:       true,
		RepoCount:         repoCount,
		CreatedAt:         time.Now().UTC(),
		UpdatedAt:         time.Now().UTC(),
	}
	for i := range r.connections {
		if r.connections[i].WorkspaceID == wsID && r.connections[i].Provider == models.ProviderGitHub {
			r.connections[i] = conn
			return nil
		}
	}
	r.connections = append(r.connections, conn)
	return nil
}

func (r *antiAbuseControllerRepo) UpsertIntegrationConnectionWithAccount(
	_ context.Context,
	wsID uuid.UUID,
	provider models.SCMProvider,
	accountName, externalAccountID, tokenPlain, _ string,
	isConnected bool,
	repoCount int,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if isConnected && externalAccountID != "" {
		for _, c := range r.connections {
			if c.Provider == provider && c.IsConnected && c.WorkspaceID != wsID && c.ExternalAccountID == externalAccountID {
				return &database.SCMConflictError{
					BaseErr:       database.ErrSCMAlreadyConnectedOtherWorkspace,
					Provider:      string(provider),
					ResourceType:  "account",
					WorkspaceID:   c.WorkspaceID,
					WorkspaceName: "First Workspace",
				}
			}
		}
	}
	conn := models.IntegrationConnection{
		ID:                uuid.New(),
		WorkspaceID:       wsID,
		Provider:          provider,
		AccountName:       accountName,
		ExternalAccountID: externalAccountID,
		AuthType:          "token",
		IsConnected:       isConnected,
		AccessTokenEnc:    tokenPlain,
		RepoCount:         repoCount,
		CreatedAt:         time.Now().UTC(),
		UpdatedAt:         time.Now().UTC(),
	}
	for i := range r.connections {
		if r.connections[i].WorkspaceID == wsID && r.connections[i].Provider == provider {
			r.connections[i] = conn
			return nil
		}
	}
	r.connections = append(r.connections, conn)
	return nil
}

func (r *antiAbuseControllerRepo) DeleteIntegrationConnection(_ context.Context, wsID uuid.UUID, provider models.SCMProvider) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.connections[:0]
	for _, c := range r.connections {
		if c.WorkspaceID == wsID && c.Provider == provider {
			continue
		}
		out = append(out, c)
	}
	r.connections = out
	return nil
}

func (r *antiAbuseControllerRepo) UntrackAllRepositories(_ context.Context, wsID uuid.UUID, provider models.SCMProvider) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.tracked[:0]
	for _, tr := range r.tracked {
		if tr.WorkspaceID == wsID && tr.Provider == provider {
			continue
		}
		out = append(out, tr)
	}
	r.tracked = out
	return nil
}

func (r *antiAbuseControllerRepo) TrackRepository(_ context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, tr := range r.tracked {
		if tr.Provider == provider && tr.ExternalID == externalID && tr.IsActive && tr.WorkspaceID != wsID {
			return nil, &database.SCMConflictError{
				BaseErr:       database.ErrRepositoryTrackedOtherWorkspace,
				Provider:      string(provider),
				ResourceType:  "repository",
				WorkspaceID:   tr.WorkspaceID,
				WorkspaceName: "First Workspace",
			}
		}
	}
	tr := models.TrackedRepository{
		ID:            uuid.New(),
		WorkspaceID:   wsID,
		Provider:      provider,
		ExternalID:    externalID,
		NamespacePath: namespacePath,
		DefaultBranch: defaultBranch,
		IsActive:      true,
	}
	r.tracked = append(r.tracked, tr)
	_, _, _ = r.claimTrialSCMIdentitiesLocked(wsID, []database.SCMIdentityClaim{
		{Provider: string(provider), IdentityType: "repository", ExternalID: externalID},
	})
	return &tr, nil
}

func (r *antiAbuseControllerRepo) ClaimTrialSCMIdentities(_ context.Context, wsID uuid.UUID, claims []database.SCMIdentityClaim) (bool, uuid.UUID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.claimTrialSCMIdentitiesLocked(wsID, claims)
}

func (r *antiAbuseControllerRepo) claimTrialSCMIdentitiesLocked(wsID uuid.UUID, claims []database.SCMIdentityClaim) (bool, uuid.UUID, error) {
	eligible := true
	prior := uuid.Nil
	for _, c := range claims {
		if c.ExternalID == "" {
			continue
		}
		key := fmt.Sprintf("%s|%s|%s", c.Provider, c.IdentityType, c.ExternalID)
		if owner, exists := r.claimed[key]; exists {
			if owner != wsID {
				eligible = false
				if prior == uuid.Nil {
					prior = owner
				}
			}
			continue
		}
		r.claimed[key] = wsID
	}
	if !eligible {
		r.ineligibleWS[wsID] = true
	}
	return eligible, prior, nil
}

func TestGitHubInstallationConflictAndDisconnectNoTrialReset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"ghu_user_token","token_type":"bearer"}`))
		case "/user":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":424242,"login":"alice-gh"}`))
		case "/user/installations":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"installations":[{"id":99887766}]}`))
		case "/app/installations/99887766":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":99887766,"account":{"id":555000,"login":"alice-org"}}`))
		case "/app/installations/99887766/access_tokens":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_install_tok"}`))
		case "/installation/repositories":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total_count":1,"repositories":[{"id":888111,"full_name":"alice-org/app","default_branch":"main"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	rotator, err := platformgithub.NewAppTokenRotator("5958003", testRSAKeyPEM(t))
	require.NoError(t, err)
	targetURL, _ := url.Parse(srv.URL)
	proxyClient := &http.Client{
		Transport: &rewriteHostTransport{target: targetURL, inner: srv.Client().Transport},
	}
	rotator.SetHTTPClient(proxyClient)

	oauthSvc := oauth.NewOAuthService(
		oauth.ProviderConfig{
			ClientID:     "app-client-id",
			ClientSecret: "app-client-secret",
			TokenURL:     srv.URL + "/login/oauth/access_token",
		},
		oauth.ProviderConfig{},
	)
	oauthSvc.SetHTTPClient(srv.Client())

	repo := newAntiAbuseControllerRepo()
	ctrl := NewGitHubController(repo)
	ctrl.githubAPIBase = srv.URL
	ctrl.httpClient = srv.Client()
	ctrl.SetAppIntegrationDeps(oauthSvc, rotator, "app-client-id", "app-client-secret")
	router := ctrl.Routes()

	ws1 := uuid.New()
	ws2 := uuid.New()

	link := func(ws uuid.UUID) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"installation_id": 99887766,
			"code":            "oauth-code",
			"setup_action":    "install",
		})
		req := httptest.NewRequest(http.MethodPost, "/installation", bytes.NewReader(body))
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), ws))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Gmail #1 links installation 99887766 -> 200 OK & trialEligible=true.
	rec1 := link(ws1)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	var body1 map[string]any
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &body1))
	assert.Equal(t, true, body1["trialEligible"])
	repo.mu.Lock()
	ws1Ineligible := repo.ineligibleWS[ws1]
	repo.mu.Unlock()
	assert.False(t, ws1Ineligible)

	// 2. While Gmail #1 is still connected, Gmail #2 attempts to link same installation -> 409 Conflict.
	rec2Conflict := link(ws2)
	require.Equal(t, http.StatusConflict, rec2Conflict.Code, rec2Conflict.Body.String())

	// 3. Gmail #1 disconnects GitHub -> Gmail #2 can link the installation, BUT gets trialEligible=false and ws2 is marked ineligible.
	require.NoError(t, repo.DeleteIntegrationConnection(context.Background(), ws1, models.ProviderGitHub))
	require.NoError(t, repo.UntrackAllRepositories(context.Background(), ws1, models.ProviderGitHub))

	rec2AfterDisconnect := link(ws2)
	require.Equal(t, http.StatusOK, rec2AfterDisconnect.Code, rec2AfterDisconnect.Body.String())
	var body2 map[string]any
	require.NoError(t, json.Unmarshal(rec2AfterDisconnect.Body.Bytes(), &body2))
	assert.Equal(t, false, body2["trialEligible"])
	repo.mu.Lock()
	ws2Ineligible := repo.ineligibleWS[ws2]
	repo.mu.Unlock()
	assert.True(t, ws2Ineligible, "second Gmail workspace connecting same GitHub must lose free trial eligibility")
}

func TestCodeManagementTrackRepositoryReturns409OnActiveCrossWorkspaceConflict(t *testing.T) {
	repo := newAntiAbuseControllerRepo()
	ctrl := NewCodeManagementController(repo)
	router := ctrl.Routes()

	ws1 := uuid.New()
	ws2 := uuid.New()

	track := func(ws uuid.UUID) *httptest.ResponseRecorder {
		body := []byte(`{"provider":"github","external_id":"90001","namespace_path":"acme/api","default_branch":"main"}`)
		req := httptest.NewRequest(http.MethodPost, "/track", bytes.NewReader(body))
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), ws))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	r1 := track(ws1)
	require.Equal(t, http.StatusCreated, r1.Code, r1.Body.String())

	r2 := track(ws2)
	require.Equal(t, http.StatusConflict, r2.Code, r2.Body.String())
	assert.Contains(t, r2.Body.String(), "REPOSITORY_ALREADY_TRACKED")
}

func TestOAuthCallbackRateLimitsNewAccountSignupsByIPAndDeduplicatesSCMIdentity(t *testing.T) {
	userIdx := 0
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"gho_tok","token_type":"bearer"}`))
		case "/user":
			userIdx++
			w.Header().Set("Content-Type", "application/json")
			// Same GitHub numeric user ID 777 across distinct Gmails
			_, _ = w.Write([]byte(fmt.Sprintf(`{"id":777,"login":"multi-gmail","name":"Test User","email":"gmail%d@gmail.com"}`, userIdx)))
		case "/emails":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`[{"email":"gmail%d@gmail.com","primary":true,"verified":true}]`, userIdx)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer oauthSrv.Close()

	authSvc := auth.NewAuthenticator("test-secret-0123456789abcdef0123456789")
	oauthSvc := oauth.NewOAuthService(
		oauth.ProviderConfig{
			ClientID:     "cid",
			ClientSecret: "csec",
			TokenURL:     oauthSrv.URL + "/token",
			UserURL:      oauthSrv.URL + "/user",
			EmailURL:     oauthSrv.URL + "/emails",
		},
		oauth.ProviderConfig{},
	)
	oauthSvc.SetHTTPClient(oauthSrv.Client())

	baseRepo := &mockAuthOAuthRepo{antiAbuse: newAntiAbuseControllerRepo()}
	ctrl := NewAuthController(authSvc, baseRepo)
	ctrl.SetOAuthService(oauthSvc)
	// Tighten signup rate limit to capacity=2 per IP for deterministic verification.
	ctrl.SetRegisterRateLimiter(limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
		Capacity:          2,
		RefillRatePerSec:  0.0001,
		ExpirationTimeout: time.Hour,
	}))

	postCallback := func() *httptest.ResponseRecorder {
		state, _, _, err := ctrl.oauthStateStore.GeneratePKCEWithLink(oauth.ProviderGitHub, "", "", "", "")
		require.NoError(t, err)
		body, _ := json.Marshal(map[string]string{"code": "code123", "state": state})
		req := httptest.NewRequest(http.MethodPost, "/oauth/github/callback", bytes.NewReader(body))
		req.RemoteAddr = "203.0.113.50:4444"
		req.AddCookie(&http.Cookie{Name: "scandrix_oauth_state", Value: ctrl.oauthStateStore.Bind(state)})
		rec := httptest.NewRecorder()
		ctrl.Routes().ServeHTTP(rec, req)
		return rec
	}

	// Attempt 1 (gmail1@gmail.com) -> 200 OK
	res1 := postCallback()
	require.Equal(t, http.StatusOK, res1.Code, res1.Body.String())
	// Attempt 2 (gmail2@gmail.com) -> 200 OK, and same GitHub ID 777 triggers claim deduplication on ws2
	res2 := postCallback()
	require.Equal(t, http.StatusOK, res2.Code, res2.Body.String())
	assert.Len(t, baseRepo.antiAbuse.ineligibleWS, 1, "second Gmail claiming same GitHub user must be marked ineligible")

	// Attempt 3 from same IP (gmail3@gmail.com) -> 429 Too Many Requests
	res3 := postCallback()
	require.Equal(t, http.StatusTooManyRequests, res3.Code, res3.Body.String())
}

type mockAuthOAuthRepo struct {
	antiAbuse *antiAbuseControllerRepo
	users     map[string]*database.UserRecord
}

func (m *mockAuthOAuthRepo) UpsertIntegrationConnection(_ context.Context, _ uuid.UUID, _ models.SCMProvider, _, _ string, _ bool, _ int) error {
	return nil
}

func (m *mockAuthOAuthRepo) GetUserByEmail(_ context.Context, email string) (*database.UserRecord, error) {
	if m.users != nil {
		if u, ok := m.users[email]; ok {
			return u, nil
		}
	}
	return nil, fmt.Errorf("not found")
}

func (m *mockAuthOAuthRepo) UpdateUserPassword(context.Context, string, string) error { return nil }
func (m *mockAuthOAuthRepo) TouchAccountActivity(context.Context, uuid.UUID, string) error {
	return nil
}
func (m *mockAuthOAuthRepo) CreateRefreshToken(context.Context, uuid.UUID, string, time.Time) error {
	return nil
}
func (m *mockAuthOAuthRepo) CreateWorkspaceWithUser(_ context.Context, ws *models.Workspace, userEmail, passwordHash, role, _ string) (*database.UserRecord, error) {
	if m.users == nil {
		m.users = make(map[string]*database.UserRecord)
	}
	wsID := ws.ID
	u := &database.UserRecord{
		UUID:           uuid.New(),
		Email:          userEmail,
		Password:       passwordHash,
		Role:           role,
		Status:         "active",
		OrganizationID: &wsID,
	}
	m.users[userEmail] = u
	return u, nil
}
func (m *mockAuthOAuthRepo) UpdateUserStatus(context.Context, uuid.UUID, string) error { return nil }
func (m *mockAuthOAuthRepo) ConfirmUserEmail(context.Context, uuid.UUID, string) error { return nil }
func (m *mockAuthOAuthRepo) GetRefreshToken(context.Context, string) (*database.RefreshTokenRecord, error) {
	return nil, nil
}
func (m *mockAuthOAuthRepo) InvalidateAllUserRefreshTokens(context.Context, uuid.UUID) error {
	return nil
}
func (m *mockAuthOAuthRepo) MarkRefreshTokenUsed(context.Context, string) error { return nil }
func (m *mockAuthOAuthRepo) GetUserByID(context.Context, uuid.UUID) (*database.UserRecord, error) {
	return nil, nil
}
func (m *mockAuthOAuthRepo) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	return &models.Workspace{ID: id, Name: "Test WS"}, nil
}
func (m *mockAuthOAuthRepo) GetTeamByID(context.Context, uuid.UUID, uuid.UUID) (*models.Team, error) {
	return nil, nil
}
func (m *mockAuthOAuthRepo) ListTeams(context.Context, uuid.UUID) ([]models.Team, error) {
	return nil, nil
}
func (m *mockAuthOAuthRepo) GetOrganizationByEmailDomain(context.Context, string) (*uuid.UUID, error) {
	return nil, nil
}
func (m *mockAuthOAuthRepo) RevokeAccessTokensUpTo(context.Context, uuid.UUID, int64) error {
	return nil
}
func (m *mockAuthOAuthRepo) IsAccessTokenRevoked(context.Context, uuid.UUID, int64) (bool, error) {
	return false, nil
}
func (m *mockAuthOAuthRepo) RotateRefreshTokenSession(context.Context, string, string, time.Time) (*database.UserRecord, error) {
	return nil, nil
}
func (m *mockAuthOAuthRepo) UpsertIntegrationConnectionWithAccount(
	ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, externalAccountID, tokenPlain, secretPlain string, isConnected bool, repoCount int,
) error {
	return m.antiAbuse.UpsertIntegrationConnectionWithAccount(ctx, wsID, provider, accountName, externalAccountID, tokenPlain, secretPlain, isConnected, repoCount)
}
func (m *mockAuthOAuthRepo) ClaimTrialSCMIdentities(ctx context.Context, wsID uuid.UUID, claims []database.SCMIdentityClaim) (bool, uuid.UUID, error) {
	return m.antiAbuse.ClaimTrialSCMIdentities(ctx, wsID, claims)
}
