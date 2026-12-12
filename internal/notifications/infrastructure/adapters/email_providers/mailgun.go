package email_providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
)

const (
	defaultMailgunUSBaseURL = "https://api.mailgun.net"
	defaultMailgunEUBaseURL = "https://api.eu.mailgun.net"
)

// MailgunEmailProvider delivers emails via the Mailgun v3 Messages API (/v3/{domain}/messages).
type MailgunEmailProvider struct {
	apiKey      string
	domain      string
	defaultFrom string
	baseURL     string
	httpClient  *http.Client
}

// NewMailgunEmailProvider constructs a Mailgun v3 client supporting US and EU endpoints.
func NewMailgunEmailProvider(apiKey, domain, region, defaultFrom string, opts ...ProviderOption) *MailgunEmailProvider {
	defaultBase := defaultMailgunUSBaseURL
	if strings.EqualFold(strings.TrimSpace(region), "eu") {
		defaultBase = defaultMailgunEUBaseURL
	}
	cfg := resolveProviderOptions(defaultBase, opts)
	return &MailgunEmailProvider{
		apiKey:      strings.TrimSpace(apiKey),
		domain:      strings.TrimSpace(domain),
		defaultFrom: strings.TrimSpace(defaultFrom),
		baseURL:     cfg.baseURL,
		httpClient:  cfg.httpClient,
	}
}

// Send submits a multipart form message to Mailgun /v3/{domain}/messages.
func (p *MailgunEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	if p.apiKey == "" || p.domain == "" {
		return fmt.Errorf("mailgun API key and domain are required")
	}
	fromName, fromEmail, toName, toEmail, err := resolveFromAndTo(msg, p.defaultFrom)
	if err != nil {
		return err
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	fromFormatted := fromEmail
	if fromName != "" {
		fromFormatted = fmt.Sprintf("%s <%s>", fromName, fromEmail)
	}
	toFormatted := toEmail
	if toName != "" {
		toFormatted = fmt.Sprintf("%s <%s>", toName, toEmail)
	}

	_ = mw.WriteField("from", fromFormatted)
	_ = mw.WriteField("to", toFormatted)
	_ = mw.WriteField("subject", sanitizeHeaderValue(msg.Subject))
	_ = mw.WriteField("html", msg.HTML)
	_ = mw.WriteField("text", fallbackPlainText(msg.HTML, msg.Text))

	if _, rtEmail := parseMailboxAddress(msg.ReplyTo, ""); rtEmail != "" {
		_ = mw.WriteField("h:Reply-To", rtEmail)
	}
	for k, v := range msg.Headers {
		ck := sanitizeHeaderValue(k)
		if ck != "" {
			_ = mw.WriteField("h:"+ck, sanitizeHeaderValue(v))
		}
	}

	for _, a := range msg.Attachments {
		if a.Filename == "" || len(a.Data) == 0 {
			continue
		}
		ct := strings.TrimSpace(a.ContentType)
		if ct == "" {
			ct = "application/octet-stream"
		}
		h := make(textproto.MIMEHeader)
		safeFile := sanitizeHeaderValue(a.Filename)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="attachment"; filename="%s"`, strings.ReplaceAll(safeFile, `"`, "_")))
		h.Set("Content-Type", ct)
		part, pErr := mw.CreatePart(h)
		if pErr != nil {
			return fmt.Errorf("failed writing mailgun attachment part: %w", pErr)
		}
		if _, wErr := part.Write(a.Data); wErr != nil {
			return fmt.Errorf("failed buffering mailgun attachment data: %w", wErr)
		}
	}

	if err := mw.Close(); err != nil {
		return fmt.Errorf("failed finalizing mailgun multipart payload: %w", err)
	}

	payloadBytes := body.Bytes()
	contentType := mw.FormDataContentType()
	endpoint := fmt.Sprintf("%s/v3/%s/messages", p.baseURL, url.PathEscape(p.domain))
	basicCreds := base64.StdEncoding.EncodeToString([]byte("api:" + p.apiKey))

	_, err = doProviderRequest(ctx, p.httpClient, "mailgun", func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
		if reqErr != nil {
			return nil, fmt.Errorf("failed creating mailgun request: %w", reqErr)
		}
		req.Header.Set("Authorization", "Basic "+basicCreds)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	return err
}
