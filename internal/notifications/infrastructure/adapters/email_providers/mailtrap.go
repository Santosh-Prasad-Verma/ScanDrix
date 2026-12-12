package email_providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

const defaultMailtrapBaseURL = "https://send.api.mailtrap.io"

// MailtrapEmailProvider delivers transactional emails via Mailtrap Email Sending API (/api/send).
type MailtrapEmailProvider struct {
	apiToken        string
	defaultFrom     string
	defaultCategory string
	baseURL         string
	httpClient      *http.Client
}

// NewMailtrapEmailProvider constructs a Mailtrap transactional API client.
func NewMailtrapEmailProvider(apiToken, defaultFrom, defaultCategory string, opts ...ProviderOption) *MailtrapEmailProvider {
	cfg := resolveProviderOptions(defaultMailtrapBaseURL, opts)
	cat := strings.TrimSpace(defaultCategory)
	if cat == "" {
		cat = "ScanDrix Notification"
	}
	return &MailtrapEmailProvider{
		apiToken:        strings.TrimSpace(apiToken),
		defaultFrom:     strings.TrimSpace(defaultFrom),
		defaultCategory: cat,
		baseURL:         cfg.baseURL,
		httpClient:      cfg.httpClient,
	}
}

// Send submits an email payload to Mailtrap /api/send.
func (p *MailtrapEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	if strings.TrimSpace(p.apiToken) == "" {
		return fmt.Errorf("mailtrap API token is missing")
	}
	fromName, fromEmail, toName, toEmail, err := resolveFromAndTo(msg, p.defaultFrom)
	if err != nil {
		return err
	}

	toEntry := map[string]string{"email": toEmail}
	if toName != "" {
		toEntry["name"] = toName
	}
	category := sanitizeHeaderValue(msg.Category)
	if category == "" {
		category = p.defaultCategory
	}

	payload := map[string]interface{}{
		"from": map[string]string{
			"email": fromEmail,
			"name":  fromName,
		},
		"to":       []map[string]string{toEntry},
		"subject":  sanitizeHeaderValue(msg.Subject),
		"html":     msg.HTML,
		"text":     fallbackPlainText(msg.HTML, msg.Text),
		"category": category,
	}

	headers := make(map[string]string, len(msg.Headers)+1)
	for k, v := range msg.Headers {
		ck := sanitizeHeaderValue(k)
		if ck != "" {
			headers[ck] = sanitizeHeaderValue(v)
		}
	}
	if _, rtEmail := parseMailboxAddress(msg.ReplyTo, ""); rtEmail != "" {
		headers["Reply-To"] = rtEmail
	}
	if len(headers) > 0 {
		payload["headers"] = headers
	}

	if len(msg.Attachments) > 0 {
		atts := make([]map[string]string, 0, len(msg.Attachments))
		for _, a := range msg.Attachments {
			if a.Filename == "" || len(a.Data) == 0 {
				continue
			}
			ct := strings.TrimSpace(a.ContentType)
			if ct == "" {
				ct = "application/octet-stream"
			}
			atts = append(atts, map[string]string{
				"content":     base64.StdEncoding.EncodeToString(a.Data),
				"filename":    sanitizeHeaderValue(a.Filename),
				"type":        ct,
				"disposition": "attachment",
			})
		}
		if len(atts) > 0 {
			payload["attachments"] = atts
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal mailtrap payload: %w", err)
	}

	endpoint := p.baseURL + "/api/send"
	_, err = doProviderRequest(ctx, p.httpClient, "mailtrap", func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nil, fmt.Errorf("failed creating mailtrap request: %w", reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+p.apiToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	return err
}
