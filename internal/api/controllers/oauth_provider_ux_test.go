package controllers

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/auth/sso"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type oauthTestRepoStub struct {
	createdWsID       uuid.UUID
	createdUser       *database.UserRecord
	startedTrialWsID  uuid.UUID
	startedTrialEmail string
	startedTrialPlan  string
	startedTrialCount int
}

func (s *oauthTestRepoStub) GetUserByEmail(_ context.Context, _ string) (*database.UserRecord, error) {
	return nil, errors.New("not found")
}
func (s *oauthTestRepoStub) UpdateUserPassword(context.Context, string, string) error { return nil }
func (s *oauthTestRepoStub) TouchAccountActivity(context.Context, uuid.UUID, string) error {
	return nil
}
func (s *oauthTestRepoStub) CreateRefreshToken(context.Context, uuid.UUID, string, time.Time) error {
	return nil
}
func (s *oauthTestRepoStub) CreateWorkspaceWithUser(_ context.Context, ws *models.Workspace, userEmail, passwordHash, role, _ string) (*database.UserRecord, error) {
	s.createdWsID = ws.ID
	uid := uuid.New()
	rec := &database.UserRecord{
		UUID:           uid,
		Email:          userEmail,
		Password:       passwordHash,
		Role:           role,
		Status:         "active",
		OrganizationID: &ws.ID,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	s.createdUser = rec
	return rec, nil
}
func (s *oauthTestRepoStub) UpdateUserStatus(context.Context, uuid.UUID, string) error { return nil }
func (s *oauthTestRepoStub) ConfirmUserEmail(context.Context, uuid.UUID, string) error {
	return nil
}
func (s *oauthTestRepoStub) GetRefreshToken(context.Context, string) (*database.RefreshTokenRecord, error) {
	return nil, errors.New("not found")
}
func (s *oauthTestRepoStub) InvalidateAllUserRefreshTokens(context.Context, uuid.UUID) error {
	return nil
}
func (s *oauthTestRepoStub) MarkRefreshTokenUsed(context.Context, string) error { return nil }
func (s *oauthTestRepoStub) GetUserByID(_ context.Context, _ uuid.UUID) (*database.UserRecord, error) {
	return s.createdUser, nil
}
func (s *oauthTestRepoStub) SaveAPIKey(context.Context, uuid.UUID, uuid.UUID, string, string, string, *time.Time) error {
	return nil
}
func (s *oauthTestRepoStub) UpsertIntegrationConnection(context.Context, uuid.UUID, models.SCMProvider, string, string, bool, int) error {
	return nil
}
func (s *oauthTestRepoStub) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	return &models.Workspace{ID: id, Name: "Test WS", Status: models.TenantStatusActive}, nil
}
func (s *oauthTestRepoStub) GetTeamByID(context.Context, uuid.UUID, uuid.UUID) (*models.Team, error) {
	return nil, nil
}
func (s *oauthTestRepoStub) ListTeams(context.Context, uuid.UUID) ([]models.Team, error) {
	return nil, nil
}
func (s *oauthTestRepoStub) GetOrganizationByEmailDomain(context.Context, string) (*uuid.UUID, error) {
	return nil, nil
}
func (s *oauthTestRepoStub) RevokeAccessTokensUpTo(context.Context, uuid.UUID, int64) error {
	return nil
}
func (s *oauthTestRepoStub) IsAccessTokenRevoked(context.Context, uuid.UUID, int64) (bool, error) {
	return false, nil
}
func (s *oauthTestRepoStub) RotateRefreshTokenSession(context.Context, string, string, time.Time) (*database.UserRecord, error) {
	return nil, errors.New("unsupported")
}
func (s *oauthTestRepoStub) StartComplimentaryTrial(_ context.Context, wsID uuid.UUID, email string, _ int, _ int64) (bool, error) {
	s.startedTrialWsID = wsID
	s.startedTrialEmail = email
	s.startedTrialCount++
	return true, nil
}
func (s *oauthTestRepoStub) HasWorkspaceVerifiedBYOK(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}
func (s *oauthTestRepoStub) StartWorkspaceTrial(_ context.Context, wsID uuid.UUID, planTier string, _ int, _ float64, _ bool) (*database.WorkspaceTrialState, error) {
	s.startedTrialWsID = wsID
	s.startedTrialPlan = planTier
	s.startedTrialCount++
	return &database.WorkspaceTrialState{}, nil
}
func (s *oauthTestRepoStub) MarkWorkspaceTrialStartedEmailSent(context.Context, uuid.UUID) (bool, error) {
	return true, nil
}

func TestOAuthProvidersAndCleanBrowserErrorRedirects(t *testing.T) {
	oauthSvc := oauth.NewOAuthService(
		oauth.ProviderConfig{ClientID: "gh-id", ClientSecret: "gh-secret"},
		oauth.ProviderConfig{},
		oauth.ProviderConfig{},
	).WithGoogle(oauth.ProviderConfig{
		ClientID:     "google-id",
		ClientSecret: "google-secret",
	})

	ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-minimum-32-chars!!"), nil)
	ctrl.SetOAuthService(oauthSvc)
	ctrl.SetAppBaseURL("https://app.scandrix.dev")

	r := chi.NewRouter()
	r.Mount("/auth", ctrl.Routes())

	// 1. /oauth/providers accurately reports configured vs unconfigured providers.
	reqProv := httptest.NewRequest(http.MethodGet, "/auth/oauth/providers", nil)
	recProv := httptest.NewRecorder()
	r.ServeHTTP(recProv, reqProv)
	require.Equal(t, http.StatusOK, recProv.Code)

	var provBody struct {
		Providers map[string]bool `json:"providers"`
	}
	require.NoError(t, json.Unmarshal(recProv.Body.Bytes(), &provBody))
	require.True(t, provBody.Providers["github"])
	require.True(t, provBody.Providers["google"])
	require.False(t, provBody.Providers["gitlab"])
	require.False(t, provBody.Providers["bitbucket"])

	// 2. Browser navigation for unconfigured GitLab redirects cleanly to /sign-in?error=... instead of raw JSON.
	reqGL := httptest.NewRequest(http.MethodGet, "/auth/oauth/gitlab/authorize?origin=https://app.scandrix.dev&redirect_uri=/cockpit", nil)
	reqGL.Header.Set("Accept", "text/html")
	recGL := httptest.NewRecorder()
	r.ServeHTTP(recGL, reqGL)
	require.Equal(t, http.StatusFound, recGL.Code)
	loc, err := url.Parse(recGL.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "/sign-in", loc.Path)
	require.Contains(t, loc.Query().Get("error"), "GitLab OAuth is not configured")

	// 3. Programmatic JSON caller without browser headers still receives HTTP 400 JSON.
	reqBBAPI := httptest.NewRequest(http.MethodGet, "/auth/oauth/bitbucket/authorize", nil)
	reqBBAPI.Header.Set("Accept", "application/json")
	recBBAPI := httptest.NewRecorder()
	r.ServeHTTP(recBBAPI, reqBBAPI)
	require.Equal(t, http.StatusBadRequest, recBBAPI.Code)
	require.Contains(t, recBBAPI.Body.String(), "Bitbucket OAuth is not configured")

	// 4. Provider error on GET callback redirects cleanly to /sign-in?error=... for browsers.
	reqErrCB := httptest.NewRequest(http.MethodGet, "/auth/oauth/github/callback?error=redirect_uri_mismatch&error_description=Bad+redirect", nil)
	reqErrCB.Header.Set("Accept", "text/html")
	recErrCB := httptest.NewRecorder()
	r.ServeHTTP(recErrCB, reqErrCB)
	require.Equal(t, http.StatusFound, recErrCB.Code)
	errLoc, err := url.Parse(recErrCB.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "/sign-in", errLoc.Path)
	require.Contains(t, errLoc.Query().Get("error"), "Bad redirect")
}

func TestOAuthNewSignupInitializesTrialAndUsesRealTokenExpiry(t *testing.T) {
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "gh_test_token",
				"token_type":   "bearer",
			})
		case "/user":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    4242,
				"login": "newfounder",
				"name":  "New Founder",
			})
		case "/user/emails":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"email": "founder@acme.dev", "primary": true, "verified": true},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()

	repo := &oauthTestRepoStub{}
	oauthSvc := oauth.NewOAuthService(
		oauth.ProviderConfig{
			ClientID:     "gh-id",
			ClientSecret: "gh-secret",
			AuthURL:      ghSrv.URL + "/authorize",
			TokenURL:     ghSrv.URL + "/login/oauth/access_token",
			UserURL:      ghSrv.URL + "/user",
			EmailURL:     ghSrv.URL + "/user/emails",
		},
		oauth.ProviderConfig{},
	)
	oauthSvc.SetHTTPClient(ghSrv.Client())

	ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-minimum-32-chars!!"), repo)
	ctrl.SetOAuthService(oauthSvc)
	ctrl.SetTrialStarter(repo)
	ctrl.SetAppBaseURL("https://app.scandrix.dev")

	state, verifier, nonce, err := ctrl.oauthStateStore.GeneratePKCE(oauth.ProviderGitHub)
	require.NoError(t, err)
	require.NotEmpty(t, verifier)
	require.NotEmpty(t, nonce)

	// Perform callback via POST to inspect token payload directly while proving trial init + session.
	r := chi.NewRouter()
	r.Post("/oauth/{provider}/callback", ctrl.handleOAuthCallback)

	rec := httptest.NewRecorder()
	rq := httptest.NewRequest(http.MethodPost, "/oauth/github/callback", jsonReader(map[string]string{"code": "gh_code", "state": state}))
	rq.Header.Set("Content-Type", "application/json")
	rq.AddCookie(&http.Cookie{Name: "scandrix_oauth_state", Value: ctrl.oauthStateStore.Bind(state)})
	r.ServeHTTP(rec, rq)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, repo.startedTrialCount)
	require.Equal(t, repo.createdWsID, repo.startedTrialWsID)
	require.NotEmpty(t, repo.startedTrialPlan)

	var tokResp struct {
		ExpiresIn int64 `json:"expires_in"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tokResp))
	require.Equal(t, int64(900), tokResp.ExpiresIn)
}

func TestSSOConnectionTestCallbackOIDC_GET(t *testing.T) {
	ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-minimum-32-chars!!"), nil)
	ctrl.SetAppBaseURL("https://app.scandrix.dev")
	r := chi.NewRouter()
	r.Mount("/auth", ctrl.Routes())

	wsID := uuid.New()
	// 1. Unconfigured OIDC session receiving bare ?code= MUST FAIL CLOSED (SEC-009)
	bindTok1 := "bind-token-unconf-1"
	unconfSess, err := ctrl.testWorkbench.CreateSessionWithConfig(
		context.Background(),
		wsID,
		sso.ProviderTypeOIDC,
		"https://idp.example.com/oauth2/authorize",
		[]string{"acme.dev"},
		"admin@acme.dev",
		sso.SSOTestConfig{CallbackBindHash: sso.HashCallbackBindToken(bindTok1)},
	)
	require.NoError(t, err)

	// Missing browser binding cookie must be rejected with 403.
	reqUnbound := httptest.NewRequest(http.MethodGet, "/auth/sso/test-connection/callback?state="+url.QueryEscape(unconfSess.SessionID)+"&code=oidc_ok_123", nil)
	reqUnbound.Header.Set("Accept", "text/html")
	recUnbound := httptest.NewRecorder()
	r.ServeHTTP(recUnbound, reqUnbound)
	require.Equal(t, http.StatusForbidden, recUnbound.Code)

	reqFail := httptest.NewRequest(http.MethodGet, "/auth/sso/test-connection/callback?state="+url.QueryEscape(unconfSess.SessionID)+"&code=oidc_ok_123", nil)
	reqFail.Header.Set("Accept", "text/html")
	reqFail.AddCookie(&http.Cookie{Name: "scandrix_sso_test_bind", Value: bindTok1})
	recFail := httptest.NewRecorder()
	r.ServeHTTP(recFail, reqFail)
	require.Equal(t, http.StatusFound, recFail.Code)
	locFail, err := url.Parse(recFail.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "failed", locFail.Query().Get("sso_test"))

	// 2. Real OIDC token exchange + RS256 JWKS verification succeeds cleanly
	oidcKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	var idpURL string
	var signNonce string
	mux := http.NewServeMux()
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		n := base64.RawURLEncoding.EncodeToString(oidcKey.N.Bytes())
		e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(oidcKey.E)).Bytes())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256", "n": n, "e": e}},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		hdrB, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "k1"})
		clmB, _ := json.Marshal(map[string]any{
			"iss":            idpURL,
			"sub":            "oidc-u1",
			"aud":            "cid-test",
			"exp":            time.Now().UTC().Add(10 * time.Minute).Unix(),
			"email":          "user@acme.dev",
			"email_verified": true,
			"nonce":          signNonce,
		})
		signingInput := base64.RawURLEncoding.EncodeToString(hdrB) + "." + base64.RawURLEncoding.EncodeToString(clmB)
		sum := sha256.Sum256([]byte(signingInput))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, oidcKey, crypto.SHA256, sum[:])
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "id_token": signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	idpURL = srv.URL
	oidcHandler := sso.NewOIDCHandler()
	oidcHandler.SetHTTPClient(srv.Client())
	ctrl.testWorkbench.SetOIDCHandler(oidcHandler)

	bindTok2 := "bind-token-good-2"
	session, err := ctrl.testWorkbench.CreateSessionWithConfig(
		context.Background(),
		wsID,
		sso.ProviderTypeOIDC,
		idpURL+"/authorize",
		[]string{"acme.dev"},
		"admin@acme.dev",
		sso.SSOTestConfig{
			OIDCIssuer:       idpURL,
			ClientID:         "cid-test",
			TokenURL:         idpURL + "/token",
			JWKSURI:          idpURL + "/jwks",
			RedirectURI:      "https://app.scandrix.dev/api/v1/auth/sso/test-connection/callback",
			CallbackBindHash: sso.HashCallbackBindToken(bindTok2),
		},
	)
	require.NoError(t, err)
	signNonce = session.Nonce

	req := httptest.NewRequest(http.MethodGet, "/auth/sso/test-connection/callback?state="+url.QueryEscape(session.SessionID)+"&code=oidc_ok_123", nil)
	req.Header.Set("Accept", "text/html")
	req.AddCookie(&http.Cookie{Name: "scandrix_sso_test_bind", Value: bindTok2})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	require.Equal(t, http.StatusFound, rec.Code)
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "/organization/sso", loc.Path)
	require.Equal(t, "passed", loc.Query().Get("sso_test"))

	updated, err := ctrl.testWorkbench.GetSession(context.Background(), session.SessionID)
	require.NoError(t, err)
	require.Equal(t, sso.TestSessionStatusSuccess, updated.Status)
	require.NotNil(t, updated.Attributes)
	require.Equal(t, "user@acme.dev", updated.Attributes.Email)
}

func TestSEC007_SAMLAndSSOTestRejectsUnsafeURLs(t *testing.T) {
	ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-minimum-32-chars!!"), nil)
	ctrl.SetAppBaseURL("https://app.scandrix.dev")
	r := chi.NewRouter()
	r.Mount("/auth", ctrl.Routes())

	for _, bad := range []string{"javascript:alert(1)", "http://127.0.0.1/sso", "http://169.254.169.254/latest", "http://idp.acme.dev/sso"} {
		req := httptest.NewRequest(http.MethodGet, "/auth/saml/login?idp_url="+url.QueryEscape(bad), nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "HandleSAMLLogin must reject %q", bad)
	}

	ssoCtrl := NewSSOConfigController(ctrl, &fakeSSORepo{})
	sr := ssoCtrl.Routes()
	for _, bad := range []string{"javascript:alert(1)", "http://169.254.169.254/sso", "https://127.0.0.1/sso"} {
		body := `{"protocol":"SAML","providerConfig":{"entryPoint":"` + bad + `"},"domains":["acme.dev"]}`
		req := httptest.NewRequest(http.MethodPost, "/test-connection", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), auth.WorkspaceContextKey, uuid.New()))
		rec := httptest.NewRecorder()
		sr.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "handleStartTest must reject %q", bad)
	}
}

type bytesReader struct {
	b []byte
	i int
}

func jsonReader(v any) *bytesReader {
	b, _ := json.Marshal(v)
	return &bytesReader{b: b}
}
func (r *bytesReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, errors.New("EOF")
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}
