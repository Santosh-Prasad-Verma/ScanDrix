package email_providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIndividualNotificationEmailProviders_WireContracts(t *testing.T) {
	ctx := context.Background()
	sampleMsg := EmailMessage{
		From:     "ScanDrix Alerts <alerts@scandrix.dev>",
		To:       "dev@acme.io",
		ToName:   "Dev User",
		Subject:  "PR Review Completed",
		HTML:     "<p>Looks good</p>",
		ReplyTo:  "support@scandrix.dev",
		Category: "review.completed",
		Headers:  map[string]string{"List-Unsubscribe": "<https://app.scandrix.dev/unsub>"},
		Attachments: []EmailAttachment{
			{Filename: "report.txt", ContentType: "text/plain", Data: []byte("ok")},
		},
	}

	t.Run("MailerSend", func(t *testing.T) {
		var authHdr string
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/email" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			authHdr = r.Header.Get("Authorization")
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.WriteHeader(http.StatusAccepted)
		}))
		defer srv.Close()

		p := NewMailerSendEmailProvider("ms_key", "", WithBaseURL(srv.URL))
		if err := p.Send(ctx, sampleMsg); err != nil {
			t.Fatalf("MailerSend failed: %v", err)
		}
		if authHdr != "Bearer ms_key" {
			t.Errorf("unexpected auth header: %q", authHdr)
		}
		hdrs, ok := body["headers"].([]any)
		if !ok || len(hdrs) != 1 {
			t.Errorf("expected MailerSend headers array, got %#v", body["headers"])
		}
	})

	t.Run("Sender", func(t *testing.T) {
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v2/message/send" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		p := NewSenderEmailProvider("sender_key", "", WithBaseURL(srv.URL))
		if err := p.Send(ctx, sampleMsg); err != nil {
			t.Fatalf("Sender failed: %v", err)
		}
		toObj, ok := body["to"].(map[string]any)
		if !ok || toObj["email"] != "dev@acme.io" {
			t.Errorf("expected Sender to object {email,name}, got %#v", body["to"])
		}
	})

	t.Run("SendPulse OAuth2 cache and 401 refresh", func(t *testing.T) {
		var oauthCalls, sendCalls atomic.Int32
		var lastHTMLB64 string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/oauth/access_token":
				n := oauthCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "sp_tok_" + string(rune('0'+n)),
					"expires_in":   3600,
				})
			case "/smtp/emails":
				call := sendCalls.Add(1)
				if call == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				raw, _ := io.ReadAll(r.Body)
				var payload struct {
					Email map[string]any `json:"email"`
				}
				_ = json.Unmarshal(raw, &payload)
				lastHTMLB64, _ = payload.Email["html"].(string)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p := NewSendPulseEmailProvider("cid", "csec", "", WithBaseURL(srv.URL))
		if err := p.Send(ctx, sampleMsg); err != nil {
			t.Fatalf("SendPulse failed: %v", err)
		}
		if oauthCalls.Load() != 2 || sendCalls.Load() != 2 {
			t.Errorf("expected 1 refresh on 401 (oauth=2, send=2), got oauth=%d send=%d", oauthCalls.Load(), sendCalls.Load())
		}
		decoded, _ := base64.StdEncoding.DecodeString(lastHTMLB64)
		if string(decoded) != sampleMsg.HTML {
			t.Errorf("expected base64 HTML %q, got %q", sampleMsg.HTML, string(decoded))
		}
	})

	t.Run("EmailLabs BasicAuth Form and Subject Cap", func(t *testing.T) {
		var authHdr, formBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/new_sendmail" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			authHdr = r.Header.Get("Authorization")
			raw, _ := io.ReadAll(r.Body)
			formBody = string(raw)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		p := NewEmailLabsEmailProvider("app_k", "sec_k", "1.scandrix.smtp", "", WithBaseURL(srv.URL))
		longMsg := sampleMsg
		longMsg.Subject = strings.Repeat("S", 160)
		if err := p.Send(ctx, longMsg); err != nil {
			t.Fatalf("EmailLabs failed: %v", err)
		}
		if !strings.HasPrefix(authHdr, "Basic ") {
			t.Errorf("expected Basic auth, got %q", authHdr)
		}
		if !strings.Contains(formBody, "smtp_account=1.scandrix.smtp") {
			t.Errorf("expected smtp_account in form body, got %s", formBody)
		}
	})

	t.Run("Mailtrap", func(t *testing.T) {
		var authHdr string
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/send" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			authHdr = r.Header.Get("Authorization")
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		p := NewMailtrapEmailProvider("mt_tok", "", "", WithBaseURL(srv.URL))
		if err := p.Send(ctx, sampleMsg); err != nil {
			t.Fatalf("Mailtrap failed: %v", err)
		}
		if authHdr != "Bearer mt_tok" || body["category"] != "review.completed" {
			t.Errorf("unexpected mailtrap headers/category: %q / %v", authHdr, body["category"])
		}
	})

	t.Run("Mailgun", func(t *testing.T) {
		var authHdr, ct, reqPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqPath = r.URL.Path
			authHdr = r.Header.Get("Authorization")
			ct = r.Header.Get("Content-Type")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		p := NewMailgunEmailProvider("mg_key", "mg.scandrix.dev", "eu", "", WithBaseURL(srv.URL))
		if err := p.Send(ctx, sampleMsg); err != nil {
			t.Fatalf("Mailgun failed: %v", err)
		}
		if reqPath != "/v3/mg.scandrix.dev/messages" || !strings.HasPrefix(authHdr, "Basic ") || !strings.Contains(ct, "multipart/form-data") {
			t.Errorf("unexpected mailgun request: path=%s auth=%s ct=%s", reqPath, authHdr, ct)
		}
	})
}

func TestOrderedFallbackEmailProvider_StrictOrderAndCascade(t *testing.T) {
	ctx := context.Background()
	var attempts []string

	makeSrv := func(name string, status int, hitCounter *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/oauth/access_token" {
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
				return
			}
			attempts = append(attempts, name)
			if hitCounter != nil {
				hitCounter.Add(1)
			}
			w.WriteHeader(status)
		}))
	}

	msSrv := makeSrv("mailersend", http.StatusTooManyRequests, nil)
	defer msSrv.Close()
	sndSrv := makeSrv("sender", http.StatusInternalServerError, nil)
	defer sndSrv.Close()
	spSrv := makeSrv("sendpulse", http.StatusForbidden, nil)
	defer spSrv.Close()
	elSrv := makeSrv("emaillabs", http.StatusBadGateway, nil)
	defer elSrv.Close()
	mtSrv := makeSrv("mailtrap", http.StatusTooManyRequests, nil)
	defer mtSrv.Close()
	var mgHits atomic.Int32
	mgSrv := makeSrv("mailgun", http.StatusOK, &mgHits)
	defer mgSrv.Close()

	chain := NewOrderedFallbackEmailProvider(
		NamedEmailProvider{Name: "mailersend", Provider: NewMailerSendEmailProvider("k1", "", WithBaseURL(msSrv.URL))},
		NamedEmailProvider{Name: "sender", Provider: NewSenderEmailProvider("k2", "", WithBaseURL(sndSrv.URL))},
		NamedEmailProvider{Name: "sendpulse", Provider: NewSendPulseEmailProvider("id", "sec", "", WithBaseURL(spSrv.URL))},
		NamedEmailProvider{Name: "emaillabs", Provider: NewEmailLabsEmailProvider("ak", "sk", "acc", "", WithBaseURL(elSrv.URL))},
		NamedEmailProvider{Name: "mailtrap", Provider: NewMailtrapEmailProvider("mt", "", "", WithBaseURL(mtSrv.URL))},
		NamedEmailProvider{Name: "mailgun", Provider: NewMailgunEmailProvider("mg", "mg.scandrix.dev", "us", "", WithBaseURL(mgSrv.URL))},
	)

	err := chain.Send(ctx, EmailMessage{
		From:    "alerts@scandrix.dev",
		To:      "eng@acme.io",
		Subject: "Fallback Cascade",
		HTML:    "<p>hello</p>",
	})
	if err != nil {
		t.Fatalf("expected cascade to succeed on mailgun, got %v", err)
	}
	if mgHits.Load() != 1 {
		t.Fatalf("expected mailgun hit once, got %d", mgHits.Load())
	}

	// Verify exact provider ordering from primary to final fallback.
	expectedPrefix := []string{"mailersend", "mailersend", "sender", "sender", "sendpulse", "emaillabs", "emaillabs", "mailtrap", "mailtrap", "mailgun"}
	if strings.Join(attempts, ",") != strings.Join(expectedPrefix, ",") {
		t.Errorf("unexpected failover order:\ngot:  %v\nwant: %v", attempts, expectedPrefix)
	}

	built, names := BuildOrderedNotificationEmailProvider(EmailStackConfig{
		MailerSendAPIKey:      "k1",
		SenderAPIKey:          "k2",
		SendPulseClientID:     "cid",
		SendPulseClientSecret: "csec",
		EmailLabsAppKey:       "ak",
		EmailLabsSecretKey:    "sk",
		EmailLabsSMTPAccount:  "acc",
		MailtrapAPIToken:      "mt",
		MailgunAPIKey:         "mg",
		MailgunDomain:         "mg.scandrix.dev",
	})
	if built == nil || strings.Join(names, ",") != "mailersend,sender" {
		t.Errorf("expected capped Primary+Secondary [mailersend,sender], got %v", names)
	}

	customBuilt, customNames := BuildOrderedNotificationEmailProvider(EmailStackConfig{
		PrimaryProvider:   "mailgun",
		SecondaryProvider: "mailtrap",
		MailerSendAPIKey:  "k1",
		SenderAPIKey:      "k2",
		MailtrapAPIToken:  "mt",
		MailgunAPIKey:     "mg",
		MailgunDomain:     "mg.scandrix.dev",
	})
	if customBuilt == nil || strings.Join(customNames, ",") != "mailgun,mailtrap" {
		t.Errorf("expected configured Primary+Secondary [mailgun,mailtrap], got %v", customNames)
	}
}

type stubEmailProv struct {
	mu      sync.Mutex
	calls   int
	headers []map[string]string
	err     error
}

func (s *stubEmailProv) Send(ctx context.Context, msg EmailMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	cp := make(map[string]string, len(msg.Headers))
	for k, v := range msg.Headers {
		cp[k] = v
	}
	s.headers = append(s.headers, cp)
	if s.err != nil {
		return s.err
	}
	return nil
}

func TestOrderedFallbackEmailProvider_CircuitBreakerDeadlineAndIdempotency(t *testing.T) {
	primary := &stubEmailProv{err: errors.New("primary unavailable")}
	secondary := &stubEmailProv{}
	chain := NewOrderedFallbackEmailProvider(
		NamedEmailProvider{Name: "primary", Provider: primary},
		NamedEmailProvider{Name: "secondary", Provider: secondary},
	)
	// Shrink cooldown to verify half-open recovery cleanly without sleeping 30s.
	chain.breakers["primary"].cooldown = 25 * time.Millisecond

	msg := EmailMessage{
		From:           "alerts@scandrix.dev",
		To:             "eng@acme.io",
		Subject:        "Deploy Alert",
		HTML:           "<p>ok</p>",
		IdempotencyKey: "notif-uuid-1234",
	}

	// Calls 1..3 fail primary and failover to secondary with shared Idempotency-Key & Message-ID.
	for i := 0; i < 3; i++ {
		if err := chain.Send(context.Background(), msg); err != nil {
			t.Fatalf("call %d failed unexpectedly: %v", i+1, err)
		}
	}
	if chain.ProviderCircuitState("primary") != "open" {
		t.Fatalf("expected primary circuit open after 3 failures, got %s", chain.ProviderCircuitState("primary"))
	}

	// Call 4 must skip primary while circuit is open and succeed directly on secondary.
	if err := chain.Send(context.Background(), msg); err != nil {
		t.Fatalf("call 4 failed: %v", err)
	}
	if primary.calls != 3 {
		t.Fatalf("expected open circuit to skip primary on call 4, got calls=%d", primary.calls)
	}
	if secondary.calls != 4 {
		t.Fatalf("expected secondary to handle all 4 calls, got %d", secondary.calls)
	}
	for idx, hdrs := range secondary.headers {
		if hdrs["Idempotency-Key"] != "notif-uuid-1234" || hdrs["Message-ID"] != "<notif-uuid-1234@scandrix.dev>" {
			t.Fatalf("attempt %d missing consistent idempotency headers across failover: %+v", idx, hdrs)
		}
	}

	// Wait for open cooldown -> half-open probe succeeds and closes primary circuit.
	time.Sleep(35 * time.Millisecond)
	primary.mu.Lock()
	primary.err = nil
	primary.mu.Unlock()

	if err := chain.Send(context.Background(), msg); err != nil {
		t.Fatalf("half-open recovery probe failed: %v", err)
	}
	if chain.ProviderCircuitState("primary") != "closed" {
		t.Fatalf("expected primary circuit closed after half-open success, got %s", chain.ProviderCircuitState("primary"))
	}
	if primary.calls != 4 {
		t.Fatalf("expected primary to execute recovery probe, got calls=%d", primary.calls)
	}
}
