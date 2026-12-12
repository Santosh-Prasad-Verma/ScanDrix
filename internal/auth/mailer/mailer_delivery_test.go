package mailer_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/email_providers"
	"github.com/scandrix/backend/internal/notifications/templates"
)

func TestResendDeliversWithoutSMTPHostAndIncludesPlainText(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "re_live_unit_test_key")

	var mu sync.Mutex
	var capturedAuth string
	var capturedPayload map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		capturedAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&capturedPayload); err != nil {
			t.Errorf("decode resend payload: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"email_123"}`))
	}))
	defer srv.Close()

	sender := mailer.NewSender(mailer.SMTPConfig{
		From:           "ScanDrix <no-reply@scandrix.dev>",
		ResendEndpoint: srv.URL,
	})
	if _, isUnconf := sender.(mailer.UnconfiguredSender); isUnconf {
		t.Fatalf("expected configured sender when RESEND_API_KEY is set with empty SMTP_HOST")
	}

	err := sender.SendPasswordResetEmail(context.Background(), "alice@acme.dev", "https://app.scandrix.dev/reset-password?token=tok_1")
	if err != nil {
		t.Fatalf("expected Resend delivery without SMTP_HOST to succeed, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if capturedAuth != "Bearer re_live_unit_test_key" {
		t.Fatalf("expected Bearer token header, got %q", capturedAuth)
	}
	htmlBody, _ := capturedPayload["html"].(string)
	textBody, _ := capturedPayload["text"].(string)
	if !strings.Contains(htmlBody, "https://app.scandrix.dev/reset-password?token=tok_1") {
		t.Fatalf("expected reset URL in html body")
	}
	if strings.TrimSpace(textBody) == "" || !strings.Contains(textBody, "https://app.scandrix.dev/reset-password?token=tok_1") {
		t.Fatalf("expected non-empty plain-text fallback containing reset URL, got %q", textBody)
	}
	if strings.Contains(textBody, "<table") || strings.Contains(textBody, "<style") {
		t.Fatalf("expected plain-text fallback to strip HTML markup, got %q", textBody)
	}
}

func TestDirectSMTPSenderWithoutHostOrResendFailsLoudly(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "")
	s := mailer.NewSMTPSender(mailer.SMTPConfig{From: "no-reply@scandrix.dev"})
	err := s.SendEmailConfirmation(context.Background(), "alice@acme.dev", "https://app.scandrix.dev/confirm?t=1")
	if !errors.Is(err, mailer.ErrSMTPNotConfigured) {
		t.Fatalf("expected ErrSMTPNotConfigured when neither SMTP host nor Resend key exists, got %v", err)
	}
}

func TestSMTPDispatchesMultipartTextAndHTML(t *testing.T) {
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
			case strings.HasPrefix(upper, "MAIL FROM:"):
				writeLine("250 OK")
			case strings.HasPrefix(upper, "RCPT TO:"):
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
	sender := mailer.NewSender(mailer.SMTPConfig{
		Host: "127.0.0.1",
		Port: tcpAddr.Port,
		From: "ScanDrix <no-reply@scandrix.dev>",
	})
	err = sender.SendPasswordResetWithDetailsEmail(context.Background(), "dev@acme.dev", templates.PasswordResetDetails{
		ResetURL:  "https://app.scandrix.dev/reset-password?token=smtp_tok",
		IPAddress: "203.0.113.10",
		Device:    "Firefox / Linux",
	})
	if err != nil {
		t.Fatalf("expected mock SMTP delivery to succeed, got %v", err)
	}
	<-done

	msgMu.Lock()
	body := rawMessage.String()
	msgMu.Unlock()

	if !strings.Contains(body, "Content-Type: multipart/alternative;") {
		t.Fatalf("expected multipart/alternative Content-Type header, got:\n%s", body)
	}
	if !strings.Contains(body, "Content-Type: text/plain; charset=UTF-8") {
		t.Fatalf("expected text/plain MIME part, got:\n%s", body)
	}
	if !strings.Contains(body, "Content-Type: text/html; charset=UTF-8") {
		t.Fatalf("expected text/html MIME part, got:\n%s", body)
	}
	if !strings.Contains(body, "https://app.scandrix.dev/reset-password?token=smtp_tok") {
		t.Fatalf("expected reset URL in MIME payload")
	}
}

func TestMailerRetriesTransientFailuresAndDoesNotRetryPermanent400(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "re_live_retry_test_key")

	var mu sync.Mutex
	attempts := 0
	statusSeq := []int{http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusOK}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		idx := attempts
		attempts++
		mu.Unlock()
		status := http.StatusOK
		if idx < len(statusSeq) {
			status = statusSeq[idx]
		}
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"id":"email_retry_ok"}`))
		} else {
			_, _ = w.Write([]byte(`{"message":"transient upstream error"}`))
		}
	}))
	defer srv.Close()

	sender := mailer.NewSender(mailer.SMTPConfig{
		From:           "ScanDrix <no-reply@scandrix.dev>",
		ResendEndpoint: srv.URL,
	})
	if err := sender.SendPasswordResetEmail(context.Background(), "retry@acme.dev", "https://app.scandrix.dev/reset?t=1"); err != nil {
		t.Fatalf("expected Resend retry sequence (503 -> 429 -> 200) to succeed, got %v", err)
	}
	mu.Lock()
	gotAttempts := attempts
	mu.Unlock()
	if gotAttempts != 3 {
		t.Fatalf("expected 3 attempts across transient 503/429 failures, got %d", gotAttempts)
	}

	// Permanent 400 client error must NOT burn retry budget.
	permCalls := 0
	permSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		permCalls++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"invalid recipient"}`))
	}))
	defer permSrv.Close()

	permSender := mailer.NewSender(mailer.SMTPConfig{
		From:           "ScanDrix <no-reply@scandrix.dev>",
		ResendEndpoint: permSrv.URL,
	})
	if err := permSender.SendPasswordResetEmail(context.Background(), "bad@acme.dev", "https://app.scandrix.dev/reset?t=2"); err == nil {
		t.Fatal("expected permanent 400 error to fail")
	}
	mu.Lock()
	gotPerm := permCalls
	mu.Unlock()
	if gotPerm != 1 {
		t.Fatalf("expected permanent 400 error not to retry, got %d calls", gotPerm)
	}
}

type spyDLQStore struct {
	entries []mailer.DeadLetterEntry
}

func (s *spyDLQStore) EnqueueEmailDeadLetter(_ context.Context, entry mailer.DeadLetterEntry) error {
	s.entries = append(s.entries, entry)
	return nil
}

func TestMailerEnqueuesRetryableEmailsToDeadLetterAndExcludesSecrets(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "re_live_dlq_test_key")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"message":"upstream maintenance"}`))
	}))
	defer srv.Close()

	dlq := &spyDLQStore{}
	sender := mailer.NewSMTPSender(mailer.SMTPConfig{
		From:           "ScanDrix <no-reply@scandrix.dev>",
		ResendEndpoint: srv.URL,
	})
	sender.ConfigureDeadLetter(dlq)

	// 1. Sensitive token-bearing emails must NEVER be persisted into DLQ.
	if err := sender.SendPasswordResetEmail(context.Background(), "sec@acme.dev", "https://app.scandrix.dev/reset?token=secret123"); err == nil {
		t.Fatal("expected reset email delivery failure on 503")
	}
	if len(dlq.entries) != 0 {
		t.Fatalf("expected password reset token email NOT to be stored in DLQ, got %d", len(dlq.entries))
	}

	// 2. Retryable billing/onboarding emails MUST enqueue into DLQ after inline retries fail.
	if err := sender.SendNewUserWelcomeEmail(context.Background(), "founder@acme.dev", "Alice", "https://app.scandrix.dev/dashboard"); err == nil {
		t.Fatal("expected welcome email delivery failure on 503")
	}
	if len(dlq.entries) != 1 {
		t.Fatalf("expected 1 DLQ entry for failed welcome email, got %d", len(dlq.entries))
	}
	if dlq.entries[0].Recipient != "founder@acme.dev" || dlq.entries[0].Category != mailer.CategoryOnboarding {
		t.Fatalf("unexpected DLQ entry metadata: %+v", dlq.entries[0])
	}
}

func TestResendHTTPFailureFallsBackToBrevoSMTP(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock brevo smtp: %v", err)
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
		writeLine("220 smtp-relay.brevo.com ESMTP Mock")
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
				writeLine("250-smtp-relay.brevo.com")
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

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"daily limit exceeded"}`))
	}))
	defer srv.Close()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	sender := mailer.NewSender(mailer.SMTPConfig{
		Host:           "smtp.resend.com",
		Port:           587,
		Username:       "resend",
		Password:       "re_live_rate_limited_key",
		From:           "ScanDrix <no-reply@scandrix.dev>",
		ResendAPIKey:   "re_live_rate_limited_key",
		ResendEndpoint: srv.URL,
		Fallback: &mailer.SMTPConfig{
			Host: "127.0.0.1",
			Port: tcpAddr.Port,
			From: "brevo-fallback@scandrix.dev",
		},
	})

	if err := sender.SendEmailConfirmation(context.Background(), "alice@acme.dev", "https://app.scandrix.dev/confirm?token=abc"); err != nil {
		t.Fatalf("expected Resend 429 to fail over cleanly to Brevo SMTP fallback, got %v", err)
	}
	<-done

	msgMu.Lock()
	captured := rawMessage.String()
	msgMu.Unlock()
	if !strings.Contains(captured, "https://app.scandrix.dev/confirm?token=abc") {
		t.Fatalf("expected confirmation link delivered via Brevo SMTP fallback, got:\n%s", captured)
	}
}

func TestNewSenderFromConfigAndFallbackEmailProvider(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "")

	// When only a notification HTTP email provider key is configured, NewSenderFromConfig returns *SMTPSender.
	sender := mailer.NewSenderFromConfig(&config.Config{
		MailerSendAPIKey: "mlsn_test_only_configured",
		MailerSendFrom:   "no-reply@scandrix.dev",
		DefaultEmailFrom: "no-reply@scandrix.dev",
	})
	if _, isUnconfigured := sender.(mailer.UnconfiguredSender); isUnconfigured {
		t.Fatalf("expected configured sender when MailerSendAPIKey is set, got UnconfiguredSender")
	}

	// Fallback email provider runs when Resend HTTP fails and no SMTP fallback host is reachable.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"rate limited"}`))
	}))
	defer failSrv.Close()

	mem := email_providers.NewMemoryEmailProvider()
	smtpSender := mailer.NewSMTPSender(mailer.SMTPConfig{
		From:           "ScanDrix <no-reply@scandrix.dev>",
		ResendAPIKey:   "re_test_fallback",
		ResendEndpoint: failSrv.URL,
	})
	smtpSender.ConfigureFallbackEmailProvider(mem)

	if err := smtpSender.SendNewUserWelcomeEmail(context.Background(), "oauth-user@acme.dev", "Rohan", "https://app.scandrix.dev/dashboard"); err != nil {
		t.Fatalf("expected fallbackEmailProvider to deliver after Resend failure, got %v", err)
	}
	if len(mem.Sent) != 1 || mem.Sent[0].To != "oauth-user@acme.dev" {
		t.Fatalf("expected 1 message delivered via fallback provider, got %+v", mem.Sent)
	}
}
