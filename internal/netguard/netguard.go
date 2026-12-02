// Package netguard validates outbound URLs before a process makes a request to
// them.
//
// # Why
//
// An outbound HTTP call to a URL that came from configuration, an environment
// variable or a parameter is a server-side request forgery primitive: the
// request originates inside the trust boundary, so it reaches hosts the caller
// could not reach itself -- most importantly the cloud instance metadata
// endpoint, which hands out credentials to anything that asks.
//
// Three properties are checked, because each closes a different route:
//
//   - Scheme. Plain http to a non-loopback host lets an on-path attacker rewrite
//     the response. Loopback is exempted so tests against an httptest server and
//     local development tooling keep working, and because a loopback request
//     cannot leave the host.
//   - Host. Empty, malformed, or userinfo-bearing hosts ("http://evil.com@"
//     reads as userinfo to a human and as evil.com to a parser) are rejected.
//   - Redirects. A validated URL can redirect to an unvalidated one, so
//     ValidateRedirect re-applies the same rules to every hop rather than
//     trusting the first one.
package netguard

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Options narrows what a caller is willing to reach.
type Options struct {
	// AllowedHosts, when non-empty, is an exact-match allowlist of hostnames.
	// An empty list allows any host that passes the scheme and host checks.
	AllowedHosts []string

	// AllowHostSuffix, when non-empty, additionally permits any host ending in
	// "."+suffix. Use for a vendor's own domain family, e.g. "discord.com".
	AllowHostSuffix string

	// AllowHTTPLoopback permits http:// to 127.0.0.0/8, ::1 and localhost.
	// Set this in tests and local tooling; leave it off in servers.
	AllowHTTPLoopback bool

	// BlockPrivateNetworks blocks access to private (RFC 1918), link-local/metadata
	// (e.g. 169.254.169.254), loopback (127.0.0.1, ::1, localhost), and unspecified IPs.
	BlockPrivateNetworks bool

	// DisableRedirects rejects any HTTP 3xx redirect instead of following hops.
	DisableRedirects bool
}

// StrictExternalOptions enforces HTTPS, blocks all private/loopback/metadata
// addresses (including DNS rebinding), and refuses HTTP redirects.
var StrictExternalOptions = Options{
	BlockPrivateNetworks: true,
	DisableRedirects:     true,
}

// ValidateExternalHTTPSURL rejects non-HTTPS URLs and private/loopback/metadata targets.
func ValidateExternalHTTPSURL(raw string) (*url.URL, error) {
	return Validate(raw, StrictExternalOptions)
}

// NewStrictHTTPClient returns an HTTP client configured with StrictExternalOptions.
func NewStrictHTTPClient(timeoutSeconds int) *http.Client {
	return NewClient(timeoutSeconds, StrictExternalOptions)
}

// Validate parses raw and returns it when it satisfies opts.
func Validate(raw string, opts Options) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("url is empty")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("url %q is not parseable: %w", raw, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("url %q must be absolute, with a scheme and a host", raw)
	}
	// Userinfo is how "https://trusted.example@evil.test/" is smuggled past a
	// reader skimming for a hostname.
	if u.User != nil {
		return nil, fmt.Errorf("url %q must not contain credentials", raw)
	}

	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("url %q has no hostname", raw)
	}

	if isMetadataTarget(host) {
		return nil, fmt.Errorf("host %q is a cloud metadata address; connection blocked by security policy", host)
	}

	if opts.BlockPrivateNetworks && isPrivateOrLocal(host) {
		return nil, fmt.Errorf("host %q is a private, loopback, or metadata address; connection blocked by SSRF policy", host)
	}

	switch strings.ToLower(u.Scheme) {
	case "https":
		// Allowed by scheme, subject to host checks below.
	case "http":
		if !opts.AllowHTTPLoopback {
			return nil, fmt.Errorf("url %q uses http; https is required", raw)
		}
		if !isLoopback(host) {
			return nil, fmt.Errorf("url %q uses http to non-loopback host %q", raw, host)
		}
	default:
		return nil, fmt.Errorf("url %q uses unsupported scheme %q", raw, u.Scheme)
	}

	if len(opts.AllowedHosts) > 0 || opts.AllowHostSuffix != "" {
		if !hostAllowed(host, opts) {
			return nil, fmt.Errorf("host %q is not an allowed destination", host)
		}
	}

	return u, nil
}

// RedirectPolicy returns a CheckRedirect that revalidates every hop, so a
// permitted URL cannot bounce the request to a forbidden one.
//
// hop is 1-based: CheckRedirect is called with the upcoming request and the
// number of requests already made.
func RedirectPolicy(opts Options, maxHops int) func(req *http.Request, via []*http.Request) error {
	if maxHops <= 0 {
		maxHops = 3
	}
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxHops {
			return fmt.Errorf("stopped after %d redirects", maxHops)
		}
		if _, err := Validate(req.URL.String(), opts); err != nil {
			return fmt.Errorf("refusing redirect to %q: %w", req.URL.Redacted(), err)
		}
		if len(via) > 0 && via[0] != nil && via[0].URL != nil {
			if !strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) ||
				!strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme) ||
				req.URL.Port() != via[0].URL.Port() {
				for _, h := range []string{
					"Authorization",
					"Proxy-Authorization",
					"Cookie",
					"X-Api-Key",
					"X-Auth-Token",
					"Private-Token",
					"Job-Token",
				} {
					req.Header.Del(h)
				}
			}
		}
		return nil
	}
}

// NewClient returns an http.Client that applies opts to the initial request and
// to every redirect hop. When BlockPrivateNetworks is set, it also installs a
// dial-time Control hook to prevent DNS rebinding against private/metadata IPs.
func NewClient(timeoutSeconds int, opts Options) *http.Client {
	if timeoutSeconds <= 0 {
		timeoutSeconds = 15
	}
	redirectPolicy := RedirectPolicy(opts, 3)
	if opts.DisableRedirects {
		redirectPolicy = func(req *http.Request, via []*http.Request) error {
			return fmt.Errorf("redirects disabled by SSRF policy")
		}
	}
	client := &http.Client{
		Timeout:       time.Duration(timeoutSeconds) * time.Second,
		CheckRedirect: redirectPolicy,
	}
	if opts.BlockPrivateNetworks {
		dialer := &net.Dialer{
			Timeout:   time.Duration(timeoutSeconds) * time.Second,
			KeepAlive: 30 * time.Second,
			Control: func(network, address string, c syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					host = address
				}
				ip := net.ParseIP(host)
				if ip == nil {
					return fmt.Errorf("ssrf guard: invalid dial address %q", address)
				}
				if v4 := ip.To4(); v4 != nil {
					ip = v4
				}
				if isPrivateOrLocalIP(ip) || ip.String() == "100.100.100.200" {
					return fmt.Errorf("ssrf guard: dial to private, loopback, or metadata IP %s blocked", ip.String())
				}
				return nil
			},
		}
		client.Transport = &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			ForceAttemptHTTP2:   true,
		}
	}
	return client
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip != nil {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		return ip.IsLoopback()
	}
	return false
}

func isMetadataTarget(host string) bool {
	lower := strings.ToLower(host)
	if lower == "metadata.google.internal" || lower == "metadata.turing.internal" {
		return true
	}
	ip := net.ParseIP(host)
	if ip != nil {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return true
		}
		if ip.String() == "100.100.100.200" || ip.String() == "169.254.169.254" || ip.String() == "169.254.170.2" {
			return true
		}
	}
	return false
}

var _, cgnatNet, _ = net.ParseCIDR("100.64.0.0/10")

func isPrivateOrLocalIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if cgnatNet != nil && cgnatNet.Contains(ip) {
		return true
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast()
}

func isPrivateOrLocal(host string) bool {
	lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
		return true
	}
	ip := net.ParseIP(host)
	if ip != nil {
		return isPrivateOrLocalIP(ip)
	}
	ips, err := net.LookupIP(host)
	if err == nil {
		for _, resolvedIP := range ips {
			if isPrivateOrLocalIP(resolvedIP) {
				return true
			}
		}
	}
	return false
}

func hostAllowed(host string, opts Options) bool {
	for _, a := range opts.AllowedHosts {
		if strings.EqualFold(a, host) {
			return true
		}
	}
	if opts.AllowHostSuffix != "" {
		if strings.EqualFold(host, opts.AllowHostSuffix) {
			return true
		}
		if strings.HasSuffix(strings.ToLower(host), "."+strings.ToLower(opts.AllowHostSuffix)) {
			return true
		}
	}
	return false
}
