package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/stretchr/testify/require"
)

func buildTestJWT(claims map[string]any) string {
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	pay, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(hdr) + "." +
		base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

func TestHandleOAuthCallback_OIDCIDTokenNonceVerification(t *testing.T) {
	var returnedIDToken string

	googleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/v4/token":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "google-access-token",
				"token_type":   "Bearer",
				"id_token":     returnedIDToken,
			})
		case "/oauth2/v3/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            "google-user-42",
				"email":          "oidc-user@example.com",
				"email_verified": true,
				"name":           "OIDC Tester",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer googleSrv.Close()

	oauthSvc := oauth.NewOAuthService(oauth.ProviderConfig{}, oauth.ProviderConfig{}).
		WithGoogle(oauth.ProviderConfig{
			ClientID:     "google-id",
			ClientSecret: "google-secret",
			RedirectURI:  "https://api.scandrix.dev/api/v1/auth/oauth/google/callback",
			TokenURL:     googleSrv.URL + "/oauth2/v4/token",
			UserURL:      googleSrv.URL + "/oauth2/v3/userinfo",
		})
	oauthSvc.SetHTTPClient(googleSrv.Client())

	repo := &oauthTestRepoStub{}
	ctrl := NewAuthController(auth.NewAuthenticator("test-jwt-secret-key-minimum-32-chars!!"), repo)
	ctrl.SetOAuthService(oauthSvc)
	ctrl.SetTrialStarter(repo)
	ctrl.SetAppBaseURL("https://app.scandrix.dev")

	router := chi.NewRouter()
	router.Mount("/auth", ctrl.Routes())

	runCallback := func(state string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/auth/oauth/google/callback?code=auth-code-1&state="+state, nil)
		req.AddCookie(&http.Cookie{
			Name:  "scandrix_oauth_state",
			Value: ctrl.oauthStateStore.Bind(state),
		})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Mismatched nonce in OIDC id_token MUST fail closed with 401.
	stateWrong, _, _, err := ctrl.oauthStateStore.GeneratePKCEWithLink(oauth.ProviderGoogle, "https://app.scandrix.dev", "/cockpit", "", "")
	require.NoError(t, err)
	returnedIDToken = buildTestJWT(map[string]any{
		"sub":   "google-user-42",
		"nonce": "attacker-forged-nonce",
	})
	recWrong := runCallback(stateWrong)
	require.Equal(t, http.StatusUnauthorized, recWrong.Code, "mismatched OIDC nonce must be rejected: %s", recWrong.Body.String())

	// 2. OIDC id_token missing nonce claim MUST fail closed with 401.
	stateMissing, _, _, err := ctrl.oauthStateStore.GeneratePKCEWithLink(oauth.ProviderGoogle, "https://app.scandrix.dev", "/cockpit", "", "")
	require.NoError(t, err)
	returnedIDToken = buildTestJWT(map[string]any{
		"sub": "google-user-42",
	})
	recMissing := runCallback(stateMissing)
	require.Equal(t, http.StatusUnauthorized, recMissing.Code, "OIDC id_token missing nonce claim must be rejected: %s", recMissing.Body.String())

	// 3. Matching OIDC nonce succeeds and redirects with one-time handoff code to allowed frontend origin.
	stateOK, _, nonceOK, err := ctrl.oauthStateStore.GeneratePKCEWithLink(oauth.ProviderGoogle, "https://app.scandrix.dev", "/cockpit", "", "")
	require.NoError(t, err)
	returnedIDToken = buildTestJWT(map[string]any{
		"sub":   "google-user-42",
		"nonce": nonceOK,
	})
	recOK := runCallback(stateOK)
	require.Equal(t, http.StatusFound, recOK.Code, "matching OIDC nonce must authenticate cleanly: %s", recOK.Body.String())
	require.Contains(t, recOK.Header().Get("Location"), "https://app.scandrix.dev/api/auth/oauth/complete?code=")
	_ = context.Background()
}
