package oauth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/auth/oauth"
)

func TestGoogleAuthorizationAndVerifiedEmailExchange(t *testing.T) {
	emailVerified := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/v4/token":
			if err := r.ParseForm(); err != nil {
				t.Fatalf("parse form: %v", err)
			}
			if got := r.FormValue("grant_type"); got != "authorization_code" {
				t.Fatalf("expected grant_type=authorization_code, got %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "google-access-token",
				"token_type":   "Bearer",
			})
		case "/oauth2/v3/userinfo":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            "10987654321",
				"email":          "User@Example.com",
				"email_verified": emailVerified,
				"name":           "Jane Developer",
				"picture":        "https://lh3.googleusercontent.com/avatar.png",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc := oauth.NewOAuthService(oauth.ProviderConfig{}, oauth.ProviderConfig{}).
		WithGoogle(oauth.ProviderConfig{
			ClientID:     "google-client-id",
			ClientSecret: "google-client-secret",
			RedirectURI:  "https://api.scandrix.dev/api/v1/auth/oauth/google/callback",
			TokenURL:     srv.URL + "/oauth2/v4/token",
			UserURL:      srv.URL + "/oauth2/v3/userinfo",
		})
	svc.SetHTTPClient(srv.Client())

	authURL, err := svc.GetAuthorizationURL(oauth.ProviderGoogle, "state-xyz")
	if err != nil {
		t.Fatalf("GetAuthorizationURL(google) failed: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse auth url: %v", err)
	}
	if !strings.Contains(parsed.Host, "accounts.google.com") {
		t.Fatalf("unexpected google host: %s", parsed.Host)
	}
	if parsed.Query().Get("scope") != "openid email profile" {
		t.Fatalf("unexpected google scope: %q", parsed.Query().Get("scope"))
	}

	profile, err := svc.ExchangeCode(context.Background(), oauth.ProviderGoogle, "google-auth-code")
	if err != nil {
		t.Fatalf("ExchangeCode(google) failed: %v", err)
	}
	if profile.Email != "user@example.com" || profile.DisplayName != "Jane Developer" || profile.ProviderID != "10987654321" {
		t.Fatalf("unexpected google profile: %+v", profile)
	}

	// Unverified email must fail closed.
	emailVerified = false
	if _, err := svc.ExchangeCode(context.Background(), oauth.ProviderGoogle, "google-auth-code"); err != oauth.ErrEmailNotFound {
		t.Fatalf("expected ErrEmailNotFound for unverified email, got: %v", err)
	}
}

func TestStateStoreRedirectAndHandoffSingleUse(t *testing.T) {
	store := oauth.NewStateStore(0)

	state, verifier, nonce, err := store.GeneratePKCEWithRedirect(oauth.ProviderGoogle, "https://www.scandrix.dev", "/dashboard")
	if err != nil {
		t.Fatalf("GeneratePKCEWithRedirect: %v", err)
	}
	if state == "" || verifier == "" || nonce == "" {
		t.Fatal("expected non-empty state, verifier, and nonce")
	}

	gotVerifier, gotNonce, origin, redirectPath, ok := store.ConsumeWithRedirect(state, oauth.ProviderGoogle)
	if !ok || gotVerifier != verifier || gotNonce != nonce || origin != "https://www.scandrix.dev" || redirectPath != "/dashboard" {
		t.Fatalf("unexpected ConsumeWithRedirect result: ok=%v origin=%q path=%q", ok, origin, redirectPath)
	}
	if _, _, _, _, ok := store.ConsumeWithRedirect(state, oauth.ProviderGoogle); ok {
		t.Fatal("state must be single-use")
	}

	code, err := store.StoreHandoffSession(oauth.OAuthHandoffSession{
		AccessToken:  "jwt-access",
		RefreshToken: "refresh-tok",
		UserID:       "00000000-0000-0000-0000-000000000001",
		WorkspaceID:  "00000000-0000-0000-0000-000000000002",
		Email:        "user@example.com",
		Role:         "owner",
		RedirectPath: "/integrations",
	})
	if err != nil || code == "" {
		t.Fatalf("StoreHandoffSession failed: %v", err)
	}

	sess, ok := store.ConsumeHandoffSession(code)
	if !ok || sess == nil || sess.AccessToken != "jwt-access" || sess.RedirectPath != "/integrations" {
		t.Fatalf("unexpected ConsumeHandoffSession result: ok=%v sess=%+v", ok, sess)
	}
	if _, ok := store.ConsumeHandoffSession(code); ok {
		t.Fatal("handoff code must be single-use")
	}
}
