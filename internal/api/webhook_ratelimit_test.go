package api_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/api"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/telemetry"
)

func TestRouterWebhookIngestion_DistributedRedisRateLimiterEnforced(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	jwtSecret := "test-jwt-secret-key-123456789012"
	webhookSecret := "wh-router-redis-test-secret"
	oauthService := oauth.NewOAuthService(
		oauth.ProviderConfig{ClientID: "mock-gh-client-id", ClientSecret: "mock-gh-secret"},
		oauth.ProviderConfig{ClientID: "mock-gl-client-id", ClientSecret: "mock-gl-secret"},
	)

	router := api.BuildRouter(api.RouterConfig{
		Repo:                nil,
		AuthService:         auth.NewAuthenticator(jwtSecret),
		StreamHub:           review.NewStreamHub(),
		Evaluator:           func() *rules.Evaluator { e, _ := rules.NewEvaluator(rules.DefaultCatalog()); return e }(),
		OAuthService:        oauthService,
		Mailer:              mailer.NewNoopSender(),
		CacheClient:         cache.NewClientFromRedis(rdb),
		GitHubWebhookSecret: webhookSecret,
		AppBaseURL:          "https://app.scandrix.dev",
		JWTSecret:           jwtSecret,
	})

	payload := []byte(`{"action":"opened","number":77,"installation":{"id":4242},"pull_request":{"title":"Rate limit test","head":{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","ref":"feat"},"base":{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","ref":"main"},"user":{"login":"dev"}},"repository":{"full_name":"acme/ratelimit-repo"}}`)
	mac := hmac.New(sha256.New, []byte(webhookSecret))
	_, _ = mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	beforeMetric := testutil.ToFloat64(telemetry.GetMetrics().WebhookRateLimitedTotal.WithLabelValues("installation", "github"))

	var acceptedCount int
	var throttledResp *httptest.ResponseRecorder
	for i := 0; i < 90; i++ {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
		req.RemoteAddr = "198.51.100.77:54321"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-GitHub-Delivery", uuid.NewString())
		req.Header.Set("X-Hub-Signature-256", sig)

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code == http.StatusTooManyRequests {
			throttledResp = w
			break
		}
		if w.Code != http.StatusAccepted {
			body, _ := io.ReadAll(w.Result().Body)
			t.Fatalf("request %d returned unexpected status %d: %s", i+1, w.Code, string(body))
		}
		acceptedCount++
	}

	if throttledResp == nil {
		t.Fatalf("expected HTTP 429 from installation Redis limiter within 90 burst requests (accepted=%d)", acceptedCount)
	}
	if acceptedCount < 55 {
		t.Fatalf("expected ~60 accepted before installation cap triggered, got %d", acceptedCount)
	}
	if gotRetry := throttledResp.Header().Get("Retry-After"); gotRetry != "10" {
		t.Fatalf("expected Retry-After=10 from installation webhook limiter, got %q (body=%s)", gotRetry, throttledResp.Body.String())
	}

	keys := mr.Keys()
	var sawIPKey, sawInstKey bool
	for _, k := range keys {
		if strings.Contains(k, "wh_ip:198.51.100.77") {
			sawIPKey = true
		}
		if strings.Contains(k, "wh_inst:github:4242") {
			sawInstKey = true
		}
	}
	if !sawIPKey || !sawInstKey {
		t.Fatalf("expected distributed Redis limiter keys wh_ip & wh_inst in miniredis, got keys=%v", keys)
	}

	afterMetric := testutil.ToFloat64(telemetry.GetMetrics().WebhookRateLimitedTotal.WithLabelValues("installation", "github"))
	if afterMetric <= beforeMetric {
		t.Fatalf("expected WebhookRateLimitedTotal{scope=installation,provider=github} to increment (before=%v after=%v)", beforeMetric, afterMetric)
	}
}
