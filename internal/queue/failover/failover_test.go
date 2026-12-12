package failover

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type stubProvider struct {
	name    string
	mu      sync.Mutex
	failErr error
	calls   int
	envs    []Envelope
}

func (s *stubProvider) Name() string { return s.name }

func (s *stubProvider) Publish(_ context.Context, env Envelope) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.failErr != nil {
		return s.failErr
	}
	s.envs = append(s.envs, env)
	return nil
}

func (s *stubProvider) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failErr = err
}

func (s *stubProvider) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func TestRouterOrderedFailoverAndRecovery(t *testing.T) {
	p1 := &stubProvider{name: "rabbitmq_primary"}
	p2 := &stubProvider{name: "rabbitmq_fallback"}
	p3 := &stubProvider{name: "aws_sqs_fifo"}
	p4 := &stubProvider{name: "cloudflare_queues"}
	p5 := &stubProvider{name: "upstash_qstash"}

	now := time.Unix(1_700_000_000, 0)
	var nowMu sync.Mutex

	router := NewRouter(RouterConfig{
		FailureCooldown:   30 * time.Second,
		OverrideProviders: []Provider{p1, p2, p3, p4, p5},
	})
	router.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	ctx := context.Background()
	env := Wrap("scandrix.reviews.v1", "", "scandrix.reviews.v1", 9, "ws-1", 0, []byte(`{"task":"1"}`))

	// 1. Primary healthy -> only p1 called
	tier, err := router.Publish(ctx, env)
	if err != nil || tier != "rabbitmq_primary" {
		t.Fatalf("expected rabbitmq_primary, got tier=%q err=%v", tier, err)
	}
	if p1.callCount() != 1 || p2.callCount() != 0 {
		t.Fatalf("unexpected call counts: p1=%d p2=%d", p1.callCount(), p2.callCount())
	}

	// 2. Primary quota exhausted -> fails over cleanly to p2 (Docker RabbitMQ)
	p1.setErr(errors.New("cloudamqp monthly message limit exceeded"))
	tier, err = router.Publish(ctx, env)
	if err != nil || tier != "rabbitmq_fallback" {
		t.Fatalf("expected rabbitmq_fallback, got tier=%q err=%v", tier, err)
	}

	// Subsequent publish during cooldown skips p1 and goes directly to p2 without calling p1
	prevP1Calls := p1.callCount()
	tier, err = router.Publish(ctx, env)
	if err != nil || tier != "rabbitmq_fallback" || p1.callCount() != prevP1Calls {
		t.Fatalf("expected cooldown skip of p1 onto p2, got tier=%q calls=%d->%d err=%v", tier, prevP1Calls, p1.callCount(), err)
	}

	// 3. p2 down -> fails over to AWS SQS FIFO
	p2.setErr(errors.New("connection refused localhost:5672"))
	tier, err = router.Publish(ctx, env)
	if err != nil || tier != "aws_sqs_fifo" {
		t.Fatalf("expected aws_sqs_fifo, got tier=%q err=%v", tier, err)
	}

	// 4. p3 throttled -> fails over to Cloudflare Queues
	p3.setErr(errors.New("sqs access denied"))
	tier, err = router.Publish(ctx, env)
	if err != nil || tier != "cloudflare_queues" {
		t.Fatalf("expected cloudflare_queues, got tier=%q err=%v", tier, err)
	}

	// 5. p4 daily limit hit -> fails over to Upstash QStash
	p4.setErr(errors.New("cloudflare 10000 daily ops reached"))
	tier, err = router.Publish(ctx, env)
	if err != nil || tier != "upstash_qstash" {
		t.Fatalf("expected upstash_qstash, got tier=%q err=%v", tier, err)
	}

	// Excluding upstash_qstash (loop guard on webhook callback) when p1-p4 fail returns ErrAllProvidersFailed
	_, err = router.Publish(ctx, env, "upstash_qstash")
	if !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("expected ErrAllProvidersFailed when upstash_qstash excluded, got %v", err)
	}

	// 6. All 5 fail -> returns ErrAllProvidersFailed so worker triggers Postgres in-process fallback
	p5.setErr(errors.New("qstash daily quota 500 msgs exhausted"))
	_, err = router.Publish(ctx, env)
	if !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("expected ErrAllProvidersFailed when all tiers down, got %v", err)
	}

	// 7. Advance clock past cooldown & restore p1 -> automatically recovers primary!
	p1.setErr(nil)
	nowMu.Lock()
	now = now.Add(31 * time.Second)
	nowMu.Unlock()

	tier, err = router.Publish(ctx, env)
	if err != nil || tier != "rabbitmq_primary" {
		t.Fatalf("expected auto-recovery back to rabbitmq_primary, got tier=%q err=%v", tier, err)
	}
}

func TestSQSProviderAndPollerSigV4AndXML(t *testing.T) {
	var mu sync.Mutex
	var sentForms []url.Values
	var authHeaders []string
	var deleted []string
	var served atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, err := url.ParseQuery(string(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		action := form.Get("Action")

		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		mu.Unlock()

		switch action {
		case "SendMessage":
			mu.Lock()
			sentForms = append(sentForms, form)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(`<SendMessageResponse><SendMessageResult><MessageId>m-1</MessageId></SendMessageResult></SendMessageResponse>`))
		case "ReceiveMessage":
			mu.Lock()
			var firstBody string
			var attrName, attrVal string
			if len(sentForms) > 0 && served.CompareAndSwap(false, true) {
				firstBody = sentForms[0].Get("MessageBody")
				attrName = sentForms[0].Get("MessageAttribute.1.Name")
				attrVal = sentForms[0].Get("MessageAttribute.1.Value.StringValue")
			}
			mu.Unlock()

			w.Header().Set("Content-Type", "text/xml")
			if firstBody == "" {
				_, _ = w.Write([]byte(`<ReceiveMessageResponse><ReceiveMessageResult></ReceiveMessageResult></ReceiveMessageResponse>`))
				return
			}
			_, _ = fmt.Fprintf(w, `<ReceiveMessageResponse><ReceiveMessageResult>
				<Message>
					<MessageId>sqs-msg-1</MessageId>
					<ReceiptHandle>rcpt-1</ReceiptHandle>
					<Body>%s</Body>
					<MessageAttribute><Name>%s</Name><Value><DataType>String</DataType><StringValue>%s</StringValue></Value></MessageAttribute>
				</Message>
			</ReceiveMessageResult></ReceiveMessageResponse>`, firstBody, attrName, attrVal)
		case "DeleteMessage":
			mu.Lock()
			deleted = append(deleted, form.Get("ReceiptHandle"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unknown action", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	queueURL := srv.URL + "/000000000000/scandrix-jobs-fallback.fifo"
	prov := NewSQSProvider(SQSConfig{
		QueueURL:        queueURL,
		Region:          "ap-south-1",
		AccessKeyID:     "AKIATESTKEYID",
		SecretAccessKey: "test-secret-access-key",
	})
	if prov == nil {
		t.Fatal("expected non-nil SQSProvider")
	}

	ctx := context.Background()
	env := Wrap("scandrix.reviews.v1", "", "scandrix.reviews.v1", 9, "ws-42", 0, []byte(`{"pr":42}`))
	if err := prov.Publish(ctx, env); err != nil {
		t.Fatalf("SQS Publish failed: %v", err)
	}

	mu.Lock()
	if len(sentForms) != 1 {
		t.Fatalf("expected 1 SendMessage request, got %d", len(sentForms))
	}
	f := sentForms[0]
	if f.Get("MessageGroupId") != "ws-42" || f.Get("MessageDeduplicationId") != env.ID {
		t.Fatalf("expected FIFO group/dedup IDs, got group=%q dedup=%q", f.Get("MessageGroupId"), f.Get("MessageDeduplicationId"))
	}
	if len(authHeaders) == 0 || !strings.Contains(authHeaders[0], "AWS4-HMAC-SHA256 Credential=AKIATESTKEYID/") || !strings.Contains(authHeaders[0], "/ap-south-1/sqs/aws4_request") {
		t.Fatalf("expected AWS SigV4 SQS header, got %v", authHeaders)
	}
	mu.Unlock()

	var received []Envelope
	var recvMu sync.Mutex
	pollCtx, cancel := context.WithCancel(ctx)
	poller := NewSQSPoller(prov.Client(), queueURL, "scandrix.reviews.v1", func(_ context.Context, e Envelope) error {
		recvMu.Lock()
		received = append(received, e)
		recvMu.Unlock()
		return nil
	}, nil)
	poller.pollInterval = 20 * time.Millisecond
	poller.Start(pollCtx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		dLen := len(deleted)
		mu.Unlock()
		if dLen == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	poller.Stop()

	recvMu.Lock()
	if len(received) != 1 || received[0].WorkspaceID != "ws-42" || received[0].Topic != "scandrix.reviews.v1" {
		t.Fatalf("unexpected SQS polled envelopes: %+v", received)
	}
	recvMu.Unlock()

	mu.Lock()
	if len(deleted) != 1 || deleted[0] != "rcpt-1" {
		t.Fatalf("expected rcpt-1 deleted, got %v", deleted)
	}
	mu.Unlock()

	// Verify automatic gzip compression triggers above sqsCompressThresholdBytes
	huge := strings.Repeat("a", sqsCompressThresholdBytes+1024)
	if err := prov.Client().SendMessage(ctx, queueURL, huge, "g1", "d1", nil); err != nil {
		t.Fatalf("large SendMessage failed: %v", err)
	}
	mu.Lock()
	compressedBody := sentForms[1].Get("MessageBody")
	isCompAttr := ""
	for i := 1; i <= 3; i++ {
		if sentForms[1].Get(fmt.Sprintf("MessageAttribute.%d.Name", i)) == "IsCompressed" {
			isCompAttr = sentForms[1].Get(fmt.Sprintf("MessageAttribute.%d.Value.StringValue", i))
		}
	}
	mu.Unlock()
	if len(compressedBody) >= len(huge) || isCompAttr != "true" {
		t.Fatalf("expected compressed SQS payload with IsCompressed=true, got len=%d attr=%q", len(compressedBody), isCompAttr)
	}
	decoded, err := DecodeSQSMessageBody(compressedBody, map[string]string{"IsCompressed": isCompAttr})
	if err != nil || string(decoded) != huge {
		t.Fatalf("compressed payload roundtrip failed: err=%v len=%d", err, len(decoded))
	}
}

func TestCloudflareQueuesPublishPullAck(t *testing.T) {
	var mu sync.Mutex
	var stored []json.RawMessage
	var acks []string
	var retries []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cf-queue-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(r.URL.Path, "/accounts/acc1/queues/q1/messages"):
			var req struct {
				Body json.RawMessage `json:"body"`
			}
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			stored = append(stored, req.Body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true,"errors":[],"messages":[],"result":{"id":"cf-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/accounts/acc1/queues/q1/messages/pull"):
			mu.Lock()
			batch := stored
			stored = nil
			mu.Unlock()
			msgs := make([]map[string]any, 0, len(batch))
			for idx, b := range batch {
				msgs = append(msgs, map[string]any{
					"id":           fmt.Sprintf("cf-msg-%d", idx+1),
					"body":         b,
					"attempts":     1,
					"timestamp_ms": time.Now().UnixMilli(),
					"lease_id":     fmt.Sprintf("lease-%d", idx+1),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result": map[string]any{
					"messages": msgs,
				},
			})
		case strings.HasSuffix(r.URL.Path, "/accounts/acc1/queues/q1/messages/ack"):
			var req struct {
				Acks []struct {
					LeaseID string `json:"lease_id"`
				} `json:"acks"`
				Retries []struct {
					LeaseID string `json:"lease_id"`
				} `json:"retries"`
			}
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			for _, a := range req.Acks {
				acks = append(acks, a.LeaseID)
			}
			for _, rt := range req.Retries {
				retries = append(retries, rt.LeaseID)
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cf := NewCloudflareProvider(CloudflareConfig{
		BaseURL:      srv.URL,
		AccountID:    "acc1",
		QueueID:      "q1",
		APIToken:     "cf-queue-token",
		PollInterval: 50 * time.Millisecond,
	})
	if cf == nil {
		t.Fatal("expected non-nil CloudflareProvider")
	}

	ctx := context.Background()
	env1 := Wrap("scandrix.reviews.v1", "", "scandrix.reviews.v1", 5, "ws-ok", 0, []byte(`{"ok":true}`))
	env2 := Wrap("scandrix.billing.v1", "", "scandrix.billing.v1", 1, "ws-retry", 0, []byte(`{"ok":false}`))
	if err := cf.Publish(ctx, env1); err != nil {
		t.Fatalf("cf publish 1 failed: %v", err)
	}
	if err := cf.Publish(ctx, env2); err != nil {
		t.Fatalf("cf publish 2 failed: %v", err)
	}

	pollCtx, cancel := context.WithCancel(ctx)
	poller := NewCloudflarePoller(cf.Client(), "scandrix.reviews.v1", 25*time.Millisecond, cf.WakeChannel(), func(_ context.Context, e Envelope) error {
		if e.WorkspaceID == "ws-retry" {
			return errors.New("transient downstream timeout")
		}
		return nil
	}, nil)
	poller.Start(pollCtx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := len(acks) == 1 && len(retries) == 1
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	poller.Stop()

	mu.Lock()
	defer mu.Unlock()
	if len(acks) != 1 || acks[0] != "lease-1" || len(retries) != 1 || retries[0] != "lease-2" {
		t.Fatalf("unexpected acks/retries: acks=%v retries=%v", acks, retries)
	}
}

func TestQStashPublishAndSignatureVerification(t *testing.T) {
	var publishedPath, authHdr, retriesHdr, delayHdr, dedupHdr string
	var publishedBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		publishedPath = r.URL.Path
		authHdr = r.Header.Get("Authorization")
		retriesHdr = r.Header.Get("Upstash-Retries")
		delayHdr = r.Header.Get("Upstash-Delay")
		dedupHdr = r.Header.Get("Upstash-Deduplication-Id")
		publishedBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"messageId":"msg_123"}`))
	}))
	defer srv.Close()

	callbackURL := "https://hooks.scandrix.dev/webhooks/qstash"
	qs := NewQStashProvider(QStashConfig{
		URL:         srv.URL,
		Token:       "qstash-secret-token",
		CallbackURL: callbackURL,
	})
	if qs == nil {
		t.Fatal("expected non-nil QStashProvider")
	}

	env := Wrap("scandrix.reviews.v1", "", "scandrix.reviews.v1", 9, "ws-9", 5000, []byte(`{"pr":99}`))
	if err := qs.Publish(context.Background(), env); err != nil {
		t.Fatalf("qstash publish failed: %v", err)
	}
	if !strings.HasSuffix(publishedPath, "/v2/publish/"+callbackURL) {
		t.Fatalf("unexpected QStash publish path: %q", publishedPath)
	}
	if authHdr != "Bearer qstash-secret-token" || retriesHdr != "3" || delayHdr != "5s" || dedupHdr != env.ID {
		t.Fatalf("unexpected QStash headers: auth=%q retries=%q delay=%q dedup=%q", authHdr, retriesHdr, delayHdr, dedupHdr)
	}

	const currentKey = "sig_current_secret"
	const nextKey = "sig_next_secret"
	verifier := NewQStashVerifier(currentKey, nextKey, callbackURL)

	signJWT := func(secret, iss, sub string, expOffset time.Duration, body []byte) string {
		sum := sha256.Sum256(body)
		claims := qstashClaims{
			Body: base64.RawURLEncoding.EncodeToString(sum[:]),
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer:    iss,
				Subject:   sub,
				IssuedAt:  jwt.NewNumericDate(time.Now().UTC()),
				NotBefore: jwt.NewNumericDate(time.Now().UTC().Add(-time.Minute)),
				ExpiresAt: jwt.NewNumericDate(time.Now().UTC().Add(expOffset)),
			},
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		s, err := tok.SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("sign jwt: %v", err)
		}
		return s
	}

	var dispatched Envelope
	handler := NewQStashHTTPHandler(verifier, func(_ context.Context, e Envelope) error {
		dispatched = e
		return nil
	}, nil)

	// 1. Missing signature -> 401
	req := httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(publishedBody)))
	rec := httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on missing Upstash-Signature, got %d", rec.Code)
	}

	// 2. Tampered body -> 401
	validSig := signJWT(currentKey, "Upstash", callbackURL, 5*time.Minute, publishedBody)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(publishedBody)+" "))
	req.Header.Set("Upstash-Signature", validSig)
	rec = httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on tampered body, got %d", rec.Code)
	}

	// 3. Expired token -> 401
	expiredSig := signJWT(currentKey, "Upstash", callbackURL, -5*time.Minute, publishedBody)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(publishedBody)))
	req.Header.Set("Upstash-Signature", expiredSig)
	rec = httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on expired JWT, got %d", rec.Code)
	}

	// 4. Subject mismatch -> 401
	wrongSub := signJWT(currentKey, "Upstash", "https://evil.example/hook", 5*time.Minute, publishedBody)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(publishedBody)))
	req.Header.Set("Upstash-Signature", wrongSub)
	rec = httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on subject mismatch, got %d", rec.Code)
	}

	// 5. Fail-closed when unconfigured -> 503
	unconfiguredHandler := NewQStashHTTPHandler(NewQStashVerifier("", "", callbackURL), func(_ context.Context, _ Envelope) error { return nil }, nil)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(publishedBody)))
	req.Header.Set("Upstash-Signature", validSig)
	rec = httptest.NewRecorder()
	unconfiguredHandler(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 fail-closed when signing keys empty, got %d", rec.Code)
	}

	// 6. Valid current key -> 200 & Envelope dispatched
	req = httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(publishedBody)))
	req.Header.Set("Upstash-Signature", validSig)
	rec = httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusOK || dispatched.ID != env.ID || dispatched.Topic != "scandrix.reviews.v1" {
		t.Fatalf("expected 200 with envelope dispatched, code=%d env=%+v", rec.Code, dispatched)
	}

	// 7. Key rotation (next key) -> 200
	rotatedSig := signJWT(nextKey, "Upstash", callbackURL, 5*time.Minute, publishedBody)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/qstash", strings.NewReader(string(publishedBody)))
	req.Header.Set("Upstash-Signature", rotatedSig)
	rec = httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for rotated next signing key, got %d", rec.Code)
	}
}
