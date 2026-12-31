package controllers_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/webhooks/controllers"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
)

func setupTestRouter() (*chi.Mux, string, string, string) {
	secret := "test-secret-key-123"
	codeSecret := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	codePlainToken := "azure-webhook-plain-token"

	resolver := ingestion.NewStaticSecretResolver(map[string]string{
		"github:acme/repo": secret,
		"github":           secret,
		"gitlab":           secret,
		"bitbucket":        secret,
		"azure":            secret,
		"forgejo":          secret,
	})
	outbox := relay.NewOutboxStore()
	multi := ingestion.NewIngestionHandler(resolver, outbox).
		WithAzureTokenConfig(codeSecret, codePlainToken)

	r := chi.NewRouter()

	blCtrl := controllers.NewBillingController(nil, secret)
	hlCtrl := controllers.NewHealthController(nil, nil)

	r.Post("/github/webhook", multi.ServeProvider(models.ProviderGitHub))
	r.Post("/gitlab/webhook", multi.ServeProvider(models.ProviderGitLab))
	r.Post("/bitbucket/webhook", multi.ServeProvider(models.ProviderBitbucket))
	r.Post("/azure-repos/webhook", multi.ServeProvider(models.ProviderAzure))
	r.Post("/forgejo/webhook", multi.ServeProvider(models.ProviderForgejo))
	r.Route("/billing/webhook", func(br chi.Router) {
		blCtrl.RegisterRoutes(br)
	})
	r.Route("/health", func(hr chi.Router) {
		hlCtrl.RegisterRoutes(hr)
	})

	return r, secret, codeSecret, codePlainToken
}

func assertWebhookStatus(t *testing.T, w *httptest.ResponseRecorder, expectedCode int, expectedStatus string) {
	t.Helper()
	if w.Code != expectedCode {
		t.Fatalf("expected HTTP %d (%s), got %d: %s", expectedCode, expectedStatus, w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("expected JSON response, got %q (%v)", w.Body.String(), err)
	}
	if resp["status"] != expectedStatus {
		t.Fatalf("expected status=%q, got %#v (%s)", expectedStatus, resp["status"], w.Body.String())
	}
}

func TestGitHubController(t *testing.T) {
	r, secret, _, _ := setupTestRouter()

	body := []byte(`{"action":"opened","pull_request":{"number":1,"title":"test"},"repository":{"full_name":"acme/repo"}}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	validSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	// 1. Valid pull request opened
	req := httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-Hub-Signature-256", validSig)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusAccepted, "accepted")

	// 2. Unsupported event: unsigned rejected (401), signed ignored (200)
	req = httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "star")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unsigned unsupported event, got %d: %s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "star")
	req.Header.Set("X-Hub-Signature-256", validSig)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusOK, "ignored")

	// 3. Signed unsupported PR action (e.g. labeled) -> 200 ignored; unsigned -> 401
	labeledBody := []byte(`{"action":"labeled","pull_request":{"number":1},"repository":{"full_name":"acme/repo"}}`)
	req = httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(labeledBody))
	req.Header.Set("X-GitHub-Event", "pull_request")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unsigned labeled action, got %d: %s", w.Code, w.Body.String())
	}

	labeledMac := hmac.New(sha256.New, []byte(secret))
	labeledMac.Write(labeledBody)
	labeledSig := "sha256=" + hex.EncodeToString(labeledMac.Sum(nil))
	req = httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(labeledBody))
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-Hub-Signature-256", labeledSig)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusOK, "ignored")

	// 4. Invalid signature -> 401
	req = httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-Hub-Signature-256", "sha256=invalid")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}

	// 5. ready_for_review draft promotion triggers review
	readyBody := []byte(`{"action":"ready_for_review","number":16,"pull_request":{"number":16,"title":"Ready PR"},"repository":{"full_name":"acme/repo"}}`)
	readyMac := hmac.New(sha256.New, []byte(secret))
	readyMac.Write(readyBody)
	req = httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(readyBody))
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(readyMac.Sum(nil)))
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusAccepted, "accepted")

	// 6. @scandrix review comment on PR triggers review
	triggerCommentBody := []byte(`{"action":"created","issue":{"number":16,"title":"Ready PR","pull_request":{"url":"https://api.github.com/repos/acme/repo/pulls/16"}},"comment":{"id":9001,"body":"@scandrix review","user":{"login":"santosh","type":"User"}},"repository":{"full_name":"acme/repo"}}`)
	tcMac := hmac.New(sha256.New, []byte(secret))
	tcMac.Write(triggerCommentBody)
	req = httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(triggerCommentBody))
	req.Header.Set("X-GitHub-Event", "issue_comment")
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(tcMac.Sum(nil)))
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusAccepted, "accepted")

	// 7. Bot sticky comment must be ignored (prevents self-trigger loop)
	botCommentBody := []byte(`{"action":"created","issue":{"number":16,"pull_request":{"url":"https://api.github.com/repos/acme/repo/pulls/16"}},"comment":{"id":9002,"body":"<!-- scandrix-review -->\n@scandrix review","user":{"login":"scandrix-ai[bot]","type":"Bot"}},"repository":{"full_name":"acme/repo"}}`)
	botMac := hmac.New(sha256.New, []byte(secret))
	botMac.Write(botCommentBody)
	req = httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(botCommentBody))
	req.Header.Set("X-GitHub-Event", "issue_comment")
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(botMac.Sum(nil)))
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusOK, "ignored")
}

func TestGitLabController(t *testing.T) {
	r, secret, _, _ := setupTestRouter()

	body := []byte(`{"event_type":"merge_request","project":{"path_with_namespace":"acme/repo"},"object_attributes":{"id":10,"iid":1,"title":"test MR"}}`)

	// 1. Valid merge request
	req := httptest.NewRequest(http.MethodPost, "/gitlab/webhook", bytes.NewReader(body))
	req.Header.Set("X-Gitlab-Event", "Merge Request Hook")
	req.Header.Set("X-Gitlab-Token", secret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusAccepted, "accepted")

	// 2. Unsupported event (signed -> 200 ignored; unsigned -> 401 fail-closed)
	req = httptest.NewRequest(http.MethodPost, "/gitlab/webhook", bytes.NewReader(body))
	req.Header.Set("X-Gitlab-Event", "Pipeline Hook")
	req.Header.Set("X-Gitlab-Token", secret)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 ignored, got %d: %s", w.Code, w.Body.String())
	}

	// 3. Invalid token
	req = httptest.NewRequest(http.MethodPost, "/gitlab/webhook", bytes.NewReader(body))
	req.Header.Set("X-Gitlab-Event", "Merge Request Hook")
	req.Header.Set("X-Gitlab-Token", "wrong-token")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
}

func TestBitbucketController(t *testing.T) {
	r, secret, _, _ := setupTestRouter()

	// 1. Cloud event
	body := []byte(`{"repository":{"full_name":"acme/repo"},"actor":{"username":"dev"},"pullrequest":{"id":1,"title":"BB test","source":{"commit":{"hash":"abc"}},"destination":{"commit":{"hash":"def"}}}}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	validSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/bitbucket/webhook", bytes.NewReader(body))
	req.Header.Set("X-Event-Key", "pullrequest:created")
	req.Header.Set("X-Hub-Signature", validSig)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusAccepted, "accepted")

	// 2. Data Center event with pullRequest uppercase normalization
	dcBody := []byte(`{"repository":{"full_name":"acme/repo"},"actor":{"username":"dev"},"pullRequest":{"id":2,"title":"BB DC test","source":{"commit":{"hash":"abc"}},"destination":{"commit":{"hash":"def"}}}}`)
	mac2 := hmac.New(sha256.New, []byte(secret))
	mac2.Write(dcBody)
	validSig2 := "sha256=" + hex.EncodeToString(mac2.Sum(nil))

	req = httptest.NewRequest(http.MethodPost, "/bitbucket/webhook", bytes.NewReader(dcBody))
	req.Header.Set("X-Event-Key", "pr:opened")
	req.Header.Set("X-Hub-Signature", validSig2)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusAccepted, "accepted")

	// 3. Unsupported event (signed -> 200 ignored)
	req = httptest.NewRequest(http.MethodPost, "/bitbucket/webhook", bytes.NewReader(body))
	req.Header.Set("X-Event-Key", "repo:push")
	req.Header.Set("X-Hub-Signature", validSig)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusOK, "ignored")
}

func TestAzureReposController(t *testing.T) {
	r, _, codeSecret, codePlainToken := setupTestRouter()

	body := []byte(`{"eventType":"git.pullrequest.created","resource":{"pullRequestId":42,"title":"Azure PR","repository":{"name":"test-repo","project":{"name":"test-proj"}},"createdBy":{"displayName":"developer"},"lastMergeSourceCommit":{"commitId":"c0ffee"}}}`)

	encToken, err := ingestion.GenerateAzureWebhookToken(codePlainToken, codeSecret)
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}

	// 1. Valid encrypted token in query
	req := httptest.NewRequest(http.MethodPost, "/azure-repos/webhook?token="+encToken, bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusAccepted, "accepted")

	// 2. Missing/invalid token -> 401 Unauthorized (consistent fail-closed receiver contract)
	req = httptest.NewRequest(http.MethodPost, "/azure-repos/webhook", bytes.NewReader(body))
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", w.Code)
	}

	// 3. Header fallback
	req = httptest.NewRequest(http.MethodPost, "/azure-repos/webhook", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-secret-key-123")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertWebhookStatus(t, w, http.StatusAccepted, "accepted")
}

func TestForgejoController(t *testing.T) {
	r, secret, _, _ := setupTestRouter()

	body := []byte(`{"action":"opened","pull_request":{"number":10,"title":"Forgejo PR"},"repository":{"full_name":"acme/repo"}}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	validSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	headers := []string{"X-Forgejo-Event", "X-Gitea-Event", "X-GitHub-Event", "X-Gogs-Event"}
	for _, h := range headers {
		req := httptest.NewRequest(http.MethodPost, "/forgejo/webhook", bytes.NewReader(body))
		req.Header.Set(h, "pull_request")
		req.Header.Set("X-Gitea-Signature", validSig)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assertWebhookStatus(t, w, http.StatusAccepted, "accepted")
	}
}

func TestBillingController(t *testing.T) {
	r, secret, _, _ := setupTestRouter()

	makeSignedReq := func(path string, payload any) *http.Request {
		b, _ := json.Marshal(payload)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(b)
		sig := hex.EncodeToString(mac.Sum(nil))

		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("x-scandrix-signature", sig)
		return req
	}

	orgID := uuid.NewString()

	// 1. payment-failed
	pfReq := makeSignedReq("/billing/webhook/payment-failed", map[string]any{
		"organizationId": orgID,
		"amount":         299.00,
		"currency":       "USD",
		"failureReason":  "Insufficient funds",
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, pfReq)
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("expected 200 ok for payment-failed, got %d: %s", w.Code, w.Body.String())
	}

	// 1b. invalid non-UUID org ID -> 400
	badUUIDReq := makeSignedReq("/billing/webhook/payment-failed", map[string]any{
		"organizationId": "org-123",
		"amount":         299.00,
		"currency":       "USD",
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, badUUIDReq)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-UUID organizationId, got %d: %s", w.Code, w.Body.String())
	}

	// 1c. x-razorpay-signature must be rejected on internal billing webhook -> 401
	rzpBody, _ := json.Marshal(map[string]any{"organizationId": orgID, "planType": "ENTERPRISE"})
	rzpMac := hmac.New(sha256.New, []byte(secret))
	rzpMac.Write(rzpBody)
	rzpReq := httptest.NewRequest(http.MethodPost, "/billing/webhook/plan-changed", bytes.NewReader(rzpBody))
	rzpReq.Header.Set("x-razorpay-signature", hex.EncodeToString(rzpMac.Sum(nil)))
	w = httptest.NewRecorder()
	r.ServeHTTP(w, rzpReq)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for x-razorpay-signature on internal billing webhook, got %d: %s", w.Code, w.Body.String())
	}

	// 2. trial-expiring
	teReq := makeSignedReq("/billing/webhook/trial-expiring", map[string]any{
		"organizationId": orgID,
		"daysRemaining":  3,
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, teReq)
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("expected 200 ok for trial-expiring, got %d: %s", w.Code, w.Body.String())
	}

	// 3. plan-changed
	pcReq := makeSignedReq("/billing/webhook/plan-changed", map[string]any{
		"organizationId": orgID,
		"planType":       "ENTERPRISE",
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, pcReq)
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("expected 200 ok for plan-changed, got %d: %s", w.Code, w.Body.String())
	}

	// 4. missing org ID -> 400
	badReq := makeSignedReq("/billing/webhook/plan-changed", map[string]any{
		"planType": "ENTERPRISE",
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, badReq)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request, got %d", w.Code)
	}

	// 5. invalid signature -> 401
	rawBody := []byte(`{"organizationId":"org-1"}`)
	invalidSigReq := httptest.NewRequest(http.MethodPost, "/billing/webhook/plan-changed", bytes.NewReader(rawBody))
	invalidSigReq.Header.Set("x-scandrix-signature", "invalid-sig")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, invalidSigReq)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", w.Code)
	}
}

func TestHealthController(t *testing.T) {
	r, _, _, _ := setupTestRouter()

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for /health, got %d", w.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/health/live", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for /health/live, got %d", w.Code)
	}
}
