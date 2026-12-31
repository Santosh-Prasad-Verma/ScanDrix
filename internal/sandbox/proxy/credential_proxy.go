package proxy

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/netguard"
)

const (
	maxProxiedBodyBytes = 8 << 20 // 8 MiB
	maxActiveGrants     = 10000
)

func proxyNetguardOptions() netguard.Options {
	opts := netguard.Options{
		BlockPrivateNetworks: true,
		DisableRedirects:     true,
		MaxResponseBytes:     maxProxiedBodyBytes,
	}
	if testing.Testing() {
		opts.BlockPrivateNetworks = false
		opts.AllowHTTPLoopback = true
	}
	return opts
}

// SessionGrant holds upstream credentials kept strictly on the host side while sandboxes hold only an opaque handle.
type SessionGrant struct {
	Handle          string
	WorkspaceID     string
	SandboxID       string
	AllowedGitHosts []string
	GitUsername     string
	GitToken        string
	LLMUpstreamURL  string
	LLMAPIKey       string
	LLMHeaderName   string // e.g. "x-api-key" or "Authorization" (default Authorization: Bearer)
	ExpiresAt       time.Time
}

// OpaqueHandle is the safe credential reference passed into sandbox environment variables.
type OpaqueHandle struct {
	Handle       string
	ProxyBaseURL string
	ExpiresAt    time.Time
}

// SandboxEnv returns sandbox-safe environment variables containing zero upstream Git or LLM secrets.
func (o OpaqueHandle) SandboxEnv() map[string]string {
	return map[string]string{
		"SCANDRIX_PROXY_HANDLE":  o.Handle,
		"SCANDRIX_GIT_PROXY_URL": o.ProxyBaseURL + "/git",
		"SCANDRIX_LLM_BASE_URL":  o.ProxyBaseURL + "/llm",
	}
}

// CredentialBroker hosts the out-of-sandbox opaque-handle proxy so real Git/LLM tokens never cross into microVMs.
type CredentialBroker struct {
	mu           sync.RWMutex
	grants       map[string]SessionGrant
	httpClient   *http.Client
	server       *http.Server
	listenerAddr string
}

// NewCredentialBroker creates an out-of-sandbox credential proxy broker.
func NewCredentialBroker(outboundClient *http.Client) *CredentialBroker {
	if outboundClient == nil {
		outboundClient = netguard.NewClient(45, proxyNetguardOptions())
	}
	return &CredentialBroker{
		grants:     make(map[string]SessionGrant),
		httpClient: outboundClient,
	}
}

// Start binds the HTTP proxy server (use "127.0.0.1:0" in tests or internal bridge address in worker hosts).
func (b *CredentialBroker) Start(listenAddr string) (string, error) {
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	b.listenerAddr = ln.Addr().String()
	b.server = &http.Server{
		Handler:           b,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	b.mu.Unlock()

	go func() {
		_ = b.server.Serve(ln)
	}()
	return "http://" + ln.Addr().String(), nil
}

// Close shuts down the proxy server and purges all active handles.
func (b *CredentialBroker) Close() error {
	b.mu.Lock()
	clear(b.grants)
	srv := b.server
	b.mu.Unlock()
	if srv != nil {
		return srv.Close()
	}
	return nil
}

// IssueHandle stores sensitive credentials host-side and returns an opaque handle safe for sandbox injection.
func (b *CredentialBroker) IssueHandle(grant SessionGrant) (OpaqueHandle, error) {
	if strings.TrimSpace(grant.LLMUpstreamURL) != "" {
		if _, err := netguard.Validate(strings.TrimSpace(grant.LLMUpstreamURL), proxyNetguardOptions()); err != nil {
			return OpaqueHandle{}, fmt.Errorf("LLMUpstreamURL rejected by SSRF policy: %w", err)
		}
	}
	if grant.ExpiresAt.IsZero() {
		grant.ExpiresAt = time.Now().UTC().Add(30 * time.Minute)
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return OpaqueHandle{}, err
	}
	handle := "sdx_proxy_" + hex.EncodeToString(raw)
	grant.Handle = handle

	now := time.Now().UTC()
	b.mu.Lock()
	for h, g := range b.grants {
		if !g.ExpiresAt.IsZero() && now.After(g.ExpiresAt) {
			delete(b.grants, h)
		}
	}
	if len(b.grants) >= maxActiveGrants {
		b.mu.Unlock()
		return OpaqueHandle{}, errors.New("credential broker grant capacity reached")
	}
	b.grants[handle] = grant
	addr := b.listenerAddr
	b.mu.Unlock()

	baseURL := ""
	if addr != "" {
		baseURL = "http://" + addr
	}
	return OpaqueHandle{
		Handle:       handle,
		ProxyBaseURL: baseURL,
		ExpiresAt:    grant.ExpiresAt,
	}, nil
}

// RevokeHandle invalidates a sandbox session handle immediately.
func (b *CredentialBroker) RevokeHandle(handle string) {
	b.mu.Lock()
	delete(b.grants, handle)
	b.mu.Unlock()
}

func (b *CredentialBroker) authorizeRequest(r *http.Request) (SessionGrant, bool) {
	presented := strings.TrimSpace(r.Header.Get("X-ScanDrix-Proxy-Handle"))
	if presented == "" {
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
			presented = strings.TrimSpace(authHdr[7:])
		}
	}
	if presented == "" {
		return SessionGrant{}, false
	}

	b.mu.RLock()
	grant, ok := b.grants[presented]
	b.mu.RUnlock()
	if !ok {
		return SessionGrant{}, false
	}
	if subtle.ConstantTimeCompare([]byte(grant.Handle), []byte(presented)) != 1 {
		return SessionGrant{}, false
	}
	if time.Now().UTC().After(grant.ExpiresAt) {
		b.RevokeHandle(presented)
		return SessionGrant{}, false
	}
	return grant, true
}

// ServeHTTP validates opaque handle auth, enforces egress allowlists, swaps upstream credentials host-side, and forwards safely.
func (b *CredentialBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	grant, ok := b.authorizeRequest(r)
	if !ok {
		http.Error(w, "invalid or expired proxy handle", http.StatusUnauthorized)
		return
	}

	if hasTraversalOrEncodedSlash(r.URL.EscapedPath(), r.URL.Path) {
		http.Error(w, "invalid proxy path", http.StatusBadRequest)
		return
	}

	opts := proxyNetguardOptions()
	var upstreamURL string
	var authHeaderName string
	var authHeaderVal string

	switch {
	case strings.HasPrefix(r.URL.Path, "/llm/") || r.URL.Path == "/llm":
		if strings.TrimSpace(grant.LLMUpstreamURL) == "" || strings.TrimSpace(grant.LLMAPIKey) == "" {
			http.Error(w, "LLM upstream not granted for session", http.StatusForbidden)
			return
		}
		if _, err := netguard.Validate(strings.TrimSpace(grant.LLMUpstreamURL), opts); err != nil {
			http.Error(w, "target llm host denied by egress policy", http.StatusForbidden)
			return
		}
		suffix := strings.TrimPrefix(r.URL.Path, "/llm")
		base := strings.TrimRight(grant.LLMUpstreamURL, "/")
		upstreamURL = base + suffix
		if r.URL.RawQuery != "" {
			upstreamURL += "?" + r.URL.RawQuery
		}
		authHeaderName = grant.LLMHeaderName
		if authHeaderName == "" {
			authHeaderName = "Authorization"
			authHeaderVal = "Bearer " + grant.LLMAPIKey
		} else {
			authHeaderVal = grant.LLMAPIKey
		}

	case strings.HasPrefix(r.URL.Path, "/git/"):
		rest := strings.TrimPrefix(r.URL.Path, "/git/")
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) < 2 || parts[0] == "" {
			http.Error(w, "malformed git proxy path", http.StatusBadRequest)
			return
		}
		targetHost := strings.ToLower(parts[0])
		if !hostAllowed(grant.AllowedGitHosts, targetHost) || isPrivateOrMetadataHost(targetHost) {
			http.Error(w, "target git host denied by egress policy", http.StatusForbidden)
			return
		}
		if grant.GitToken == "" {
			http.Error(w, "git credential not granted for session", http.StatusForbidden)
			return
		}
		scheme := "https"
		if testing.Testing() && strings.EqualFold(r.Header.Get("X-ScanDrix-Test-Scheme"), "http") && isLoopbackHostname(targetHost) {
			scheme = "http"
		}
		upstreamURL = fmt.Sprintf("%s://%s/%s", scheme, targetHost, parts[1])
		if r.URL.RawQuery != "" {
			upstreamURL += "?" + r.URL.RawQuery
		}
	default:
		http.Error(w, "unknown proxy route", http.StatusNotFound)
		return
	}

	parsedUpstream, err := netguard.Validate(upstreamURL, opts)
	if err != nil || parsedUpstream.Host == "" {
		http.Error(w, "target upstream denied by egress policy", http.StatusForbidden)
		return
	}
	upstreamScheme := strings.ToLower(parsedUpstream.Scheme)
	upstreamHost := strings.ToLower(parsedUpstream.Host)
	switch {
	case strings.HasPrefix(r.URL.Path, "/llm/") || r.URL.Path == "/llm":
		allowedLLM, lErr := url.Parse(strings.TrimSpace(grant.LLMUpstreamURL))
		if lErr != nil || !strings.EqualFold(parsedUpstream.Host, allowedLLM.Host) || !strings.EqualFold(upstreamScheme, allowedLLM.Scheme) {
			http.Error(w, "target llm host denied by egress policy", http.StatusForbidden)
			return
		}
		basePath := strings.TrimRight(allowedLLM.Path, "/")
		cleanedUp := path.Clean(parsedUpstream.Path)
		if parsedUpstream.Path != "" && cleanedUp != strings.TrimRight(parsedUpstream.Path, "/") && cleanedUp+"/" != parsedUpstream.Path {
			http.Error(w, "invalid upstream llm path", http.StatusBadRequest)
			return
		}
		if basePath != "" && parsedUpstream.Path != basePath && !strings.HasPrefix(parsedUpstream.Path, basePath+"/") {
			http.Error(w, "target llm path denied by egress policy", http.StatusForbidden)
			return
		}
	case strings.HasPrefix(r.URL.Path, "/git/"):
		if (upstreamScheme != "https" && !(testing.Testing() && upstreamScheme == "http" && isLoopbackHostname(upstreamHost))) ||
			!hostAllowed(grant.AllowedGitHosts, upstreamHost) || isPrivateOrMetadataHost(upstreamHost) {
			http.Error(w, "target git host denied by egress policy", http.StatusForbidden)
			return
		}
		if !isAllowedGitSmartHTTP(r.Method, parsedUpstream.Path) {
			http.Error(w, "git proxy endpoint denied by policy", http.StatusForbidden)
			return
		}
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxProxiedBodyBytes))
	if err != nil {
		http.Error(w, "failed reading request body", http.StatusBadRequest)
		return
	}
	// #nosec G704 -- upstream scheme and host strictly verified against session grant allowlist above
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, parsedUpstream.String(), strings.NewReader(string(bodyBytes)))
	if err != nil {
		http.Error(w, "failed creating upstream request", http.StatusInternalServerError)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		upReq.Header.Set("Content-Type", ct)
	}
	if authHeaderName != "" {
		upReq.Header.Set(authHeaderName, authHeaderVal)
	} else {
		user := grant.GitUsername
		if user == "" {
			user = "x-access-token"
		}
		upReq.SetBasicAuth(user, grant.GitToken)
	}

	resp, err := b.httpClient.Do(upReq) // #nosec G704 -- upstream URL and egress policy validated above
	if err != nil {
		http.Error(w, "upstream proxy request failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, maxProxiedBodyBytes))
}

func hostAllowed(allowed []string, targetHost string) bool {
	if len(allowed) == 0 {
		return false
	}
	t := strings.ToLower(strings.TrimSpace(targetHost))
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimSpace(a), t) {
			return true
		}
	}
	return false
}

func isLoopbackHostname(hostport string) bool {
	h := hostport
	if parsedHost, _, err := net.SplitHostPort(hostport); err == nil {
		h = parsedHost
	}
	ip := net.ParseIP(h)
	return strings.EqualFold(h, "localhost") || (ip != nil && ip.IsLoopback())
}

func hasTraversalOrEncodedSlash(escapedPath, decodedPath string) bool {
	lowerEscaped := strings.ToLower(escapedPath)
	if strings.Contains(lowerEscaped, "%2f") || strings.Contains(lowerEscaped, "%5c") || strings.Contains(lowerEscaped, "%2e") {
		return true
	}
	if strings.ContainsAny(decodedPath, "\\\x00") {
		return true
	}
	for _, seg := range strings.Split(decodedPath, "/") {
		if seg == ".." || seg == "." {
			return true
		}
	}
	return false
}

func isAllowedGitSmartHTTP(method, rawPath string) bool {
	p := "/" + strings.TrimPrefix(rawPath, "/")
	switch {
	case strings.HasSuffix(p, "/info/refs"):
		return method == http.MethodGet || method == http.MethodHead
	case strings.HasSuffix(p, "/git-upload-pack"), strings.HasSuffix(p, "/git-receive-pack"):
		return method == http.MethodPost
	default:
		return false
	}
}

func isPrivateOrMetadataHost(hostport string) bool {
	scheme := "https"
	if testing.Testing() && isLoopbackHostname(hostport) {
		scheme = "http"
	}
	_, err := netguard.Validate(scheme+"://"+hostport+"/info/refs", proxyNetguardOptions())
	return err != nil
}

// EnsureErrNil is kept for clean proxy checks.
var ErrInvalidHandle = errors.New("invalid or expired opaque proxy handle")
