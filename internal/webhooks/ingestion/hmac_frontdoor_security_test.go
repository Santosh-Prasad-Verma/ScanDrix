package ingestion_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type panicOnRepoResolveSecretResolver struct {
	t            *testing.T
	globalSecret string
}

func (r *panicOnRepoResolveSecretResolver) HasRepoScopedSecrets() bool { return false }
func (r *panicOnRepoResolveSecretResolver) ResolveSecret(provider models.SCMProvider, repoNamespace string) (string, error) {
	if repoNamespace != "" {
		r.t.Fatalf("unexpected repo-namespace ResolveSecret(%q) called despite global-only secret config", repoNamespace)
	}
	if provider == models.ProviderGitHub {
		return r.globalSecret, nil
	}
	return "", nil
}

func TestWebhookIngestion_VerifiesGlobalHMACBeforeAnyJSONUnmarshal(t *testing.T) {
	globalSecret := "global-prod-secret-xyz"
	outbox := relay.NewOutboxStore()
	resolver := &panicOnRepoResolveSecretResolver{t: t, globalSecret: globalSecret}
	handler := ingestion.NewIngestionHandler(resolver, outbox)

	// Send completely invalid / malformed JSON with an invalid signature: must fail 401 WITHOUT JSON unmarshaling or resolving repo!
	badBody := []byte(`{{{this is malicious non-json` + strings.Repeat("[", 5000))
	reqBad := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(badBody))
	reqBad.RemoteAddr = "198.51.100.10:1234"
	reqBad.Header.Set("X-GitHub-Event", "pull_request")
	reqBad.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	wBad := httptest.NewRecorder()
	handler.ServeHTTP(wBad, reqBad)
	assert.Equal(t, http.StatusUnauthorized, wBad.Code)

	// Valid signature against StaticSecretResolver (global key only) accepts cleanly without HasRepoScopedSecrets.
	globalOnlyStatic := ingestion.NewStaticSecretResolver(map[string]string{
		"github": globalSecret,
	})
	assert.False(t, globalOnlyStatic.HasRepoScopedSecrets())

	validPayload := []byte(`{"action":"opened","number":7,"pull_request":{"title":"ok","head":{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"base":{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},"user":{"login":"dev"}},"repository":{"full_name":"acme/app"}}`)
	mac := hmac.New(sha256.New, []byte(globalSecret))
	mac.Write(validPayload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	h2 := ingestion.NewIngestionHandler(globalOnlyStatic, outbox)
	reqOK := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(validPayload))
	reqOK.RemoteAddr = "198.51.100.11:1234"
	reqOK.Header.Set("X-GitHub-Event", "pull_request")
	reqOK.Header.Set("X-Hub-Signature-256", sig)
	wOK := httptest.NewRecorder()
	h2.ServeHTTP(wOK, reqOK)
	assert.Equal(t, http.StatusAccepted, wOK.Code)
}

func TestWebhookIngestion_MissingSecretFailsClosedAndRateLimitsEnforced(t *testing.T) {
	outbox := relay.NewOutboxStore()
	emptyResolver := ingestion.NewStaticSecretResolver(map[string]string{})
	hEmpty := ingestion.NewIngestionHandler(emptyResolver, outbox)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader(`{}`))
	req.RemoteAddr = "198.51.100.20:5555"
	req.Header.Set("X-GitHub-Event", "pull_request")
	w := httptest.NewRecorder()
	hEmpty.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	// Per-IP limiter blocks burst before reading payload
	secret := "rate-limit-secret"
	ipLimiter := &fixedFailLimiter{allowAfter: 1}
	hLimited := ingestion.NewIngestionHandler(ingestion.NewStaticSecretResolver(map[string]string{"github": secret}), outbox).
		WithRateLimiters(ipLimiter, nil)

	payload := []byte(`{"action":"opened","number":1,"repository":{"full_name":"acme/app"},"pull_request":{"head":{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"base":{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},"user":{"login":"dev"}}}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	for i := 0; i < 2; i++ {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
		r.RemoteAddr = "203.0.113.5:8080"
		r.Header.Set("X-GitHub-Event", "pull_request")
		r.Header.Set("X-Hub-Signature-256", sig)
		r.Header.Set("X-GitHub-Delivery", "deliv-"+string(rune('a'+i)))
		rec := httptest.NewRecorder()
		hLimited.ServeHTTP(rec, r)
		if i == 0 {
			require.Equal(t, http.StatusAccepted, rec.Code)
		} else {
			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		}
	}
}

type fixedFailLimiter struct {
	count      int
	allowAfter int
}

func (f *fixedFailLimiter) Allow(_ context.Context, _ string, _ float64) (*limiter.RateLimitResult, error) {
	f.count++
	return &limiter.RateLimitResult{Allowed: f.count <= f.allowAfter}, nil
}
