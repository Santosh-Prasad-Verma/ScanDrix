package email_providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const defaultSendPulseBaseURL = "https://api.sendpulse.com"

// SendPulseEmailProvider delivers emails via SendPulse OAuth2 + /smtp/emails REST API.
type SendPulseEmailProvider struct {
	clientID     string
	clientSecret string
	defaultFrom  string
	baseURL      string
	httpClient   *http.Client

	mu          sync.Mutex
	cachedToken string
	expiresAt   time.Time
}

// NewSendPulseEmailProvider constructs a SendPulse client with thread-safe OAuth2 token caching.
func NewSendPulseEmailProvider(clientID, clientSecret, defaultFrom string, opts ...ProviderOption) *SendPulseEmailProvider {
	cfg := resolveProviderOptions(defaultSendPulseBaseURL, opts)
	return &SendPulseEmailProvider{
		clientID:     strings.TrimSpace(clientID),
		clientSecret: strings.TrimSpace(clientSecret),
		defaultFrom:  strings.TrimSpace(defaultFrom),
		baseURL:      cfg.baseURL,
		httpClient:   cfg.httpClient,
	}
}

func (p *SendPulseEmailProvider) getToken(ctx context.Context, forceRefresh bool) (string, error) {
	if p.clientID == "" || p.clientSecret == "" {
		return "", fmt.Errorf("sendpulse client credentials are missing")
	}

	p.mu.Lock()
	if !forceRefresh && p.cachedToken != "" && time.Now().Add(60*time.Second).Before(p.expiresAt) {
		tok := p.cachedToken
		p.mu.Unlock()
		return tok, nil
	}
	p.mu.Unlock()

	authPayload, err := json.Marshal(map[string]string{
		"grant_type":    "client_credentials",
		"client_id":     p.clientID,
		"client_secret": p.clientSecret,
	})
	if err != nil {
		return "", fmt.Errorf("failed marshaling sendpulse oauth request: %w", err)
	}

	tokenEndpoint := p.baseURL + "/oauth/access_token"
	respBytes, err := doProviderRequest(ctx, p.httpClient, "sendpulse_oauth", func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, bytes.NewReader(authPayload))
		if reqErr != nil {
			return nil, fmt.Errorf("failed creating sendpulse oauth request: %w", reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	if err != nil {
		return "", err
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(respBytes, &tokenResp); err != nil {
		return "", fmt.Errorf("failed decoding sendpulse oauth token response: %w", err)
	}
	if strings.TrimSpace(tokenResp.AccessToken) == "" {
		return "", fmt.Errorf("sendpulse oauth response did not include access_token")
	}
	ttl := time.Duration(tokenResp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 50 * time.Minute
	}

	p.mu.Lock()
	p.cachedToken = tokenResp.AccessToken
	p.expiresAt = time.Now().Add(ttl)
	p.mu.Unlock()
	return tokenResp.AccessToken, nil
}

// Send submits an email payload to SendPulse /smtp/emails, automatically refreshing expired OAuth tokens once.
func (p *SendPulseEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	fromName, fromEmail, toName, toEmail, err := resolveFromAndTo(msg, p.defaultFrom)
	if err != nil {
		return err
	}

	toEntry := map[string]string{"email": toEmail}
	if toName != "" {
		toEntry["name"] = toName
	}

	emailObj := map[string]interface{}{
		"subject": sanitizeHeaderValue(msg.Subject),
		"from": map[string]string{
			"name":  fromName,
			"email": fromEmail,
		},
		"to":   []map[string]string{toEntry},
		"html": base64.StdEncoding.EncodeToString([]byte(msg.HTML)),
		"text": fallbackPlainText(msg.HTML, msg.Text),
	}

	if len(msg.Attachments) > 0 {
		attachments := make(map[string]string, len(msg.Attachments))
		for _, a := range msg.Attachments {
			if a.Filename != "" && len(a.Data) > 0 {
				attachments[sanitizeHeaderValue(a.Filename)] = base64.StdEncoding.EncodeToString(a.Data)
			}
		}
		if len(attachments) > 0 {
			emailObj["attachments"] = attachments
		}
	}

	bodyBytes, err := json.Marshal(map[string]interface{}{"email": emailObj})
	if err != nil {
		return fmt.Errorf("failed to marshal sendpulse payload: %w", err)
	}

	endpoint := p.baseURL + "/smtp/emails"
	for attempt := 0; attempt < 2; attempt++ {
		tok, tokErr := p.getToken(ctx, attempt > 0)
		if tokErr != nil {
			return tokErr
		}
		_, sendErr := doProviderRequest(ctx, p.httpClient, "sendpulse", func() (*http.Request, error) {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
			if reqErr != nil {
				return nil, fmt.Errorf("failed creating sendpulse request: %w", reqErr)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json")
			return req, nil
		})
		if sendErr == nil {
			return nil
		}
		var httpErr *providerHTTPError
		if errors.As(sendErr, &httpErr) && httpErr.statusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		return sendErr
	}
	return fmt.Errorf("sendpulse dispatch failed")
}
