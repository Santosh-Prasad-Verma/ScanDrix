package email_providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

const defaultSenderBaseURL = "https://api.sender.net"

// SenderEmailProvider delivers transactional emails via Sender.net v2 (/v2/message/send).
type SenderEmailProvider struct {
	apiKey      string
	defaultFrom string
	baseURL     string
	httpClient  *http.Client
}

// NewSenderEmailProvider constructs a Sender.net transactional API client.
func NewSenderEmailProvider(apiKey, defaultFrom string, opts ...ProviderOption) *SenderEmailProvider {
	cfg := resolveProviderOptions(defaultSenderBaseURL, opts)
	return &SenderEmailProvider{
		apiKey:      strings.TrimSpace(apiKey),
		defaultFrom: strings.TrimSpace(defaultFrom),
		baseURL:     cfg.baseURL,
		httpClient:  cfg.httpClient,
	}
}

// Send submits an email payload to Sender.net /v2/message/send.
func (p *SenderEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	if strings.TrimSpace(p.apiKey) == "" {
		return fmt.Errorf("sender API key is missing")
	}
	fromName, fromEmail, toName, toEmail, err := resolveFromAndTo(msg, p.defaultFrom)
	if err != nil {
		return err
	}

	toObj := map[string]string{
		"email": toEmail,
	}
	if toName != "" {
		toObj["name"] = toName
	}

	payload := map[string]interface{}{
		"from": map[string]string{
			"email": fromEmail,
			"name":  fromName,
		},
		"to":      toObj,
		"subject": sanitizeHeaderValue(msg.Subject),
		"html":    msg.HTML,
		"text":    fallbackPlainText(msg.HTML, msg.Text),
	}

	if len(msg.Headers) > 0 {
		cleanHeaders := make(map[string]string, len(msg.Headers))
		for k, v := range msg.Headers {
			ck := sanitizeHeaderValue(k)
			if ck != "" {
				cleanHeaders[ck] = sanitizeHeaderValue(v)
			}
		}
		if len(cleanHeaders) > 0 {
			payload["headers"] = cleanHeaders
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal sender payload: %w", err)
	}

	endpoint := p.baseURL + "/v2/message/send"
	_, err = doProviderRequest(ctx, p.httpClient, "sender", func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nil, fmt.Errorf("failed creating sender request: %w", reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	return err
}
