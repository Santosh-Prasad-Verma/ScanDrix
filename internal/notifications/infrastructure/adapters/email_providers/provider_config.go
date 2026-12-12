package email_providers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/netguard"
)

const (
	defaultProviderTimeout   = 10 * time.Second
	maxProviderResponseBytes = 8192
)

var htmlTagStripRe = regexp.MustCompile(`<[^>]*>`)

// ProviderOption customizes an HTTP-backed EmailProvider implementation (primarily for timeouts or test endpoints).
type ProviderOption func(*providerClientOptions)

type providerClientOptions struct {
	baseURL    string
	httpClient *http.Client
}

// WithBaseURL overrides the provider API base URL (used for EU endpoints or local mock servers).
func WithBaseURL(baseURL string) ProviderOption {
	return func(o *providerClientOptions) {
		o.baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	}
}

// WithHTTPClient injects a custom HTTP client (with SSRF guards or test transport).
func WithHTTPClient(client *http.Client) ProviderOption {
	return func(o *providerClientOptions) {
		if client != nil {
			o.httpClient = client
		}
	}
}

func resolveProviderOptions(defaultBaseURL string, opts []ProviderOption) providerClientOptions {
	cfg := providerClientOptions{
		baseURL: strings.TrimRight(defaultBaseURL, "/"),
		httpClient: &http.Client{
			Timeout:   defaultProviderTimeout,
			Transport: netguard.WrapBoundedTransport(nil, maxProviderResponseBytes),
		},
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&cfg)
		}
	}
	if cfg.httpClient == nil {
		cfg.httpClient = &http.Client{
			Timeout:   defaultProviderTimeout,
			Transport: netguard.WrapBoundedTransport(nil, maxProviderResponseBytes),
		}
	}
	return cfg
}

type providerHTTPError struct {
	provider   string
	statusCode int
	body       string
}

func (e *providerHTTPError) Error() string {
	return fmt.Sprintf("%s API returned HTTP %d: %s", e.provider, e.statusCode, e.body)
}

func (e *providerHTTPError) isTransient() bool {
	return e.statusCode == http.StatusTooManyRequests || e.statusCode >= 500
}

func isTransientProviderError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *providerHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.isTransient()
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func validateSafeHTTPSOrLocalURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid email provider endpoint URL %q", rawURL)
	}
	host := strings.ToLower(u.Hostname())
	if strings.EqualFold(u.Scheme, "https") {
		return nil
	}
	if strings.EqualFold(u.Scheme, "http") && (host == "127.0.0.1" || host == "localhost" || host == "::1") {
		return nil
	}
	return fmt.Errorf("email provider endpoint must use HTTPS (got %q)", rawURL)
}

func sanitizeHeaderValue(raw string) string {
	cleaned := strings.ReplaceAll(raw, "\r", "")
	cleaned = strings.ReplaceAll(cleaned, "\n", "")
	return strings.TrimSpace(cleaned)
}

func parseMailboxAddress(raw, defaultName string) (name, email string) {
	cleaned := strings.Trim(sanitizeHeaderValue(raw), `"'`)
	if cleaned == "" {
		return strings.TrimSpace(defaultName), ""
	}
	if parsed, err := mail.ParseAddress(cleaned); err == nil && parsed != nil {
		n := strings.TrimSpace(parsed.Name)
		if n == "" {
			n = strings.TrimSpace(defaultName)
		}
		return n, strings.TrimSpace(parsed.Address)
	}
	if lt := strings.LastIndex(cleaned, "<"); lt != -1 {
		if gt := strings.Index(cleaned[lt:], ">"); gt > 1 {
			addr := strings.TrimSpace(cleaned[lt+1 : lt+gt])
			n := strings.TrimSpace(cleaned[:lt])
			if n == "" {
				n = strings.TrimSpace(defaultName)
			}
			return n, addr
		}
	}
	return strings.TrimSpace(defaultName), cleaned
}

func resolveFromAndTo(msg EmailMessage, defaultFrom string) (fromName, fromEmail, toName, toEmail string, err error) {
	rawFrom := strings.TrimSpace(msg.From)
	if rawFrom == "" {
		rawFrom = strings.TrimSpace(defaultFrom)
	}
	if rawFrom == "" {
		rawFrom = "ScanDrix <no-reply@scandrix.dev>"
	}
	fromName, fromEmail = parseMailboxAddress(rawFrom, "ScanDrix")
	toName, toEmail = parseMailboxAddress(msg.To, msg.ToName)
	if fromEmail == "" || !strings.Contains(fromEmail, "@") {
		return "", "", "", "", fmt.Errorf("invalid sender email address %q", rawFrom)
	}
	if toEmail == "" || !strings.Contains(toEmail, "@") {
		return "", "", "", "", fmt.Errorf("invalid recipient email address %q", msg.To)
	}
	return fromName, fromEmail, toName, toEmail, nil
}

func fallbackPlainText(htmlBody, plainBody string) string {
	if strings.TrimSpace(plainBody) != "" {
		return strings.TrimSpace(plainBody)
	}
	stripped := htmlTagStripRe.ReplaceAllString(htmlBody, " ")
	fields := strings.Fields(stripped)
	if len(fields) == 0 {
		return "View this message in an HTML-capable email client."
	}
	return strings.Join(fields, " ")
}

func doProviderRequest(
	ctx context.Context,
	client *http.Client,
	providerName string,
	reqFactory func() (*http.Request, error),
) ([]byte, error) {
	if client == nil {
		client = &http.Client{
			Timeout:   defaultProviderTimeout,
			Transport: netguard.WrapBoundedTransport(nil, maxProviderResponseBytes),
		}
	}
	const maxAttempts = 2
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, err := reqFactory()
		if err != nil {
			return nil, err
		}
		if err := validateSafeHTTPSOrLocalURL(req.URL.String()); err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("%s request failed: %w", providerName, err)
			if attempt+1 < maxAttempts {
				if sleepErr := sleepWithContext(ctx, 150*time.Millisecond); sleepErr != nil {
					return nil, sleepErr
				}
				continue
			}
			return nil, lastErr
		}
		bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProviderResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("%s failed reading response: %w", providerName, readErr)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return bodyBytes, nil
		}
		httpErr := &providerHTTPError{
			provider:   providerName,
			statusCode: resp.StatusCode,
			body:       strings.TrimSpace(string(bytes.TrimSpace(bodyBytes))),
		}
		if !httpErr.isTransient() || attempt+1 >= maxAttempts {
			return nil, httpErr
		}
		if sleepErr := sleepWithContext(ctx, 200*time.Millisecond); sleepErr != nil {
			return nil, sleepErr
		}
		lastErr = httpErr
	}
	return nil, lastErr
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
