package api_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/api"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/workflows"
)

func TestRouterMountsQStashAndCloudflareWorkflowCallbacks(t *testing.T) {
	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	if err != nil {
		t.Fatalf("build evaluator: %v", err)
	}

	const wfSecret = "cf-workflow-router-test-secret"
	const qstashCurrentKey = "qstash-router-signing-key"
	const jwtSecret = "router-webhook-callbacks-jwt-secret-0123456789"

	router := api.BuildRouter(api.RouterConfig{
		Repo:                             nil,
		AuthService:                      auth.NewAuthenticator(jwtSecret),
		StreamHub:                        review.NewStreamHub(),
		Evaluator:                        evaluator,
		OAuthService:                     oauth.NewOAuthService(oauth.ProviderConfig{}, oauth.ProviderConfig{}),
		Mailer:                           mailer.NewNoopSender(),
		AppBaseURL:                       "https://app.scandrix.dev",
		JWTSecret:                        jwtSecret,
		CloudflareWorkflowCallbackSecret: wfSecret,
		QStashCurrentSigningKey:          qstashCurrentKey,
	})

	wfBody := []byte(`{"event":"workflow.repo_reindex","workspace_id":"11111111-1111-1111-1111-111111111111"}`)
	ts := time.Now().UTC().Unix()
	validSig := workflows.SignCallback(wfSecret, ts, wfBody)

	for _, path := range []string{"/webhooks/cloudflare-workflow", "/api/v1/webhooks/cloudflare-workflow"} {
		// Invalid signature must hit workflow callback verifier (401), never /webhooks/{provider} (400 unknown SCM provider).
		badReq := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(wfBody)))
		badReq.Header.Set("X-ScanDrix-Workflow-Timestamp", strconv.FormatInt(ts, 10))
		badReq.Header.Set("X-ScanDrix-Workflow-Signature", "v1=deadbeef")
		badRec := httptest.NewRecorder()
		router.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusUnauthorized {
			t.Fatalf("%s invalid sig: expected 401 Unauthorized, got %d (%s)", path, badRec.Code, badRec.Body.String())
		}

		// Valid signed request succeeds cleanly.
		okReq := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(wfBody)))
		okReq.Header.Set("X-ScanDrix-Workflow-Timestamp", strconv.FormatInt(ts, 10))
		okReq.Header.Set("X-ScanDrix-Workflow-Signature", validSig)
		okRec := httptest.NewRecorder()
		router.ServeHTTP(okRec, okReq)
		if okRec.Code != http.StatusOK {
			t.Fatalf("%s valid sig: expected 200 OK, got %d (%s)", path, okRec.Code, okRec.Body.String())
		}
	}

	for _, path := range []string{"/webhooks/qstash", "/api/v1/webhooks/qstash"} {
		// Unsigned request must hit QStash verifier (401), never /webhooks/{provider} (400).
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"topic":"webhook.ingest","payload":{}}`))
		req.Header.Set("Upstash-Signature", "invalid.jwt.token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s invalid sig: expected 401 Unauthorized, got %d (%s)", path, rec.Code, rec.Body.String())
		}
	}
}
