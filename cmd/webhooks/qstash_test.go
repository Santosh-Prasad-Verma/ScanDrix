package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/webhooks/controllers"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
)

func signTestQStashJWT(t *testing.T, key, sub string, body []byte) string {
	t.Helper()
	sum := sha256.Sum256(body)
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, struct {
		Body string `json:"body"`
		jwt.RegisteredClaims
	}{
		Body: base64.RawURLEncoding.EncodeToString(sum[:]),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "Upstash",
			Subject:   sub,
			IssuedAt:  jwt.NewNumericDate(time.Now().UTC()),
			NotBefore: jwt.NewNumericDate(time.Now().UTC().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().UTC().Add(5 * time.Minute)),
		},
	})
	s, err := tok.SignedString([]byte(key))
	if err != nil {
		t.Fatalf("sign qstash jwt: %v", err)
	}
	return s
}

func TestWebhooksQStashHandlerSecurityAndForwarding(t *testing.T) {
	const signingKey = "qstash-webhook-test-key"
	const callbackURL = "https://hooks.scandrix.dev/webhooks/qstash"

	var workerForwarded atomic.Int32
	workerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		workerForwarded.Add(1)
		if r.Header.Get("Upstash-Signature") == "" {
			http.Error(w, "missing forwarded signature", http.StatusUnauthorized)
			return
		}
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer workerSrv.Close()

	cfg := &config.Config{
		QStashCurrentSigningKey: signingKey,
		QStashCallbackURL:       callbackURL,
		WorkerQStashDispatchURL: workerSrv.URL,
	}
	outbox := relay.NewOutboxStore()
	enqueueSvc := controllers.NewWebhookEnqueueService(nil, outbox, ingestion.NewStaticSecretResolver(map[string]string{}))

	// Router without AMQP/SQS/CF so internal envelopes forward directly to worker QStash endpoint.
	emptyRouter := failover.NewRouter(failover.RouterConfig{})
	handler := buildWebhooksQStashHandler(cfg, enqueueSvc, emptyRouter, nil)

	// 1. Worker task envelope forwarded cleanly to worker HTTP dispatcher
	taskEnv, _ := json.Marshal(failover.Wrap("scandrix.reviews.v1", "", "scandrix.reviews.v1", 9, "ws-1", 0, []byte(`{"task":"1"}`)))
	req := httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(taskEnv)))
	req.Header.Set("Upstash-Signature", signTestQStashJWT(t, signingKey, callbackURL, taskEnv))
	rec := httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusOK || workerForwarded.Load() != 1 {
		t.Fatalf("expected 200 forwarded to worker, got code=%d forwarded=%d body=%s", rec.Code, workerForwarded.Load(), rec.Body.String())
	}

	// 2. Reject invalid signature cleanly
	badReq := httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(taskEnv)))
	badReq.Header.Set("Upstash-Signature", "invalid.jwt.sig")
	badRec := httptest.NewRecorder()
	handler(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid Upstash-Signature, got %d", badRec.Code)
	}

	// 3. Direct webhook.ingest envelope enqueues into outbox store
	ingestPayload, _ := json.Marshal(map[string]any{
		"provider":    "github",
		"event_type":  "pull_request",
		"delivery_id": "deliv-qstash-1",
		"raw_body":    json.RawMessage(`{"action":"opened","pull_request":{"id":99,"number":99,"title":"Test"},"repository":{"full_name":"acme/app"}}`),
	})
	ingestEnv, _ := json.Marshal(failover.Wrap("webhook.ingest", "", "webhook.ingest", 5, "", 0, ingestPayload))
	inReq := httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(ingestEnv)))
	inReq.Header.Set("Upstash-Signature", signTestQStashJWT(t, signingKey, callbackURL, ingestEnv))
	inRec := httptest.NewRecorder()
	handler(inRec, inReq)
	if inRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for webhook.ingest, got %d (%s)", inRec.Code, inRec.Body.String())
	}

	// 4. Reject cloud metadata SSRF target in WORKER_QSTASH_DISPATCH_URL
	ssrfCfg := &config.Config{
		QStashCurrentSigningKey: signingKey,
		QStashCallbackURL:       callbackURL,
		WorkerQStashDispatchURL: "http://169.254.169.254/latest/meta-data/",
	}
	ssrfHandler := buildWebhooksQStashHandler(ssrfCfg, nil, emptyRouter, nil)
	ssrfReq := httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(taskEnv)))
	ssrfReq.Header.Set("Upstash-Signature", signTestQStashJWT(t, signingKey, callbackURL, taskEnv))
	ssrfRec := httptest.NewRecorder()
	ssrfHandler(ssrfRec, ssrfReq)
	if ssrfRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when WORKER_QSTASH_DISPATCH_URL targets metadata IP, got %d", ssrfRec.Code)
	}
}
