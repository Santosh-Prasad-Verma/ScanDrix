package email_providers

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const (
	defaultEmailLabsBaseURL = "https://api.emaillabs.net.pl"
	emailLabsMaxSubjectLen  = 128
)

// EmailLabsEmailProvider delivers emails via EmailLabs API (/api/new_sendmail).
type EmailLabsEmailProvider struct {
	appKey      string
	secretKey   string
	smtpAccount string
	defaultFrom string
	baseURL     string
	httpClient  *http.Client
}

// NewEmailLabsEmailProvider constructs an EmailLabs Basic-Auth form client.
func NewEmailLabsEmailProvider(appKey, secretKey, smtpAccount, defaultFrom string, opts ...ProviderOption) *EmailLabsEmailProvider {
	cfg := resolveProviderOptions(defaultEmailLabsBaseURL, opts)
	return &EmailLabsEmailProvider{
		appKey:      strings.TrimSpace(appKey),
		secretKey:   strings.TrimSpace(secretKey),
		smtpAccount: strings.TrimSpace(smtpAccount),
		defaultFrom: strings.TrimSpace(defaultFrom),
		baseURL:     cfg.baseURL,
		httpClient:  cfg.httpClient,
	}
}

// Send submits a URL-encoded email request to EmailLabs /api/new_sendmail.
func (p *EmailLabsEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	if p.appKey == "" || p.secretKey == "" || p.smtpAccount == "" {
		return fmt.Errorf("emaillabs app key, secret key, and smtp_account are required")
	}
	fromName, fromEmail, toName, toEmail, err := resolveFromAndTo(msg, p.defaultFrom)
	if err != nil {
		return err
	}

	subject := truncateRunes(sanitizeHeaderValue(msg.Subject), emailLabsMaxSubjectLen)
	form := url.Values{}
	form.Set("smtp_account", p.smtpAccount)
	form.Set("from", fromEmail)
	if fromName != "" {
		form.Set("from_name", fromName)
	}
	form.Set("subject", subject)
	if strings.TrimSpace(msg.HTML) != "" {
		form.Set("html", msg.HTML)
	}
	form.Set("text", fallbackPlainText(msg.HTML, msg.Text))
	if toName != "" {
		form.Set(fmt.Sprintf("to[%s][recipient_name]", toEmail), toName)
	} else {
		form.Set(fmt.Sprintf("to[%s]", toEmail), "")
	}
	if _, rtEmail := parseMailboxAddress(msg.ReplyTo, ""); rtEmail != "" {
		form.Set("reply_to", rtEmail)
	}

	encoded := form.Encode()
	endpoint := p.baseURL + "/api/new_sendmail"
	basicCreds := base64.StdEncoding.EncodeToString([]byte(p.appKey + ":" + p.secretKey))

	_, err = doProviderRequest(ctx, p.httpClient, "emaillabs", func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(encoded))
		if reqErr != nil {
			return nil, fmt.Errorf("failed creating emaillabs request: %w", reqErr)
		}
		req.Header.Set("Authorization", "Basic "+basicCreds)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	return err
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 3 {
		return string(runes[:max])
	}
	return string(runes[:max-3]) + "..."
}
