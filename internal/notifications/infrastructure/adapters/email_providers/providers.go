package email_providers

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"strings"
	"time"
)

const defaultResendBaseURL = "https://api.resend.com"

// ResendEmailProvider delivers auth & account transactional emails via the Resend REST API (/emails).
type ResendEmailProvider struct {
	apiKey      string
	defaultFrom string
	baseURL     string
	httpClient  *http.Client
}

// NewResendEmailProvider constructs a Resend transactional email client.
func NewResendEmailProvider(apiKey string, opts ...ProviderOption) *ResendEmailProvider {
	cfg := resolveProviderOptions(defaultResendBaseURL, opts)
	return &ResendEmailProvider{
		apiKey:     strings.TrimSpace(apiKey),
		baseURL:    cfg.baseURL,
		httpClient: cfg.httpClient,
	}
}

// Send submits an email payload to Resend /emails.
func (p *ResendEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	if strings.TrimSpace(p.apiKey) == "" {
		return fmt.Errorf("resend API key is missing")
	}
	fromName, fromEmail, _, toEmail, err := resolveFromAndTo(msg, p.defaultFrom)
	if err != nil {
		return err
	}
	fromHeader := fromEmail
	if fromName != "" {
		fromHeader = fmt.Sprintf("%s <%s>", sanitizeHeaderValue(fromName), fromEmail)
	}

	payload := map[string]interface{}{
		"from":    fromHeader,
		"to":      []string{toEmail},
		"subject": sanitizeHeaderValue(msg.Subject),
		"html":    msg.HTML,
		"text":    fallbackPlainText(msg.HTML, msg.Text),
	}
	if _, rtEmail := parseMailboxAddress(msg.ReplyTo, ""); rtEmail != "" {
		payload["reply_to"] = rtEmail
	}
	if len(msg.Headers) > 0 {
		hdrs := make(map[string]string, len(msg.Headers))
		for k, v := range msg.Headers {
			ck := sanitizeHeaderValue(k)
			if ck != "" {
				hdrs[ck] = sanitizeHeaderValue(v)
			}
		}
		if len(hdrs) > 0 {
			payload["headers"] = hdrs
		}
	}
	if len(msg.Attachments) > 0 {
		atts := make([]map[string]string, 0, len(msg.Attachments))
		for _, a := range msg.Attachments {
			if a.Filename == "" || len(a.Data) == 0 {
				continue
			}
			atts = append(atts, map[string]string{
				"filename": sanitizeHeaderValue(a.Filename),
				"content":  base64.StdEncoding.EncodeToString(a.Data),
			})
		}
		if len(atts) > 0 {
			payload["attachments"] = atts
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal resend payload: %w", err)
	}

	endpoint := p.baseURL + "/emails"
	_, err = doProviderRequest(ctx, p.httpClient, "resend", func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nil, fmt.Errorf("failed creating resend request: %w", reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if idemp := strings.TrimSpace(msg.IdempotencyKey); idemp != "" {
			req.Header.Set("Idempotency-Key", sanitizeHeaderValue(idemp))
		} else if hdrIdemp := strings.TrimSpace(msg.Headers["Idempotency-Key"]); hdrIdemp != "" {
			req.Header.Set("Idempotency-Key", sanitizeHeaderValue(hdrIdemp))
		}
		return req, nil
	})
	return err
}

// EmailAttachment represents an optional MIME file attachment attached to an outbound email.
type EmailAttachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
	Data        []byte `json:"data"`
}

// EmailMessage holds all data for dispatching an email through a provider.
type EmailMessage struct {
	From           string            `json:"from"`
	To             string            `json:"to"`
	ToName         string            `json:"to_name,omitempty"`
	Subject        string            `json:"subject"`
	HTML           string            `json:"html"`
	Text           string            `json:"text,omitempty"`
	ReplyTo        string            `json:"reply_to,omitempty"`
	Category       string            `json:"category,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Attachments    []EmailAttachment `json:"attachments,omitempty"`
}

// EmailProvider abstracts transactional email vendors (MailerSend, Sender, SendPulse, EmailLabs, Mailtrap, Mailgun, SMTP).
type EmailProvider interface {
	Send(ctx context.Context, msg EmailMessage) error
}

// NamedEmailProvider pairs a human-readable provider identifier with an EmailProvider implementation.
type NamedEmailProvider struct {
	Name     string
	Provider EmailProvider
}

// SmtpConfig contains network parameters for an SMTP relay server.
type SmtpConfig struct {
	Host     string
	Port     int
	Username string
	Password string
}

// SmtpEmailProvider delivers transactional messages over standard SMTP.
type SmtpEmailProvider struct {
	config SmtpConfig
}

// NewSmtpEmailProvider creates an SMTP email provider.
func NewSmtpEmailProvider(config SmtpConfig) *SmtpEmailProvider {
	return &SmtpEmailProvider{config: config}
}

const (
	defaultSMTPDialTimeout = 10 * time.Second
	defaultSMTPSendTimeout = 15 * time.Second
)

// Send connects to the configured SMTP server with context cancellation and
// bounded dial/I/O deadlines, preventing slow SMTP relays from stalling workers.
func (p *SmtpEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("smtp send aborted: %w", err)
	}
	if strings.TrimSpace(p.config.Host) == "" {
		return fmt.Errorf("smtp host is missing")
	}

	addr := fmt.Sprintf("%s:%d", p.config.Host, p.config.Port)
	var auth smtp.Auth
	if p.config.Username != "" {
		auth = smtp.PlainAuth("", p.config.Username, p.config.Password, p.config.Host)
	}

	_, fromAddr := parseMailboxAddress(msg.From, "ScanDrix")
	_, toAddr := parseMailboxAddress(msg.To, msg.ToName)
	if fromAddr == "" || toAddr == "" {
		return fmt.Errorf("smtp message requires valid From and To addresses")
	}

	header := make(map[string]string)
	header["From"] = sanitizeHeaderValue(msg.From)
	header["To"] = sanitizeHeaderValue(toAddr)
	header["Subject"] = sanitizeHeaderValue(msg.Subject)
	header["MIME-Version"] = "1.0"
	header["Content-Type"] = "text/html; charset=UTF-8"
	if msg.ReplyTo != "" {
		header["Reply-To"] = sanitizeHeaderValue(msg.ReplyTo)
	}
	for k, v := range msg.Headers {
		cleanKey := sanitizeHeaderValue(k)
		if cleanKey != "" {
			header[cleanKey] = sanitizeHeaderValue(v)
		}
	}

	var message strings.Builder
	for k, v := range header {
		message.WriteString(fmt.Sprintf("%s: %s\r\n", k, v))
	}
	message.WriteString("\r\n" + msg.HTML)

	return sendSMTPWithContext(ctx, p.config, addr, auth, fromAddr, toAddr, []byte(message.String()))
}

func sendSMTPWithContext(
	ctx context.Context,
	cfg SmtpConfig,
	addr string,
	auth smtp.Auth,
	fromAddr string,
	toAddr string,
	payload []byte,
) error {
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(defaultSMTPSendTimeout)
	}

	dialCtx, dialCancel := context.WithDeadline(ctx, deadline)
	defer dialCancel()

	dialer := &net.Dialer{Timeout: defaultSMTPDialTimeout}
	var conn net.Conn
	var err error
	tlsCfg := &tls.Config{
		ServerName: cfg.Host,
		MinVersion: tls.VersionTLS12,
	}

	if cfg.Port == 465 {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = tlsDialer.DialContext(dialCtx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(dialCtx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp dial failed: %w", err)
	}

	_ = conn.SetDeadline(deadline)
	stopCancelWatch := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancelWatch()

	client, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp client init failed: %w", err)
	}
	defer func() {
		_ = client.Close()
	}()

	if cfg.Port != 465 {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("smtp starttls failed: %w", err)
			}
		}
	}

	if auth != nil {
		if ok, _ := client.Extension("AUTH"); ok {
			if err := client.Auth(auth); err != nil {
				return fmt.Errorf("smtp auth failed: %w", err)
			}
		}
	}

	if err := client.Mail(fromAddr); err != nil {
		return fmt.Errorf("smtp MAIL FROM failed: %w", err)
	}
	if err := client.Rcpt(toAddr); err != nil {
		return fmt.Errorf("smtp RCPT TO failed: %w", err)
	}

	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA failed: %w", err)
	}
	if _, err := wc.Write(payload); err != nil {
		_ = wc.Close()
		return fmt.Errorf("smtp payload write failed: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("smtp payload close failed: %w", err)
	}

	if err := client.Quit(); err != nil {
		return fmt.Errorf("smtp QUIT failed: %w", err)
	}
	return nil
}

// MemoryEmailProvider records sent messages in memory for unit testing.
type MemoryEmailProvider struct {
	Sent []EmailMessage
}

// NewMemoryEmailProvider creates an in-memory email test provider.
func NewMemoryEmailProvider() *MemoryEmailProvider {
	return &MemoryEmailProvider{Sent: make([]EmailMessage, 0)}
}

// Send records the email message in the memory slice.
func (p *MemoryEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	_ = ctx
	p.Sent = append(p.Sent, msg)
	return nil
}

// DualRailEmailProvider wraps a primary provider and fails over to a single secondary provider.
type DualRailEmailProvider struct {
	Primary  EmailProvider
	Fallback EmailProvider
}

// NewDualRailEmailProvider initializes a dual-rail email provider.
func NewDualRailEmailProvider(primary, fallback EmailProvider) *DualRailEmailProvider {
	return &DualRailEmailProvider{
		Primary:  primary,
		Fallback: fallback,
	}
}

// Send attempts to dispatch the email through the primary provider, failing over to fallback if primary fails.
func (d *DualRailEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	if d.Primary == nil && d.Fallback == nil {
		return fmt.Errorf("no email provider configured")
	}
	if d.Primary == nil {
		return d.Fallback.Send(ctx, msg)
	}

	err := d.Primary.Send(ctx, msg)
	if err == nil {
		return nil
	}

	if d.Fallback != nil {
		return d.Fallback.Send(ctx, msg)
	}

	return err
}
