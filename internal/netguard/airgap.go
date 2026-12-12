package netguard

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// IsAirgappedMode reports whether strict outbound air-gapped egress filtering is enabled.
func IsAirgappedMode() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SCANDRIX_AIRGAPPED_MODE")))
	return v == "true" || v == "1" || v == "yes"
}

// ParseEgressAllowlist parses comma-separated self-hosted/VPC hostnames or host:port entries
// permitted when SCANDRIX_AIRGAPPED_MODE=true.
func ParseEgressAllowlist() []string {
	raw := strings.TrimSpace(os.Getenv("SCANDRIX_EGRESS_ALLOWLIST"))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		clean := strings.TrimSpace(p)
		if clean == "" {
			continue
		}
		if strings.Contains(clean, "://") {
			if u, err := url.Parse(clean); err == nil && u.Hostname() != "" {
				out = append(out, strings.ToLower(u.Host))
				continue
			}
		}
		out = append(out, strings.ToLower(clean))
	}
	return out
}

// ValidateAirgapURL enforces fail-closed outbound egress restrictions when SCANDRIX_AIRGAPPED_MODE=true.
// Public internet / SaaS hosts are blocked unless explicitly present in SCANDRIX_EGRESS_ALLOWLIST.
func ValidateAirgapURL(rawURL string) error {
	if !IsAirgappedMode() {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("airgap egress guard: invalid destination URL %q", rawURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("airgap egress guard: scheme %q blocked", u.Scheme)
	}
	allow := ParseEgressAllowlist()
	if len(allow) == 0 {
		return fmt.Errorf("airgap egress guard: destination %q blocked because SCANDRIX_EGRESS_ALLOWLIST is empty", u.Hostname())
	}
	targetHostPort := strings.ToLower(u.Host)
	targetHost := strings.ToLower(u.Hostname())
	for _, entry := range allow {
		if targetHostPort == entry || targetHost == entry {
			return nil
		}
		if strings.HasPrefix(entry, "*.") {
			suffix := entry[1:] // ".corp.internal"
			if strings.HasSuffix(targetHost, suffix) {
				return nil
			}
		}
	}
	return fmt.Errorf("airgap egress guard: outbound connection to %q denied (not in SCANDRIX_EGRESS_ALLOWLIST)", u.Hostname())
}

// NewAirgapSafeClient builds an http.Client whose Transport blocks any non-allowlisted outbound
// host (including redirect targets) whenever SCANDRIX_AIRGAPPED_MODE=true.
func NewAirgapSafeClient(timeoutSeconds int) *http.Client {
	if timeoutSeconds <= 0 {
		timeoutSeconds = 30
	}
	base := &airgapRoundTripper{inner: http.DefaultTransport}
	return &http.Client{
		Timeout:   time.Duration(timeoutSeconds) * time.Second,
		Transport: base,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return fmt.Errorf("stopped after 3 redirects")
			}
			if req != nil && req.URL != nil {
				return ValidateAirgapURL(req.URL.String())
			}
			return nil
		},
	}
}

type airgapRoundTripper struct {
	inner http.RoundTripper
}

func (a *airgapRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil {
		if err := ValidateAirgapURL(req.URL.String()); err != nil {
			return nil, err
		}
	}
	return a.inner.RoundTrip(req)
}
