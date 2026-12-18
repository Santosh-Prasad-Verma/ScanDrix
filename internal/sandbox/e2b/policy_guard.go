package e2b

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/google/uuid"
	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	// MaxHardenedTimeoutSec bounds E2B microVM execution lifetimes to 15 minutes (P0-03).
	MaxHardenedTimeoutSec     = 15 * 60
	DefaultHardenedTimeoutSec = MaxHardenedTimeoutSec

	maxCreateBodyBytes = 1 << 20 // 1 MiB ceiling on POST /sandboxes payload
	maxNextTokenLen    = 512
	maxListLimit       = 1000
)

// ErrPolicyViolation indicates a request or configuration violated P0-03 E2B sandbox invariants.
var ErrPolicyViolation = errors.New("e2b policy violation")

var (
	pinnedControlHosts = map[string]struct{}{
		"api.e2b.dev": {},
		"api.e2b.app": {},
	}
	allowedV2States = map[string]struct{}{
		"running":        {},
		"paused":         {},
		"running,paused": {},
	}
	allowedCreateTopKeys = map[string]struct{}{
		"templateID":            {},
		"timeout":               {},
		"autoPause":             {},
		"secure":                {},
		"allow_internet_access": {},
		"network":               {},
		"metadata":              {},
	}
	allowedNetworkKeys = map[string]struct{}{
		"allowPublicTraffic":   {},
		"exposeLocalhostPorts": {},
		"denyOut":              {},
	}

	sandboxIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	envdHostPattern  = regexp.MustCompile(`^49983-([A-Za-z0-9][A-Za-z0-9_-]{0,127})\.(e2b\.dev|e2b\.app)$`)
)

// NetworkPolicy defines the strict egress and ingress isolation fields on POST /sandboxes.
type NetworkPolicy struct {
	AllowPublicTraffic   bool     `json:"allowPublicTraffic"`
	ExposeLocalhostPorts bool     `json:"exposeLocalhostPorts"`
	DenyOut              []string `json:"denyOut"`
}

// CreateSandboxRequest is the single canonical POST /sandboxes request payload.
type CreateSandboxRequest struct {
	TemplateID          string            `json:"templateID"`
	Timeout             int               `json:"timeout"`
	AutoPause           bool              `json:"autoPause"`
	Secure              bool              `json:"secure"`
	AllowInternetAccess bool              `json:"allow_internet_access"`
	Network             NetworkPolicy     `json:"network"`
	Metadata            map[string]string `json:"metadata"`
}

// BuildCreateSandboxRequest constructs the only permitted E2B create payload,
// failing closed if required isolation controls, environment tags, or limits are violated.
func BuildCreateSandboxRequest(cfg Config, params sandbox.CreateSandboxParams, templateID string) (*CreateSandboxRequest, error) {
	tmpl := strings.TrimSpace(templateID)
	if tmpl == "" {
		tmpl = strings.TrimSpace(cfg.TemplateID)
	}
	if tmpl == "" {
		return nil, fmt.Errorf("%w: templateID is required", ErrPolicyViolation)
	}

	for _, cidr := range cfg.AllowOut {
		if strings.TrimSpace(cidr) != "" {
			return nil, fmt.Errorf("%w: network.allowOut is forbidden on hardened PR sandboxes", ErrPolicyViolation)
		}
	}

	timeoutSec := DefaultHardenedTimeoutSec
	if cfg.DefaultTTL > 0 {
		timeoutSec = int(cfg.DefaultTTL.Seconds())
	}
	if timeoutSec < 1 || timeoutSec > MaxHardenedTimeoutSec {
		return nil, fmt.Errorf("%w: timeout %ds must be within [1, %d]", ErrPolicyViolation, timeoutSec, MaxHardenedTimeoutSec)
	}

	envTag, err := resolveEnvironmentTag(cfg.Environment)
	if err != nil {
		return nil, err
	}

	metadata, err := buildHardenedMetadata(params.SandboxMetadata, envTag)
	if err != nil {
		return nil, err
	}

	return &CreateSandboxRequest{
		TemplateID:          tmpl,
		Timeout:             timeoutSec,
		AutoPause:           false,
		Secure:              true,
		AllowInternetAccess: false,
		Network: NetworkPolicy{
			AllowPublicTraffic:   false,
			ExposeLocalhostPorts: false,
			DenyOut:              []string{"0.0.0.0/0"},
		},
		Metadata: metadata,
	}, nil
}

func resolveEnvironmentTag(explicit string) (string, error) {
	runtimeEnv := ""
	for _, key := range []string{"APP_ENV", "ENVIRONMENT", "SCANDRIX_ENV", "GO_ENV"} {
		if v := normalizeEnvTag(os.Getenv(key)); v != "" {
			runtimeEnv = v
			break
		}
	}

	cfgEnv := normalizeEnvTag(explicit)
	if sandbox.IsProductionLikeEnv() {
		if runtimeEnv != "production" && runtimeEnv != "staging" {
			return "", fmt.Errorf("%w: production-like runtime resolved invalid environment tag %q", ErrPolicyViolation, runtimeEnv)
		}
		if cfgEnv != "" && cfgEnv != runtimeEnv {
			return "", fmt.Errorf("%w: configured environment %q conflicts with runtime environment %q", ErrPolicyViolation, cfgEnv, runtimeEnv)
		}
		return runtimeEnv, nil
	}

	if cfgEnv != "" {
		return cfgEnv, nil
	}
	if runtimeEnv != "" {
		return runtimeEnv, nil
	}
	return "development", nil
}

func normalizeEnvTag(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "prod", "production":
		return "production"
	case "stage", "staging":
		return "staging"
	case "dev", "development":
		return "development"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func buildHardenedMetadata(input map[string]string, envTag string) (map[string]string, error) {
	out := make(map[string]string, len(input)+2)
	for k, v := range input {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		val := strings.TrimSpace(v)
		switch key {
		case "env":
			if val != "" && normalizeEnvTag(val) != envTag {
				return nil, fmt.Errorf("%w: metadata.env %q conflicts with runtime environment %q", ErrPolicyViolation, val, envTag)
			}
			continue
		case "egress_policy":
			if val != "" && !strings.EqualFold(val, "deny_all") {
				return nil, fmt.Errorf("%w: metadata.egress_policy %q must be deny_all", ErrPolicyViolation, val)
			}
		}
		out[key] = val
	}

	leaseID := strings.TrimSpace(out["lease_id"])
	if leaseID == "" {
		leaseID = uuid.NewString()
	}
	if len(leaseID) > 128 || !isPrintableNonSpace(leaseID) {
		return nil, fmt.Errorf("%w: invalid metadata.lease_id", ErrPolicyViolation)
	}
	out["lease_id"] = leaseID
	out["env"] = envTag
	return out, nil
}

func isPrintableNonSpace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

type targetKind int

const (
	targetControlPlane targetKind = iota + 1
	targetEnvdPlane
	targetLoopbackTest
)

// PolicyGuardTransport enforces host pinning, method/path allowlists, query constraints,
// envd token separation, and hardened create-payload invariants on all outbound E2B calls.
type PolicyGuardTransport struct {
	base           http.RoundTripper
	allowLoopback  bool
	loopbackScheme string
	loopbackHost   string

	mu              sync.RWMutex
	activeSandboxes map[string]struct{}
}

// NewPolicyGuardTransport wraps base with P0-03 E2B outbound request enforcement.
// A local loopback endpoint is permitted ONLY when !contracts.IsProductionLikeEnv().
func NewPolicyGuardTransport(base http.RoundTripper, endpoint string) *PolicyGuardTransport {
	for {
		existing, ok := base.(*PolicyGuardTransport)
		if !ok {
			break
		}
		base = existing.base
	}
	if base == nil {
		base = defaultE2BTransport
	}

	g := &PolicyGuardTransport{
		base:            base,
		activeSandboxes: make(map[string]struct{}),
	}
	if !sandbox.IsProductionLikeEnv() && isLoopbackEndpoint(endpoint) {
		if u, err := url.Parse(strings.TrimSpace(endpoint)); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			g.allowLoopback = true
			g.loopbackScheme = strings.ToLower(u.Scheme)
			g.loopbackHost = strings.ToLower(u.Host)
		}
	}
	return g
}

// RegisterSandbox records an active E2B sandbox ID whose 49983 envd host may be called.
func (g *PolicyGuardTransport) RegisterSandbox(sandboxID string) {
	id := strings.TrimSpace(sandboxID)
	if id == "" || !sandboxIDPattern.MatchString(id) {
		return
	}
	g.mu.Lock()
	g.activeSandboxes[id] = struct{}{}
	g.mu.Unlock()
}

// UnregisterSandbox removes a cleaned-up E2B sandbox ID from the active envd allowlist.
func (g *PolicyGuardTransport) UnregisterSandbox(sandboxID string) {
	id := strings.TrimSpace(sandboxID)
	if id == "" {
		return
	}
	g.mu.Lock()
	delete(g.activeSandboxes, id)
	g.mu.Unlock()
}

// HasActiveSandbox reports whether sandboxID is currently registered as active.
func (g *PolicyGuardTransport) HasActiveSandbox(sandboxID string) bool {
	id := strings.TrimSpace(sandboxID)
	if id == "" {
		return false
	}
	g.mu.RLock()
	_, ok := g.activeSandboxes[id]
	g.mu.RUnlock()
	return ok
}

// RoundTrip validates the outbound E2B request before delegating to the underlying transport.
func (g *PolicyGuardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("nil_request", "", "")
		return nil, fmt.Errorf("%w: nil request or URL", ErrPolicyViolation)
	}
	if err := validateURLHygiene(req); err != nil {
		telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("url_hygiene", req.Method, req.URL.Path)
		return nil, err
	}

	kind, err := g.classifyTarget(req.URL)
	if err != nil {
		telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("unpinned_host_or_scheme", req.Method, req.URL.Path)
		return nil, err
	}
	if err := validateRouteAndBody(req, kind); err != nil {
		telemetry.GetMetrics().RecordSandboxHTTPGuardBlocked("disallowed_route_or_body", req.Method, req.URL.Path)
		return nil, err
	}
	return g.base.RoundTrip(req)
}

func validateURLHygiene(req *http.Request) error {
	u := req.URL
	if u.User != nil || u.Fragment != "" || u.RawFragment != "" {
		return fmt.Errorf("%w: URL credentials and fragments are forbidden", ErrPolicyViolation)
	}
	if req.Host != "" && !strings.EqualFold(req.Host, u.Host) {
		return fmt.Errorf("%w: mismatched Host header %q vs URL host %q", ErrPolicyViolation, req.Host, u.Host)
	}
	escaped := u.EscapedPath()
	lowerEscaped := strings.ToLower(escaped)
	if strings.Contains(escaped, "..") || strings.Contains(escaped, "\\") ||
		strings.Contains(lowerEscaped, "%2e") ||
		strings.Contains(lowerEscaped, "%2f") || strings.Contains(lowerEscaped, "%5c") || strings.ContainsRune(u.Path, '\x00') {
		return fmt.Errorf("%w: unsafe URL path %q", ErrPolicyViolation, u.Path)
	}
	return nil
}

func (g *PolicyGuardTransport) classifyTarget(u *url.URL) (targetKind, error) {
	scheme := strings.ToLower(u.Scheme)
	hostHeader := strings.ToLower(u.Host)
	hostname := strings.ToLower(u.Hostname())
	port := u.Port()

	if g.allowLoopback && !sandbox.IsProductionLikeEnv() && scheme == g.loopbackScheme && hostHeader == g.loopbackHost {
		return targetLoopbackTest, nil
	}

	if scheme != "https" {
		return 0, fmt.Errorf("%w: insecure scheme %q rejected", ErrPolicyViolation, u.Scheme)
	}
	if port != "" && port != "443" {
		return 0, fmt.Errorf("%w: unexpected port %q rejected", ErrPolicyViolation, port)
	}
	if _, ok := pinnedControlHosts[hostname]; ok {
		return targetControlPlane, nil
	}
	if matches := envdHostPattern.FindStringSubmatch(hostname); len(matches) == 3 {
		sbxID := matches[1]
		if !g.HasActiveSandbox(sbxID) {
			return 0, fmt.Errorf("%w: unregistered envd sandbox host for id %q", ErrPolicyViolation, sbxID)
		}
		return targetEnvdPlane, nil
	}
	return 0, fmt.Errorf("%w: unpinned E2B host %q rejected", ErrPolicyViolation, hostname)
}

func validateRouteAndBody(req *http.Request, kind targetKind) error {
	path := req.URL.Path
	method := strings.ToUpper(strings.TrimSpace(req.Method))

	if path == "/process.Process/Start" && method == http.MethodPost {
		if kind != targetEnvdPlane && kind != targetLoopbackTest {
			return fmt.Errorf("%w: envd Process/Start is forbidden on control-plane host", ErrPolicyViolation)
		}
		if req.URL.RawQuery != "" {
			return fmt.Errorf("%w: query string not allowed on envd Process/Start", ErrPolicyViolation)
		}
		if strings.TrimSpace(req.Header.Get("X-Access-Token")) == "" {
			return fmt.Errorf("%w: envd Process/Start requires X-Access-Token", ErrPolicyViolation)
		}
		if strings.TrimSpace(req.Header.Get("X-API-Key")) != "" || strings.TrimSpace(req.Header.Get("Authorization")) != "" {
			return fmt.Errorf("%w: control-plane API credentials must not be sent to envd", ErrPolicyViolation)
		}
		return nil
	}

	if kind == targetEnvdPlane {
		return fmt.Errorf("%w: %s %s forbidden on envd plane", ErrPolicyViolation, method, path)
	}

	switch {
	case method == http.MethodPost && path == "/sandboxes":
		if req.URL.RawQuery != "" {
			return fmt.Errorf("%w: query string forbidden on POST /sandboxes", ErrPolicyViolation)
		}
		return inspectCreateSandboxBody(req)

	case method == http.MethodDelete && strings.HasPrefix(path, "/sandboxes/"):
		if req.URL.RawQuery != "" {
			return fmt.Errorf("%w: query string forbidden on DELETE /sandboxes/{id}", ErrPolicyViolation)
		}
		sbxID := strings.TrimPrefix(path, "/sandboxes/")
		if !sandboxIDPattern.MatchString(sbxID) {
			return fmt.Errorf("%w: invalid DELETE /sandboxes target %q", ErrPolicyViolation, path)
		}
		return nil

	case method == http.MethodGet && (path == "/sandboxes" || path == "/templates"):
		if req.URL.RawQuery != "" {
			return fmt.Errorf("%w: unexpected query string on GET %s", ErrPolicyViolation, path)
		}
		return nil

	case method == http.MethodGet && path == "/v2/sandboxes":
		return validateV2ListQuery(req.URL.RawQuery)

	default:
		return fmt.Errorf("%w: %s %s blocked by E2B allowlist", ErrPolicyViolation, method, path)
	}
}

func validateV2ListQuery(rawQuery string) error {
	if rawQuery == "" {
		return nil
	}
	if strings.Contains(rawQuery, ";") {
		return fmt.Errorf("%w: semicolon query separators forbidden", ErrPolicyViolation)
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return fmt.Errorf("%w: malformed query on GET /v2/sandboxes: %v", ErrPolicyViolation, err)
	}
	for key, items := range vals {
		if len(items) != 1 {
			return fmt.Errorf("%w: parameter %q must not be exploded/repeated", ErrPolicyViolation, key)
		}
		val := items[0]
		switch key {
		case "state":
			if _, ok := allowedV2States[val]; !ok {
				return fmt.Errorf("%w: invalid state query value %q", ErrPolicyViolation, val)
			}
		case "limit":
			n, convErr := strconv.Atoi(val)
			if convErr != nil || n < 1 || n > maxListLimit {
				return fmt.Errorf("%w: invalid limit query value %q", ErrPolicyViolation, val)
			}
		case "nextToken":
			if val == "" || len(val) > maxNextTokenLen || !isPrintableNonSpace(val) {
				return fmt.Errorf("%w: invalid nextToken query value", ErrPolicyViolation)
			}
		default:
			return fmt.Errorf("%w: query parameter %q not allowed on GET /v2/sandboxes", ErrPolicyViolation, key)
		}
	}
	return nil
}

func inspectCreateSandboxBody(req *http.Request) error {
	if req.Body == nil {
		return fmt.Errorf("%w: POST /sandboxes requires a JSON body", ErrPolicyViolation)
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxCreateBodyBytes+1))
	_ = req.Body.Close()
	if err != nil {
		return fmt.Errorf("%w: reading POST /sandboxes body: %v", ErrPolicyViolation, err)
	}
	if len(raw) > maxCreateBodyBytes {
		return fmt.Errorf("%w: POST /sandboxes payload exceeds %d bytes", ErrPolicyViolation, maxCreateBodyBytes)
	}
	if err := validateCreateSandboxBody(raw); err != nil {
		return err
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	req.ContentLength = int64(len(raw))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
	return nil
}

func validateCreateSandboxBody(raw []byte) error {
	fields, err := decodeStrictObject(raw)
	if err != nil {
		return err
	}
	for k := range fields {
		if _, ok := allowedCreateTopKeys[k]; !ok {
			return fmt.Errorf("%w: top-level field %q is not allowed in POST /sandboxes", ErrPolicyViolation, k)
		}
	}

	var tmpl string
	if err := decodeRequiredJSONField(fields, "templateID", &tmpl); err != nil || strings.TrimSpace(tmpl) == "" {
		return fmt.Errorf("%w: templateID must be a non-empty string", ErrPolicyViolation)
	}
	if err := validateTimeoutField(fields["timeout"]); err != nil {
		return err
	}
	if err := requireExactBoolField(fields, "autoPause", false); err != nil {
		return err
	}
	if err := requireExactBoolField(fields, "secure", true); err != nil {
		return err
	}
	if err := requireExactBoolField(fields, "allow_internet_access", false); err != nil {
		return err
	}
	if err := validateNetworkObject(fields["network"]); err != nil {
		return err
	}
	return validateMetadataObject(fields["metadata"])
}

func decodeStrictObject(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%w: expected JSON object", ErrPolicyViolation)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: trailing data after JSON object", ErrPolicyViolation)
	}
	return obj, nil
}

func decodeRequiredJSONField(fields map[string]json.RawMessage, key string, dst any) error {
	raw, ok := fields[key]
	if !ok {
		return fmt.Errorf("%w: missing required field %q", ErrPolicyViolation, key)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%w: invalid %s field: %v", ErrPolicyViolation, key, err)
	}
	return nil
}

func validateTimeoutField(raw json.RawMessage) error {
	if len(raw) == 0 {
		return fmt.Errorf("%w: missing required timeout", ErrPolicyViolation)
	}
	var timeout int
	if err := json.Unmarshal(raw, &timeout); err != nil || timeout < 1 || timeout > MaxHardenedTimeoutSec {
		return fmt.Errorf("%w: timeout must be integer in [1, %d]", ErrPolicyViolation, MaxHardenedTimeoutSec)
	}
	return nil
}

func requireExactBoolField(fields map[string]json.RawMessage, key string, want bool) error {
	raw, ok := fields[key]
	if !ok {
		return fmt.Errorf("%w: missing required boolean %q", ErrPolicyViolation, key)
	}
	wantLit := []byte("false")
	if want {
		wantLit = []byte("true")
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) || (!bytes.Equal(trimmed, []byte("true")) && !bytes.Equal(trimmed, []byte("false"))) {
		return fmt.Errorf("%w: field %q must be boolean", ErrPolicyViolation, key)
	}
	if !bytes.Equal(trimmed, wantLit) {
		return fmt.Errorf("%w: field %q=%s violates required value %v", ErrPolicyViolation, key, trimmed, want)
	}
	return nil
}

func validateNetworkObject(raw json.RawMessage) error {
	if len(raw) == 0 {
		return fmt.Errorf("%w: missing required network object", ErrPolicyViolation)
	}
	netFields, err := decodeStrictObject(raw)
	if err != nil {
		return fmt.Errorf("%w: network must be a JSON object", ErrPolicyViolation)
	}
	for k := range netFields {
		if _, ok := allowedNetworkKeys[k]; !ok {
			return fmt.Errorf("%w: network.%s is not allowed", ErrPolicyViolation, k)
		}
	}
	if err := requireExactBoolField(netFields, "allowPublicTraffic", false); err != nil {
		return err
	}
	if err := requireExactBoolField(netFields, "exposeLocalhostPorts", false); err != nil {
		return err
	}
	var denyOut []string
	if err := decodeRequiredJSONField(netFields, "denyOut", &denyOut); err != nil {
		return err
	}
	hasDefaultDeny := false
	for _, cidr := range denyOut {
		if strings.TrimSpace(cidr) == "0.0.0.0/0" {
			hasDefaultDeny = true
			break
		}
	}
	if !hasDefaultDeny {
		return fmt.Errorf("%w: network.denyOut must include 0.0.0.0/0", ErrPolicyViolation)
	}
	return nil
}

func validateMetadataObject(raw json.RawMessage) error {
	if len(raw) == 0 {
		return fmt.Errorf("%w: missing required metadata object", ErrPolicyViolation)
	}
	rawFields, err := decodeStrictObject(raw)
	if err != nil {
		return fmt.Errorf("%w: metadata must be a JSON object", ErrPolicyViolation)
	}
	meta := make(map[string]string, len(rawFields))
	for k, v := range rawFields {
		trimmed := bytes.TrimSpace(v)
		if bytes.Equal(trimmed, []byte("null")) {
			return fmt.Errorf("%w: metadata.%s must be a non-null string", ErrPolicyViolation, k)
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return fmt.Errorf("%w: metadata.%s must be a string", ErrPolicyViolation, k)
		}
		meta[k] = s
	}
	envVal := strings.TrimSpace(meta["env"])
	if envVal == "" {
		return fmt.Errorf("%w: metadata.env is required", ErrPolicyViolation)
	}
	leaseID := strings.TrimSpace(meta["lease_id"])
	if leaseID == "" || len(leaseID) > 128 || !isPrintableNonSpace(leaseID) {
		return fmt.Errorf("%w: metadata.lease_id is invalid or missing", ErrPolicyViolation)
	}
	return nil
}
