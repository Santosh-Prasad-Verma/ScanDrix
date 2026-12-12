package email_providers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type failingEmailProvider struct {
	err error
}

func (f *failingEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	return f.err
}

func TestDualRailEmailProvider_PrimarySuccess(t *testing.T) {
	primary := NewMemoryEmailProvider()
	fallback := NewMemoryEmailProvider()

	dual := NewDualRailEmailProvider(primary, fallback)

	msg := EmailMessage{
		From:    "alert@scandrix.dev",
		To:      "security@acme.io",
		Subject: "Critical Alert",
		HTML:    "<p>Alert</p>",
	}

	err := dual.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	if len(primary.Sent) != 1 {
		t.Errorf("expected 1 message in primary, got %d", len(primary.Sent))
	}
	if len(fallback.Sent) != 0 {
		t.Errorf("expected 0 messages in fallback, got %d", len(fallback.Sent))
	}
}

func TestDualRailEmailProvider_FallbackOnPrimaryFailure(t *testing.T) {
	primary := &failingEmailProvider{err: errors.New("resend 429 quota exhausted")}
	fallback := NewMemoryEmailProvider()

	dual := NewDualRailEmailProvider(primary, fallback)

	msg := EmailMessage{
		From:    "alert@scandrix.dev",
		To:      "security@acme.io",
		Subject: "Critical Alert",
		HTML:    "<p>Alert</p>",
	}

	err := dual.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	if len(fallback.Sent) != 1 {
		t.Errorf("expected fallback to receive message, got %d", len(fallback.Sent))
	}
}

func TestResendEmailProvider_SendsJSONAndValidatesAPIKey(t *testing.T) {
	missing := NewResendEmailProvider("")
	if err := missing.Send(context.Background(), EmailMessage{
		To:      "dev@acme.io",
		Subject: "Test",
		HTML:    "<p>Hi</p>",
	}); err == nil {
		t.Fatal("expected error when Resend API key is empty")
	}

	var mu sync.Mutex
	var authHeader string
	var body map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		authHeader = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode resend body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"resend_msg_1"}`))
	}))
	defer srv.Close()

	provider := NewResendEmailProvider("re_test_123", WithBaseURL(srv.URL))
	if err := provider.Send(context.Background(), EmailMessage{
		From:    "ScanDrix <no-reply@scandrix.dev>",
		To:      "alice@acme.io",
		Subject: "Confirm Account",
		HTML:    "<p>Confirm your email</p>",
	}); err != nil {
		t.Fatalf("unexpected error sending via ResendEmailProvider: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if authHeader != "Bearer re_test_123" {
		t.Fatalf("expected Bearer auth header, got %q", authHeader)
	}
	if body["subject"] != "Confirm Account" {
		t.Fatalf("expected subject 'Confirm Account', got %v", body["subject"])
	}
}
