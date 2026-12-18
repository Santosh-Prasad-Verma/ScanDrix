package main

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestGeneratePKCEAndMDMCredentials(t *testing.T) {
	verifier, challenge, err := GeneratePKCE()
	if err != nil || len(verifier) < 32 {
		t.Fatalf("GeneratePKCE failed: %v", err)
	}
	sum := sha256.Sum256([]byte(verifier))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); want != challenge {
		t.Fatalf("PKCE challenge mismatch: want %s got %s", want, challenge)
	}

	dir := t.TempDir()
	polPath := filepath.Join(dir, "policy.json")
	_ = os.WriteFile(polPath, []byte(`{"enforced_api_url":"https://scandrix.corp.internal","require_tls":true}`), 0o644)
	pol := LoadMDMPolicy(polPath)
	if pol.EnforcedAPIURL != "https://scandrix.corp.internal" || !pol.RequireTLS {
		t.Fatalf("unexpected MDM policy: %+v", pol)
	}

	credPath := filepath.Join(dir, "creds.json")
	if err := saveCredentialsWithFlock(credPath, StoredCredentials{APIURL: "https://api.scandrix.dev", AccessToken: "tok-123"}); err != nil {
		t.Fatalf("saveCredentialsWithFlock failed: %v", err)
	}
	loaded, err := loadCredentials(credPath)
	if err != nil || loaded.AccessToken != "tok-123" {
		t.Fatalf("loadCredentials mismatch: %+v err=%v", loaded, err)
	}

	// MDM RequireTLS rejects http:// URLs
	if _, _, _, err := resolveAPIURLAndTokenAt(credPath, MDMPolicy{RequireTLS: true}, "http://localhost:8080", "", ""); err == nil {
		t.Fatalf("expected MDM require_tls to reject http://localhost:8080")
	}

	// Expired CLI token auto-refreshes via RefreshToken and persists rotated token cleanly.
	refSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/auth/ide/refresh" {
			t.Fatalf("unexpected refresh path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-tok","refresh_token":"fresh-ref","expires_in":900}`))
	}))
	defer refSrv.Close()
	_ = saveCredentialsWithFlock(credPath, StoredCredentials{
		APIURL:       refSrv.URL,
		AccessToken:  "expired-tok",
		RefreshToken: "old-ref",
		ExpiresAt:    time.Now().UTC().Add(-2 * time.Minute).Unix(),
	})
	_, resolvedTok, _, rErr := resolveAPIURLAndTokenAt(credPath, MDMPolicy{}, "", "", "")
	if rErr != nil || resolvedTok != "fresh-tok" {
		t.Fatalf("expected auto-refreshed token fresh-tok, got %q err=%v", resolvedTok, rErr)
	}
	reloaded, _ := loadCredentials(credPath)
	if reloaded.RefreshToken != "fresh-ref" {
		t.Fatalf("expected persisted rotated refresh token, got %+v", reloaded)
	}

	// Slug traversal check
	if validateSkillSlug("../etc/passwd") || !validateSkillSlug("safe-go-sql_1") {
		t.Fatalf("unexpected validateSkillSlug behavior")
	}
}
