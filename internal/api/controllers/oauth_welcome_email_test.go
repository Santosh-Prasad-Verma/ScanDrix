package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type spyOAuthWelcomeMailer struct {
	*mailer.NoopSender
	mu           sync.Mutex
	welcomeTo    []string
	welcomeNames []string
	welcomeURLs  []string
	trialTo      []string
}

func newSpyOAuthWelcomeMailer() *spyOAuthWelcomeMailer {
	return &spyOAuthWelcomeMailer{NoopSender: mailer.NewNoopSender()}
}

func (s *spyOAuthWelcomeMailer) SendNewUserWelcomeEmail(_ context.Context, recipientEmail, recipientName, dashboardURL string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.welcomeTo = append(s.welcomeTo, recipientEmail)
	s.welcomeNames = append(s.welcomeNames, recipientName)
	s.welcomeURLs = append(s.welcomeURLs, dashboardURL)
	return nil
}

func (s *spyOAuthWelcomeMailer) SendTrialStartedEmail(_ context.Context, recipientEmail string, _ templates.TrialStartedDetails) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trialTo = append(s.trialTo, recipientEmail)
	return nil
}

type oauthEmailFlowRepoStub struct {
	mu                sync.Mutex
	usersByEmail      map[string]*database.UserRecord
	usersByID         map[uuid.UUID]*database.UserRecord
	workspaces        map[uuid.UUID]*models.Workspace
	ineligibleWS      map[uuid.UUID]bool
	claimedEmailSent  map[uuid.UUID]bool
	markSCMIneligible bool
}

func newOAuthEmailFlowRepoStub() *oauthEmailFlowRepoStub {
	return &oauthEmailFlowRepoStub{
		usersByEmail:     make(map[string]*database.UserRecord),
		usersByID:        make(map[uuid.UUID]*database.UserRecord),
		workspaces:       make(map[uuid.UUID]*models.Workspace),
		ineligibleWS:     make(map[uuid.UUID]bool),
		claimedEmailSent: make(map[uuid.UUID]bool),
	}
}

func (r *oauthEmailFlowRepoStub) GetUserByEmail(_ context.Context, email string) (*database.UserRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.usersByEmail[email]
	if !ok {
		return nil, errors.New("not found")
	}
	cp := *u
	return &cp, nil
}
func (r *oauthEmailFlowRepoStub) UpdateUserPassword(context.Context, string, string) error {
	return nil
}
func (r *oauthEmailFlowRepoStub) TouchAccountActivity(context.Context, uuid.UUID, string) error {
	return nil
}
func (r *oauthEmailFlowRepoStub) CreateRefreshToken(context.Context, uuid.UUID, string, time.Time) error {
	return nil
}
func (r *oauthEmailFlowRepoStub) CreateWorkspaceWithUser(_ context.Context, ws *models.Workspace, userEmail, passwordHash, role, displayName string) (*database.UserRecord, error) {
	return r.CreateWorkspaceWithUserAndStatus(context.Background(), ws, userEmail, passwordHash, role, displayName, "active")
}
func (r *oauthEmailFlowRepoStub) CreateWorkspaceWithUserAndStatus(_ context.Context, ws *models.Workspace, userEmail, passwordHash, role, _ string, initialStatus string) (*database.UserRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.usersByEmail[userEmail]; exists {
		return nil, database.ErrDuplicateEmail
	}
	r.workspaces[ws.ID] = ws
	uid := uuid.New()
	wsIDCopy := ws.ID
	rec := &database.UserRecord{
		UUID:           uid,
		Email:          userEmail,
		Password:       passwordHash,
		Role:           role,
		Status:         initialStatus,
		OrganizationID: &wsIDCopy,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	r.usersByEmail[userEmail] = rec
	r.usersByID[uid] = rec
	cp := *rec
	return &cp, nil
}
func (r *oauthEmailFlowRepoStub) UpdateUserStatus(_ context.Context, userUUID uuid.UUID, status string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if u, ok := r.usersByID[userUUID]; ok {
		u.Status = status
	}
	return nil
}
func (r *oauthEmailFlowRepoStub) ConfirmUserEmail(_ context.Context, userID uuid.UUID, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if u, ok := r.usersByID[userID]; ok {
		u.Status = "active"
	}
	return nil
}
func (r *oauthEmailFlowRepoStub) GetRefreshToken(context.Context, string) (*database.RefreshTokenRecord, error) {
	return nil, errors.New("not found")
}
func (r *oauthEmailFlowRepoStub) InvalidateAllUserRefreshTokens(context.Context, uuid.UUID) error {
	return nil
}
func (r *oauthEmailFlowRepoStub) MarkRefreshTokenUsed(context.Context, string) error { return nil }
func (r *oauthEmailFlowRepoStub) GetUserByID(_ context.Context, userUUID uuid.UUID) (*database.UserRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.usersByID[userUUID]
	if !ok {
		return nil, errors.New("not found")
	}
	cp := *u
	return &cp, nil
}
func (r *oauthEmailFlowRepoStub) UpsertIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider, string, string, bool, int) error {
	return nil
}
func (r *oauthEmailFlowRepoStub) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ws, ok := r.workspaces[id]; ok {
		return ws, nil
	}
	return &models.Workspace{ID: id, Name: "Test WS", Status: models.TenantStatusActive}, nil
}
func (r *oauthEmailFlowRepoStub) GetTeamByID(context.Context, uuid.UUID, uuid.UUID) (*models.Team, error) {
	return nil, nil
}
func (r *oauthEmailFlowRepoStub) ListTeams(context.Context, uuid.UUID) ([]models.Team, error) {
	return nil, nil
}
func (r *oauthEmailFlowRepoStub) GetOrganizationByEmailDomain(context.Context, string) (*uuid.UUID, error) {
	return nil, nil
}
func (r *oauthEmailFlowRepoStub) RevokeAccessTokensUpTo(context.Context, uuid.UUID, int64) error {
	return nil
}
func (r *oauthEmailFlowRepoStub) IsAccessTokenRevoked(context.Context, uuid.UUID, int64) (bool, error) {
	return false, nil
}
func (r *oauthEmailFlowRepoStub) RotateRefreshTokenSession(context.Context, string, string, time.Time) (*database.UserRecord, error) {
	return nil, errors.New("unsupported")
}
func (r *oauthEmailFlowRepoStub) HasWorkspaceVerifiedBYOK(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}
func (r *oauthEmailFlowRepoStub) ClaimTrialSCMIdentities(_ context.Context, wsID uuid.UUID, _ []database.SCMIdentityClaim) (bool, uuid.UUID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.markSCMIneligible {
		r.ineligibleWS[wsID] = true
		return true, uuid.New(), nil
	}
	return false, uuid.Nil, nil
}
func (r *oauthEmailFlowRepoStub) StartWorkspaceTrial(_ context.Context, wsID uuid.UUID, planTier string, _ int, baseCredits float64, byok bool) (*database.WorkspaceTrialState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ineligibleWS[wsID] {
		return &database.WorkspaceTrialState{
			Valid:              false,
			SubscriptionStatus: "ineligible",
			PlanType:           planTier,
		}, nil
	}
	return &database.WorkspaceTrialState{
		Valid:                       true,
		SubscriptionStatus:          "trial",
		PlanType:                    planTier,
		BYOK:                        byok,
		TrialEnd:                    time.Now().UTC().Add(14 * 24 * time.Hour).Format(time.RFC3339),
		TrialReviewCreditsTotal:     baseCredits,
		TrialReviewCreditsRemaining: baseCredits,
	}, nil
}
func (r *oauthEmailFlowRepoStub) MarkWorkspaceTrialStartedEmailSent(_ context.Context, wsID uuid.UUID) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.claimedEmailSent[wsID] {
		return false, nil
	}
	r.claimedEmailSent[wsID] = true
	return true, nil
}

func TestOAuthCallbackDispatchesWelcomeAndTrialEmailsForNewAndActivatedUsers(t *testing.T) {
	t.Run("Google new signup sends welcome and trial started emails once", func(t *testing.T) {
		googleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/token":
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "g_tok", "token_type": "Bearer"})
			case "/userinfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sub":            "google-sub-123",
					"email":          "priya@acme.dev",
					"email_verified": true,
					"name":           "Priya Sharma",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer googleSrv.Close()

		repo := newOAuthEmailFlowRepoStub()
		spy := newSpyOAuthWelcomeMailer()
		oauthSvc := oauth.NewOAuthService(oauth.ProviderConfig{}, oauth.ProviderConfig{}).
			WithGoogle(oauth.ProviderConfig{
				ClientID:     "g-id",
				ClientSecret: "g-sec",
				AuthURL:      googleSrv.URL + "/auth",
				TokenURL:     googleSrv.URL + "/token",
				UserURL:      googleSrv.URL + "/userinfo",
				RedirectURI:  "https://api.scandrix.dev/api/v1/auth/oauth/google/callback",
			})
		oauthSvc.SetHTTPClient(googleSrv.Client())

		ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-minimum-32-chars!!"), repo)
		ctrl.SetOAuthService(oauthSvc)
		ctrl.SetMailer(spy)
		ctrl.SetAppBaseURL("https://app.scandrix.dev")

		r := chi.NewRouter()
		r.Post("/oauth/{provider}/callback", ctrl.handleOAuthCallback)

		state1, _, _, err := ctrl.oauthStateStore.GeneratePKCE(oauth.ProviderGoogle)
		require.NoError(t, err)
		rec1 := httptest.NewRecorder()
		req1 := httptest.NewRequest(http.MethodPost, "/oauth/google/callback", jsonReader(map[string]string{"code": "code1", "state": state1}))
		req1.Header.Set("Content-Type", "application/json")
		req1.AddCookie(&http.Cookie{Name: "scandrix_oauth_state", Value: ctrl.oauthStateStore.Bind(state1)})
		r.ServeHTTP(rec1, req1)

		require.Equal(t, http.StatusOK, rec1.Code)
		require.Equal(t, []string{"priya@acme.dev"}, spy.welcomeTo)
		require.Equal(t, []string{"Priya Sharma"}, spy.welcomeNames)
		require.Equal(t, []string{"https://app.scandrix.dev/dashboard"}, spy.welcomeURLs)
		require.Equal(t, []string{"priya@acme.dev"}, spy.trialTo)

		// Second OAuth sign-in for same active account should NOT duplicate welcome/trial emails.
		state2, _, _, err := ctrl.oauthStateStore.GeneratePKCE(oauth.ProviderGoogle)
		require.NoError(t, err)
		rec2 := httptest.NewRecorder()
		req2 := httptest.NewRequest(http.MethodPost, "/oauth/google/callback", jsonReader(map[string]string{"code": "code2", "state": state2}))
		req2.Header.Set("Content-Type", "application/json")
		req2.AddCookie(&http.Cookie{Name: "scandrix_oauth_state", Value: ctrl.oauthStateStore.Bind(state2)})
		r.ServeHTTP(rec2, req2)

		require.Equal(t, http.StatusOK, rec2.Code)
		require.Len(t, spy.welcomeTo, 1)
		require.Len(t, spy.trialTo, 1)
	})

	t.Run("Pending email user activated via GitHub OAuth receives welcome and trial emails", func(t *testing.T) {
		ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/token":
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "gh_tok", "token_type": "bearer"})
			case "/user":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 9001, "login": "arjun", "name": "Arjun Nair"})
			case "/user/emails":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"email": "arjun@acme.dev", "primary": true, "verified": true}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer ghSrv.Close()

		repo := newOAuthEmailFlowRepoStub()
		ws := &models.Workspace{ID: uuid.New(), Slug: "arjun-ws", Name: "Arjun WS", Status: models.TenantStatusActive}
		_, err := repo.CreateWorkspaceWithUserAndStatus(context.Background(), ws, "arjun@acme.dev", "hash", "owner", "Arjun", "pending_email")
		require.NoError(t, err)

		spy := newSpyOAuthWelcomeMailer()
		oauthSvc := oauth.NewOAuthService(oauth.ProviderConfig{
			ClientID:     "gh-id",
			ClientSecret: "gh-sec",
			AuthURL:      ghSrv.URL + "/auth",
			TokenURL:     ghSrv.URL + "/token",
			UserURL:      ghSrv.URL + "/user",
			EmailURL:     ghSrv.URL + "/user/emails",
		}, oauth.ProviderConfig{})
		oauthSvc.SetHTTPClient(ghSrv.Client())

		ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-minimum-32-chars!!"), repo)
		ctrl.SetOAuthService(oauthSvc)
		ctrl.SetMailer(spy)
		ctrl.SetAppBaseURL("https://app.scandrix.dev")

		r := chi.NewRouter()
		r.Post("/oauth/{provider}/callback", ctrl.handleOAuthCallback)

		state, _, _, err := ctrl.oauthStateStore.GeneratePKCE(oauth.ProviderGitHub)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/oauth/github/callback", jsonReader(map[string]string{"code": "gh_code", "state": state}))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "scandrix_oauth_state", Value: ctrl.oauthStateStore.Bind(state)})
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, []string{"arjun@acme.dev"}, spy.welcomeTo)
		require.Equal(t, []string{"Arjun Nair"}, spy.welcomeNames)
		require.Equal(t, []string{"arjun@acme.dev"}, spy.trialTo)
	})

	t.Run("Recycled SCM account still gets welcome email while trial claim stays blocked", func(t *testing.T) {
		ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/token":
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "gh_tok", "token_type": "bearer"})
			case "/user":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 7777, "login": "repeatdev", "name": "Repeat Dev"})
			case "/user/emails":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"email": "repeat@acme.dev", "primary": true, "verified": true}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer ghSrv.Close()

		repo := newOAuthEmailFlowRepoStub()
		repo.markSCMIneligible = true

		spy := newSpyOAuthWelcomeMailer()
		oauthSvc := oauth.NewOAuthService(oauth.ProviderConfig{
			ClientID:     "gh-id",
			ClientSecret: "gh-sec",
			AuthURL:      ghSrv.URL + "/auth",
			TokenURL:     ghSrv.URL + "/token",
			UserURL:      ghSrv.URL + "/user",
			EmailURL:     ghSrv.URL + "/user/emails",
		}, oauth.ProviderConfig{})
		oauthSvc.SetHTTPClient(ghSrv.Client())

		ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-minimum-32-chars!!"), repo)
		ctrl.SetOAuthService(oauthSvc)
		ctrl.SetMailer(spy)
		ctrl.SetAppBaseURL("https://app.scandrix.dev")

		r := chi.NewRouter()
		r.Post("/oauth/{provider}/callback", ctrl.handleOAuthCallback)

		state, _, _, err := ctrl.oauthStateStore.GeneratePKCE(oauth.ProviderGitHub)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/oauth/github/callback", jsonReader(map[string]string{"code": "gh_code", "state": state}))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "scandrix_oauth_state", Value: ctrl.oauthStateStore.Bind(state)})
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, []string{"repeat@acme.dev"}, spy.welcomeTo)
		require.Empty(t, spy.trialTo)
	})
}
