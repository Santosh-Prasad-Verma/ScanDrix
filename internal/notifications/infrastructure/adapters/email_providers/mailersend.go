package email_providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

const defaultMailerSendBaseURL = "https://api.mailersend.com"

// MailerSendEmailProvider delivers emails using the MailerSend REST API (/v1/email).
type MailerSendEmailProvider struct {
	apiKey      string
	defaultFrom string
	baseURL     string
	httpClient  *http.Client
}

// NewMailerSendEmailProvider constructs a MailerSend REST client.
func NewMailerSendEmailProvider(apiKey, defaultFrom string, opts ...ProviderOption) *MailerSendEmailProvider {
	cfg := resolveProviderOptions(defaultMailerSendBaseURL, opts)
	return &MailerSendEmailProvider{
		apiKey:      strings.TrimSpace(apiKey),
		defaultFrom: strings.TrimSpace(defaultFrom),
		baseURL:     cfg.baseURL,
		httpClient:  cfg.httpClient,
	}
}

// Send submits an email payload to MailerSend /v1/email.
func (p *MailerSendEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	if strings.TrimSpace(p.apiKey) == "" {
		return fmt.Errorf("mailersend API key is missing")
	}
	fromName, fromEmail, toName, toEmail, err := resolveFromAndTo(msg, p.defaultFrom)
	if err != nil {
		return err
	}

	toEntry := map[string]string{"email": toEmail}
	if toName != "" {
		toEntry["name"] = toName
	}

	payload := map[string]interface{}{
		"from": map[string]string{
			"email": fromEmail,
			"name":  fromName,
		},
		"to":      []map[string]string{toEntry},
		"subject": sanitizeHeaderValue(msg.Subject),
		"html":    msg.HTML,
		"text":    fallbackPlainText(msg.HTML, msg.Text),
	}

	if rtName, rtEmail := parseMailboxAddress(msg.ReplyTo, ""); rtEmail != "" {
		replyTo := map[string]string{"email": rtEmail}
		if rtName != "" {
			replyTo["name"] = rtName
		}
		payload["reply_to"] = replyTo
	}

	if len(msg.Headers) > 0 {
		keys := make([]string, 0, len(msg.Headers))
		for k := range msg.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		hdrs := make([]map[string]string, 0, len(keys))
		for _, k := range keys {
			ck := sanitizeHeaderValue(k)
			if ck != "" {
				hdrs = append(hdrs, map[string]string{
					"name":  ck,
					"value": sanitizeHeaderValue(msg.Headers[k]),
				})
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
				"content":     base64.StdEncoding.EncodeToString(a.Data),
				"filename":    sanitizeHeaderValue(a.Filename),
				"disposition": "attachment",
			})
		}
		if len(atts) > 0 {
			payload["attachments"] = atts
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal mailersend payload: %w", err)
	}

	endpoint := p.baseURL + "/v1/email"
	_, err = doProviderRequest(ctx, p.httpClient, "mailersend", func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nil, fmt.Errorf("failed creating mailersend request: %w", reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		return req, nil
	})
	return err
}
