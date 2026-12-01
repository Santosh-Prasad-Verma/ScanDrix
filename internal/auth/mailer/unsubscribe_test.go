package mailer_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/notifications/templates"
)

type spyUnsubscribeStore struct {
	mu      sync.Mutex
	optedOut map[string]bool
}

func newSpyUnsubscribeStore() *spyUnsubscribeStore {
	return &spyUnsubscribeStore{optedOut: make(map[string]bool)}
}

func (s *spyUnsubscribeStore) SetOptOut(email, category string, opted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.optedOut[strings.ToLower(strings.TrimSpace(email))+":"+category] = opted
}

func (s *spyUnsubscribeStore) IsEmailCategoryUnsubscribed(_ context.Context, email, category string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.optedOut[strings.ToLower(strings.TrimSpace(email))+":"+category], nil
}

func TestUnsubscribeTokenSignVerifyTamperAndExpiry(t *testing.T) {
	const secret = "test-unsubscribe-hmac-secret-32-bytes"
	now := time.Now().UTC()

	tok, err := mailer.CreateUnsubscribeToken("Alice@Acme.Dev", mailer.CategoryOnboarding, secret, now)
	if err != nil {
		t.Fatalf("CreateUnsubscribeToken unexpected error: %v", err)
	}

	email, category, err := mailer.VerifyUnsubscribeToken(tok, secret)
	if err != nil {
		t.Fatalf("VerifyUnsubscribeToken unexpected error: %v", err)
	}
	if email != "alice@acme.dev" || category != mailer.CategoryOnboarding {
		t.Fatalf("unexpected decoded claims: email=%q category=%q", email, category)
	}

	if _, _, err := mailer.VerifyUnsubscribeToken(tok+"tamper", secret); err == nil {
		t.Fatal("expected tampered token to be rejected")
	}
	if _, _, err := mailer.VerifyUnsubscribeToken(tok, "wrong-secret-0000000000000000000000"); err == nil {
		t.Fatal("expected wrong signing secret to be rejected")
	}
	if _, err := mailer.CreateUnsubscribeToken("alice@acme.dev", "security_alerts", secret, now); err == nil {
		t.Fatal("expected non-unsubscribeable category to be rejected")
	}

	expiredTok, err := mailer.CreateUnsubscribeToken("alice@acme.dev", mailer.CategoryMarketing, secret, now.Add(-365*24*time.Hour))
	if err != nil {
		t.Fatalf("CreateUnsubscribeToken expired fixture error: %v", err)
	}
	if _, _, err := mailer.VerifyUnsubscribeToken(expiredTok, secret); err == nil {
		t.Fatal("expected year-old unsubscribe token to fail expiry verification")
	}
}

func TestResendCategorizedHeadersSuppressionAndSecurityBypass(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "re_live_unsub_test_key")

	const signingSecret = "test-unsubscribe-hmac-secret-32-bytes"

	var mu sync.Mutex
	var calls []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode resend payload: %v", err)
		}
		mu.Lock()
		calls = append(calls, payload)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"email_unsub_1"}`))
	}))
	defer srv.Close()

	store := newSpyUnsubscribeStore()
	sender := mailer.NewSMTPSender(mailer.SMTPConfig{
		From:           "ScanDrix <no-reply@scandrix.dev>",
		ResendEndpoint: srv.URL,
	})
	sender.ConfigureUnsubscribe(store, signingSecret, "https://app.scandrix.dev")

	// 1. Non-security onboarding email emits RFC 8058 one-click headers.
	if err := sender.SendNewUserWelcomeEmail(context.Background(), "alice@acme.dev", "Alice", "https://app.scandrix.dev/dashboard"); err != nil {
		t.Fatalf("SendNewUserWelcomeEmail failed: %v", err)
	}

	mu.Lock()
	if len(calls) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 Resend call, got %d", len(calls))
	}
	hdrs, _ := calls[0]["headers"].(map[string]any)
	mu.Unlock()

	listUnsub, _ := hdrs["List-Unsubscribe"].(string)
	listPost, _ := hdrs["List-Unsubscribe-Post"].(string)
	if !strings.HasPrefix(listUnsub, "<https://app.scandrix.dev/api/v1/email/unsubscribe?token=") || !strings.HasSuffix(listUnsub, ">") {
		t.Fatalf("expected RFC 2369 List-Unsubscribe URL header, got %q", listUnsub)
	}
	if listPost != "List-Unsubscribe=One-Click" {
		t.Fatalf("expected RFC 8058 List-Unsubscribe-Post header, got %q", listPost)
	}

	rawURL := strings.TrimSuffix(strings.TrimPrefix(listUnsub, "<"), ">")
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse List-Unsubscribe URL: %v", err)
	}
	tok := parsed.Query().Get("token")
	gotEmail, gotCat, err := mailer.VerifyUnsubscribeToken(tok, signingSecret)
	if err != nil {
		t.Fatalf("verify emitted unsubscribe token: %v", err)
	}
	if gotEmail != "alice@acme.dev" || gotCat != mailer.CategoryOnboarding {
		t.Fatalf("unexpected token claims: %q %q", gotEmail, gotCat)
	}

	// 2. After opting out of onboarding, onboarding email is suppressed without error.
	store.SetOptOut("alice@acme.dev", mailer.CategoryOnboarding, true)
	if err := sender.SendNewUserWelcomeEmail(context.Background(), "alice@acme.dev", "Alice", "https://app.scandrix.dev/dashboard"); err != nil {
		t.Fatalf("expected suppressed send to return nil, got %v", err)
	}
	mu.Lock()
	afterSuppressed := len(calls)
	mu.Unlock()
	if afterSuppressed != 1 {
		t.Fatalf("expected onboarding email to be suppressed after opt-out, got %d total calls", afterSuppressed)
	}

	// 3. Transactional security & invoice emails are NEVER suppressed even if categories are opted out.
	store.SetOptOut("alice@acme.dev", mailer.CategoryBillingReminders, true)
	store.SetOptOut("alice@acme.dev", mailer.CategoryMarketing, true)
	if err := sender.SendPasswordResetEmail(context.Background(), "alice@acme.dev", "https://app.scandrix.dev/reset?token=r1"); err != nil {
		t.Fatalf("SendPasswordResetEmail failed: %v", err)
	}
	if err := sender.SendPaymentInvoiceEmail(context.Background(), "alice@acme.dev", templates.InvoiceDetails{
		InvoiceNumber: "INV-2026-001",
		PlanTier:      "TEAM",
		AmountFormatted: "$10.00",
	}); err != nil {
		t.Fatalf("SendPaymentInvoiceEmail failed: %v", err)
	}

	mu.Lock()
	finalCount := len(calls)
	mu.Unlock()
	if finalCount != 3 {
		t.Fatalf("expected password reset and invoice emails not to be suppressed, got %d total calls", finalCount)
	}
}

func TestSMTPCategorizedEmitsListUnsubscribeHeaders(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock smtp: %v", err)
	}
	defer ln.Close()

	var msgMu sync.Mutex
	var rawMessage strings.Builder
	done := make(chan struct{})

	go func() {
		defer close(done)
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		writeLine := func(s string) {
			_, _ = fmt.Fprintf(conn, "%s\r\n", s)
		}
		writeLine("220 localhost ESMTP Mock")
		inData := false
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if inData {
				if trimmed == "." {
					inData = false
					writeLine("250 OK queued")
					continue
				}
				msgMu.Lock()
				rawMessage.WriteString(line)
				msgMu.Unlock()
				continue
			}
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				writeLine("250-localhost")
				writeLine("250 OK")
			case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
				writeLine("250 OK")
			case upper == "DATA":
				inData = true
				writeLine("354 End data with <CR><LF>.<CR><LF>")
			case upper == "QUIT":
				writeLine("221 Bye")
				return
			default:
				writeLine("250 OK")
			}
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	sender := mailer.NewSMTPSender(mailer.SMTPConfig{
		Host: "127.0.0.1",
		Port: tcpAddr.Port,
		From: "ScanDrix <no-reply@scandrix.dev>",
	})
	sender.ConfigureUnsubscribe(newSpyUnsubscribeStore(), "test-smtp-unsub-secret-32-bytes", "https://app.scandrix.dev")

	err = sender.SendSpendLimitAlertEmail(context.Background(), "dev@acme.dev", "Dev", "Acme", 90, 9000, 10000, "https://app.scandrix.dev/billing")
	if err != nil {
		t.Fatalf("SendSpendLimitAlertEmail failed: %v", err)
	}
	<-done

	msgMu.Lock()
	body := rawMessage.String()
	msgMu.Unlock()

	if !strings.Contains(body, "List-Unsubscribe: <https://app.scandrix.dev/api/v1/email/unsubscribe?token=") {
		t.Fatalf("expected List-Unsubscribe SMTP header, got:\n%s", body)
	}
	if !strings.Contains(body, "List-Unsubscribe-Post: List-Unsubscribe=One-Click") {
		t.Fatalf("expected List-Unsubscribe-Post SMTP header, got:\n%s", body)
	}
}
