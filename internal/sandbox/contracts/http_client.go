package contracts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/telemetry"
)

// MaxOpaqueArchiveBytes bounds gzip-tar archives uploaded to fallback sandboxes (16 MiB).
const MaxOpaqueArchiveBytes = 16 * 1024 * 1024

// RouteGuardFunc validates HTTP method, path, query, headers, and request body before dispatch.
type RouteGuardFunc func(req *http.Request) error

// NormalizeControlBaseURL validates and normalizes an external sandbox control-plane base URL.
// It enforces HTTPS everywhere and allows HTTP only on loopback hosts in non-production environments.
func NormalizeControlBaseURL(rawURL, defaultURL string, trimSuffixes ...string) (string, bool, error) {
	candidate := strings.TrimSpace(rawURL)
	if candidate == "" {
		candidate = strings.TrimSpace(defaultURL)
	}
	candidate = strings.TrimRight(candidate, "/")
	for _, suf := range trimSuffixes {
		cleanSuf := strings.TrimRight(suf, "/")
		if cleanSuf != "" && strings.HasSuffix(strings.ToLower(candidate), strings.ToLower(cleanSuf)) {
			candidate = strings.TrimRight(candidate[:len(candidate)-len(cleanSuf)], "/")
			break
		}
	}

	u, err := url.Parse(candidate)
	if err != nil || u == nil {
		return "", false, fmt.Errorf("invalid sandbox control URL %q", candidate)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawFragment != "" {
		return "", false, fmt.Errorf("sandbox control URL must not include userinfo, query, or fragment: %s", u.Host)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false, fmt.Errorf("sandbox control URL missing hostname")
	}

	scheme := strings.ToLower(u.Scheme)
	isLoopback := isLoopbackHostname(host)
	switch scheme {
	case "https":
		if port := u.Port(); port != "" && port != "443" && (IsProductionLikeEnv() || !isLoopback) {
			return "", false, fmt.Errorf("unexpected HTTPS port %q on sandbox control URL %s", port, host)
		}
	case "http":
		if IsProductionLikeEnv() || !isLoopback {
			return "", false, fmt.Errorf("insecure http sandbox control URL %q refused outside non-prod loopback", host)
		}
	default:
		return "", false, fmt.Errorf("unsupported sandbox control URL scheme %q", scheme)
	}

	normalized := scheme + "://" + u.Host
	if trimmedPath := strings.TrimRight(u.Path, "/"); trimmedPath != "" {
		normalized += trimmedPath
	}
	return normalized, isLoopback, nil
}

// NewHardenedControlHTTPClient returns an *http.Client pinned to baseURL that blocks redirects
// and bounds upstream response bodies cleanly.
func NewHardenedControlHTTPClient(providerName, baseURL string, baseClient *http.Client, timeout time.Duration) (*http.Client, error) {
	return NewHardenedControlHTTPClientWithGuard(providerName, baseURL, baseClient, timeout, nil)
}

// NewHardenedControlHTTPClientWithGuard returns a hardened *http.Client enforcing origin pinning,
// URL hygiene, HTTPS port checks, redirect blocking, response size limits, and optional per-route body/method validation.
func NewHardenedControlHTTPClientWithGuard(
	providerName string,
	baseURL string,
	baseClient *http.Client,
	timeout time.Duration,
	routeGuard RouteGuardFunc,
) (*http.Client, error) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed == nil || parsed.Host == "" {
		return nil, fmt.Errorf("%s invalid base URL %q", providerName, baseURL)
	}
	expectedScheme := strings.ToLower(parsed.Scheme)
	expectedHost := strings.ToLower(parsed.Host)
	allowLoopback := !IsProductionLikeEnv() && isLoopbackHostname(strings.ToLower(parsed.Hostname()))

	var baseTransport http.RoundTripper
	if baseClient != nil {
		baseTransport = baseClient.Transport
		if timeout <= 0 && baseClient.Timeout > 0 {
			timeout = baseClient.Timeout
		}
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	for {
		existing, ok := baseTransport.(*pinnedOriginTransport)
		if !ok {
			break
		}
		baseTransport = existing.base
	}
	if baseTransport == nil {
		baseTransport = &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 20,
			TLSHandshakeTimeout: 15 * time.Second,
			IdleConnTimeout:     60 * time.Second,
		}
	}

	guarded := &pinnedOriginTransport{
		provider:      providerName,
		scheme:        expectedScheme,
		host:          expectedHost,
		allowLoopback: allowLoopback,
		routeGuard:    routeGuard,
		base:          netguard.WrapBoundedTransport(baseTransport, netguard.DefaultMaxResponseBytes),
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: guarded,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			path := ""
			method := ""
			if req != nil && req.URL != nil {
				path = req.URL.Path
				method = req.Method
			}
			telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("redirect_blocked", method, path)
			return fmt.Errorf("%s security policy: HTTP redirects are blocked on credentialed sandbox calls", providerName)
		},
	}, nil
}

type pinnedOriginTransport struct {
	provider      string
	scheme        string
	host          string
	allowLoopback bool
	routeGuard    RouteGuardFunc
	base          http.RoundTripper
}

func (t *pinnedOriginTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("nil_request", "", "")
		return nil, ClassifyProviderError(t.provider, fmt.Errorf("security violation: nil request URL"))
	}
	if err := ValidateRequestURLHygiene(t.provider, req); err != nil {
		telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("url_hygiene", req.Method, req.URL.Path)
		return nil, err
	}
	if !strings.EqualFold(req.URL.Scheme, t.scheme) || !strings.EqualFold(req.URL.Host, t.host) {
		telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("unpinned_host_or_scheme", req.Method, req.URL.Path)
		return nil, ClassifyProviderError(t.provider, fmt.Errorf("security violation: unexpected outbound host %s://%s", req.URL.Scheme, req.URL.Host))
	}
	if !t.allowLoopback {
		if !strings.EqualFold(req.URL.Scheme, "https") {
			telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("insecure_scheme", req.Method, req.URL.Path)
			return nil, ClassifyProviderError(t.provider, fmt.Errorf("security violation: insecure scheme %q", req.URL.Scheme))
		}
		if port := req.URL.Port(); port != "" && port != "443" {
			telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("unexpected_port", req.Method, req.URL.Path)
			return nil, ClassifyProviderError(t.provider, fmt.Errorf("security violation: unexpected port %q", port))
		}
	}
	if t.routeGuard != nil {
		if err := t.routeGuard(req); err != nil {
			telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("disallowed_route_or_body", req.Method, req.URL.Path)
			return nil, ClassifyProviderError(t.provider, err)
		}
	}
	return t.base.RoundTrip(req)
}

// ValidateRequestURLHygiene rejects embedded credentials, fragments, mismatched Host headers,
// NUL bytes, backslashes, encoded slashes/dots, and dot-segment path traversal.
func ValidateRequestURLHygiene(provider string, req *http.Request) error {
	u := req.URL
	if u.User != nil || u.Fragment != "" || u.RawFragment != "" {
		return ClassifyProviderError(provider, errorsNewSecurityViolation("URL credentials and fragments are forbidden"))
	}
	if req.Host != "" && !strings.EqualFold(req.Host, u.Host) {
		return ClassifyProviderError(provider, errorsNewSecurityViolation("mismatched Host header %q vs URL host %q", req.Host, u.Host))
	}
	escaped := u.EscapedPath()
	lowerEscaped := strings.ToLower(escaped)
	if strings.Contains(escaped, "..") || strings.Contains(escaped, "\\") ||
		strings.Contains(lowerEscaped, "%2e") ||
		strings.Contains(lowerEscaped, "%2f") ||
		strings.Contains(lowerEscaped, "%5c") ||
		strings.ContainsRune(u.Path, '\x00') {
		return ClassifyProviderError(provider, errorsNewSecurityViolation("unsafe URL path %q", u.Path))
	}
	return nil
}

func errorsNewSecurityViolation(format string, args ...any) error {
	return fmt.Errorf("security violation: "+format, args...)
}

// SanitizeSandboxMetadata filters and caps sandbox labels to conform strictly to cloud provider limits.
func SanitizeSandboxMetadata(raw map[string]string, maxEntries, maxKeyLen, maxValLen int) map[string]string {
	if len(raw) == 0 || maxEntries <= 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if len(out) >= maxEntries {
			break
		}
		cleanKey := sanitizeLabelKey(k, maxKeyLen)
		if cleanKey == "" {
			continue
		}
		cleanVal := strings.TrimSpace(v)
		if maxValLen > 0 && len(cleanVal) > maxValLen {
			cleanVal = cleanVal[:maxValLen]
		}
		out[cleanKey] = cleanVal
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeLabelKey(raw string, maxLen int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		valid := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-'
		if valid {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
		if maxLen > 0 && b.Len() >= maxLen {
			break
		}
	}
	return b.String()
}

// ExtractCloneHostname parses cloneURL cleanly and returns its lowercase hostname if HTTP(S).
func ExtractCloneHostname(cloneURL string) string {
	u, err := url.Parse(strings.TrimSpace(cloneURL))
	if err != nil || u == nil {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(u.Hostname()))
}

func isLoopbackHostname(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// IsTransientNetError reports whether err represents a transient socket/TLS drop
// (never caller cancellation or policy/auth errors) suitable for retrying idempotent calls.
func IsTransientNetError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "connection reset by peer") ||
		strings.Contains(lower, "tls handshake timeout") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "unexpected eof")
}

// RetryIdempotent executes fn up to maxAttempts on transient network drops with short bounded backoff.
func RetryIdempotent[T any](ctx context.Context, maxAttempts int, fn func() (T, error)) (T, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var zero T
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		res, err := fn()
		if err == nil || !IsTransientNetError(err) || attempt+1 >= maxAttempts {
			return res, err
		}
		lastErr = err
		wait := time.Duration(250*(attempt+1)) * time.Millisecond
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(wait):
		}
	}
	return zero, lastErr
}
