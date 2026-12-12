package mailer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewSMTPSender_UsesBoundedHTTPClient(t *testing.T) {
	sender := NewSMTPSender(SMTPConfig{
		Host: "smtp.resend.com",
		Port: 587,
	})
	if sender.httpClient == nil {
		t.Fatal("expected non-nil bounded HTTP client on SMTPSender")
	}
	if sender.httpClient == http.DefaultClient {
		t.Fatal("SMTPSender must not use unbounded http.DefaultClient")
	}
	if sender.httpClient.Timeout != 10*time.Second {
		t.Fatalf("expected 10s HTTP timeout, got %v", sender.httpClient.Timeout)
	}
	tr, ok := sender.httpClient.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected *http.Transport, got %T", sender.httpClient.Transport)
	}
	if tr.TLSHandshakeTimeout <= 0 || tr.IdleConnTimeout <= 0 {
		t.Fatalf("expected positive transport timeouts, got TLSHandshake=%v IdleConn=%v", tr.TLSHandshakeTimeout, tr.IdleConnTimeout)
	}
}

func TestSendPasswordResetEmail_ResendRetriesPreserveIdempotencyKeyAndMessageID(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "re_test_idempotent_key")

	var (
		mu              sync.Mutex
		idempotencyKeys []string
		messageIDs      []string
		attempt         int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Headers map[string]string `json:"headers"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode resend payload: %v", err)
		}

		mu.Lock()
		attempt++
		curAttempt := attempt
		idempotencyKeys = append(idempotencyKeys, r.Header.Get("Idempotency-Key"))
		messageIDs = append(messageIDs, payload.Headers["Message-ID"])
		mu.Unlock()

		switch curAttempt {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limited"}`))
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"upstream failure"}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"email_retry_ok"}`))
		}
	}))
	defer srv.Close()

	sender := NewSMTPSender(SMTPConfig{
		From:           "ScanDrix <no-reply@scandrix.dev>",
		ResendEndpoint: srv.URL,
	})

	err := sender.SendPasswordResetEmail(
		context.Background(),
		"security@acme.dev",
		"https://app.scandrix.dev/reset-password?token=tok123",
	)
	if err != nil {
		t.Fatalf("expected eventual success across Resend retries, got: %v", err)
	}

	if len(idempotencyKeys) != 3 {
		t.Fatalf("expected 3 attempts, got %d", len(idempotencyKeys))
	}
	for i, k := range idempotencyKeys {
		if k == "" {
			t.Fatalf("attempt %d missing Idempotency-Key header", i+1)
		}
		if k != idempotencyKeys[0] {
			t.Fatalf("attempt %d Idempotency-Key drifted: %q vs %q", i+1, k, idempotencyKeys[0])
		}
	}
	for i, mid := range messageIDs {
		if !strings.HasPrefix(mid, "<") || !strings.HasSuffix(mid, ">") {
			t.Fatalf("attempt %d invalid RFC Message-ID %q", i+1, mid)
		}
		if mid != messageIDs[0] {
			t.Fatalf("attempt %d Message-ID drifted: %q vs %q", i+1, mid, messageIDs[0])
		}
	}
}

func TestSendPasswordResetEmail_BoundedTimeoutFailsClosedWithoutHang(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "re_test_timeout_key")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1 * time.Second):
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	defer srv.Close()

	sender := NewSMTPSender(SMTPConfig{
		From:           "ScanDrix <no-reply@scandrix.dev>",
		ResendEndpoint: srv.URL,
	})
	sender.httpClient = &http.Client{Timeout: 80 * time.Millisecond}

	start := time.Now()
	err := sender.SendPasswordResetEmail(
		context.Background(),
		"security@acme.dev",
		"https://app.scandrix.dev/reset-password?token=tok_timeout",
	)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error when upstream Resend endpoint times out")
	}
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("expected bounded fail-closed latency, took %v", elapsed)
	}
}
