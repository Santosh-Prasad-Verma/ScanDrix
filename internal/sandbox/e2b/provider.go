package e2b

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	defaultE2BDomain     = "e2b.dev"
	defaultE2BTimeoutSec = DefaultHardenedTimeoutSec // 15 minutes ceiling (P0-03)
	repoDir              = "/home/user/repo"
)

var defaultE2BTransport = &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	MaxIdleConns:        100,
	MaxIdleConnsPerHost: 20,
	TLSHandshakeTimeout: 5 * time.Second,
	IdleConnTimeout:     90 * time.Second,
}

var defaultE2BHTTPClient = &http.Client{
	Timeout:   60 * time.Second,
	Transport: defaultE2BTransport,
}

func sharedE2BClient(base *http.Client, minTimeout time.Duration) *http.Client {
	if base == nil {
		base = defaultE2BHTTPClient
	}
	if minTimeout <= 0 || base.Timeout == 0 || base.Timeout >= minTimeout {
		return base
	}
	transport := base.Transport
	if transport == nil {
		transport = defaultE2BTransport
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
		Timeout:       minTimeout,
	}
}

// Config holds options for connecting to E2B and spinning up microVMs.
type Config struct {
	APIKey           string
	Domain           string
	Endpoint         string
	Environment      string
	TemplateID       string
	TemplateStaticID string
	TemplateTestID   string
	TemplateGraphID  string
	ProxyHost        string
	ProxyPort        string
	ProxyPassword    string
	ProxyMethod      string
	AllowOut         []string
	DenyOut          []string
	HTTPClient       *http.Client
	DefaultTTL       time.Duration
	KillSwitch       *KillSwitchController
}

// E2BProvider implements sandbox.ISandboxProvider using cloud-isolated E2B microVMs.
type E2BProvider struct {
	mu         sync.RWMutex
	cfg        Config
	httpClient *http.Client
	guard      *PolicyGuardTransport
	killSwitch *KillSwitchController
}

// NewE2BProvider initializes an E2B cloud microVM sandbox provider.
func NewE2BProvider(cfg Config) *E2BProvider {
	if cfg.Domain == "" {
		cfg.Domain = defaultE2BDomain
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = fmt.Sprintf("https://api.%s", cfg.Domain)
	}
	if cfg.TemplateID == "" {
		cfg.TemplateID = "scandrix-sandbox"
	}
	baseClient := cfg.HTTPClient
	if baseClient == nil {
		baseClient = defaultE2BHTTPClient
	}
	timeout := baseClient.Timeout
	if timeout <= 0 {
		timeout = defaultE2BHTTPClient.Timeout
	}
	guard := NewPolicyGuardTransport(baseClient.Transport, cfg.Endpoint)
	guardedClient := &http.Client{
		Transport: guard,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("%w: HTTP redirects are blocked on E2B client", ErrPolicyViolation)
		},
		Jar:     baseClient.Jar,
		Timeout: timeout,
	}
	cfg.HTTPClient = guardedClient
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = time.Duration(defaultE2BTimeoutSec) * time.Second
	}
	ks := cfg.KillSwitch
	if ks == nil {
		ks = NewKillSwitchController(nil, cfg.Environment)
	}
	cfg.KillSwitch = ks
	return &E2BProvider{
		cfg:        cfg,
		httpClient: guardedClient,
		guard:      guard,
		killSwitch: ks,
	}
}

// KillSwitch returns the provider's P0-04 kill-switch / circuit-breaker controller.
func (p *E2BProvider) KillSwitch() *KillSwitchController {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.killSwitch
}

// SetKillSwitch replaces the provider's kill-switch controller safely.
func (p *E2BProvider) SetKillSwitch(ks *KillSwitchController) {
	if p == nil || ks == nil {
		return
	}
	p.mu.Lock()
	p.killSwitch = ks
	p.mu.Unlock()
}

// ListRunningOrPaused polls GET /v2/sandboxes?state=running,paused through the policy guard
// and returns the active or paused remote E2B sandbox IDs for this API key.
func (p *E2BProvider) ListRunningOrPaused(ctx context.Context) ([]string, error) {
	if p == nil || strings.TrimSpace(p.cfg.APIKey) == "" {
		return nil, nil
	}
	var ids []string
	nextToken := ""
	seenTokens := make(map[string]struct{})
	for page := 0; page < 50; page++ {
		reqURL := fmt.Sprintf("%s/v2/sandboxes?state=running,paused&limit=100", strings.TrimRight(p.cfg.Endpoint, "/"))
		if nextToken != "" {
			reqURL += "&nextToken=" + url.QueryEscape(nextToken)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed creating E2B v2 list request: %w", err)
		}
		req.Header.Set("X-API-Key", p.cfg.APIKey)
		resp, err := p.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("E2B v2 list request failed: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("reading E2B v2 list response: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, sandbox.ClassifyHTTPResponse("e2b", resp.StatusCode, string(body))
		}
		var pageItems []struct {
			SandboxID string `json:"sandboxID"`
		}
		if err := json.Unmarshal(body, &pageItems); err != nil {
			return nil, fmt.Errorf("decoding E2B v2 sandbox list: %w", err)
		}
		for _, item := range pageItems {
			if id := strings.TrimSpace(item.SandboxID); id != "" {
				ids = append(ids, id)
			}
		}
		tok := strings.TrimSpace(resp.Header.Get("X-Next-Token"))
		if tok == "" {
			break
		}
		if _, dup := seenTokens[tok]; dup {
			break
		}
		seenTokens[tok] = struct{}{}
		nextToken = tok
	}
	return ids, nil
}

var stockUnsafeE2BTemplates = map[string]struct{}{
	"base":                {},
	"default":             {},
	"code-interpreter-v1": {},
	"desktop":             {},
	"universal":           {},
	"ci":                  {},
}

// IsStockUnsafeTemplate reports whether tmpl is empty or a known stock E2B template.
func IsStockUnsafeTemplate(tmpl string) bool {
	lower := strings.ToLower(strings.TrimSpace(tmpl))
	if lower == "" {
		return true
	}
	if strings.HasPrefix(lower, "stock:") || strings.HasPrefix(lower, "builtin:") {
		return true
	}
	_, bad := stockUnsafeE2BTemplates[lower]
	return bad
}

// ValidateProductionConfig verifies this E2B provider has an API key and non-stock custom template(s).
func (p *E2BProvider) ValidateProductionConfig() error {
	if p == nil || !p.IsAvailable() {
		return errors.New("E2B API key is not configured")
	}
	hasDefault := strings.TrimSpace(p.cfg.TemplateID) != ""
	hasSplit := strings.TrimSpace(p.cfg.TemplateStaticID) != "" && strings.TrimSpace(p.cfg.TemplateTestID) != ""
	if !hasDefault && !hasSplit {
		return errors.New("production E2B sandbox requires custom hardened template ID(s)")
	}
	for _, pair := range []struct {
		name string
		val  string
	}{
		{"E2B_TEMPLATE_ID", p.cfg.TemplateID},
		{"E2B_TEMPLATE_STATIC_ID", p.cfg.TemplateStaticID},
		{"E2B_TEMPLATE_TEST_ID", p.cfg.TemplateTestID},
		{"E2B_TEMPLATE_GRAPH_ID", p.cfg.TemplateGraphID},
	} {
		v := strings.TrimSpace(pair.val)
		if v == "" {
			continue
		}
		if IsStockUnsafeTemplate(v) {
			return fmt.Errorf("security violation: %s=%q is a stock template forbidden in production/staging", pair.name, v)
		}
	}
	return nil
}

func (p *E2BProvider) IsAvailable() bool {
	return p != nil && p.cfg.APIKey != ""
}

func (p *E2BProvider) ProviderName() string {
	return "e2b"
}

// DestroyExternal terminates an E2B microVM by remote sandbox ID during orphan reaping.
func (p *E2BProvider) DestroyExternal(ctx context.Context, externalID string) error {
	if strings.TrimSpace(p.cfg.APIKey) == "" || strings.TrimSpace(externalID) == "" {
		return nil
	}
	delURL := fmt.Sprintf("%s/sandboxes/%s", strings.TrimRight(p.cfg.Endpoint, "/"), url.PathEscape(externalID))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, delURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", p.cfg.APIKey)
	req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if p.guard != nil {
		p.guard.UnregisterSandbox(externalID)
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil
	}
	return fmt.Errorf("unexpected E2B destroy status: %d", resp.StatusCode)
}

func (p *E2BProvider) selectTemplate(params sandbox.CreateSandboxParams) string {
	templateID := p.cfg.TemplateID
	if params.SandboxMetadata != nil {
		switch strings.ToLower(strings.TrimSpace(params.SandboxMetadata["stage"])) {
		case "static":
			if tmpl := strings.TrimSpace(p.cfg.TemplateStaticID); tmpl != "" {
				return tmpl
			}
		case "test":
			if tmpl := strings.TrimSpace(p.cfg.TemplateTestID); tmpl != "" {
				return tmpl
			}
		case "graph-build", "graph-incremental":
			if tmpl := strings.TrimSpace(p.cfg.TemplateGraphID); tmpl != "" {
				return tmpl
			}
		}
	}
	return templateID
}

// createSingleVM issues one hardened POST /sandboxes call via BuildCreateSandboxRequest + PolicyGuardTransport.
func (p *E2BProvider) createSingleVM(ctx context.Context, params sandbox.CreateSandboxParams, templateID string) (*MicroVMSandbox, error) {
	createPayload, err := BuildCreateSandboxRequest(p.cfg, params, templateID)
	if err != nil {
		return nil, sandbox.ClassifyProviderError("e2b", err)
	}
	payloadBytes, err := json.Marshal(createPayload)
	if err != nil {
		return nil, fmt.Errorf("failed marshaling sandbox request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(p.cfg.Endpoint, "/")+"/sandboxes", bytes.NewReader(payloadBytes))
	if err != nil {
		return nil, fmt.Errorf("failed creating sandbox request: %w", err)
	}
	req.Header.Set("X-API-Key", p.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		telemetry.GetMetrics().RecordE2BAPIRequest("create", "err")
		return nil, fmt.Errorf("failed communicating with E2B API: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		telemetry.GetMetrics().RecordE2BAPIRequest("create", "429")
	} else if resp.StatusCode >= 500 {
		telemetry.GetMetrics().RecordE2BAPIRequest("create", "5xx")
	} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		telemetry.GetMetrics().RecordE2BAPIRequest("create", "4xx")
	} else {
		telemetry.GetMetrics().RecordE2BAPIRequest("create", "2xx")
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, sandbox.ClassifyHTTPResponse("e2b", resp.StatusCode, string(body))
	}

	var sbxResp struct {
		SandboxID          string `json:"sandboxID"`
		Domain             string `json:"domain"`
		EnvdAccessToken    string `json:"envdAccessToken"`
		TrafficAccessToken string `json:"trafficAccessToken"`
		EnvdVersion        string `json:"envdVersion"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sbxResp); err != nil {
		return nil, fmt.Errorf("failed decoding E2B create response: %w", err)
	}

	sbxResp.SandboxID = strings.TrimSpace(sbxResp.SandboxID)
	if !sandboxIDPattern.MatchString(sbxResp.SandboxID) {
		return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("%w: invalid sandboxID %q in E2B create response", ErrPolicyViolation, sbxResp.SandboxID))
	}
	if createPayload.Secure && strings.TrimSpace(sbxResp.EnvdAccessToken) == "" {
		_ = p.DestroyExternal(ctx, sbxResp.SandboxID)
		return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("%w: E2B create response missing envdAccessToken on secure sandbox", ErrPolicyViolation))
	}

	sbxUUID, _ := uuid.Parse(sbxResp.SandboxID)
	if sbxUUID == uuid.Nil {
		sbxUUID = uuid.New()
	}

	sbxDomain := strings.TrimSpace(sbxResp.Domain)
	if sbxDomain == "" {
		sbxDomain = p.cfg.Domain
	}

	if p.guard != nil {
		p.guard.RegisterSandbox(sbxResp.SandboxID)
	}

	ttl := time.Duration(createPayload.Timeout) * time.Second
	return &MicroVMSandbox{
		id:                 sbxUUID,
		e2bID:              sbxResp.SandboxID,
		remoteProvisioned:  true,
		apiKey:             p.cfg.APIKey,
		endpoint:           strings.TrimRight(p.cfg.Endpoint, "/"),
		domain:             sbxDomain,
		envdAccessToken:    sbxResp.EnvdAccessToken,
		trafficAccessToken: sbxResp.TrafficAccessToken,
		httpClient:         p.httpClient,
		guard:              p.guard,
		repoDir:            repoDir,
		baseBranch:         params.BaseBranch,
		files:              make(map[string][]byte),
		createdAt:          time.Now().UTC(),
		expiresAt:          time.Now().UTC().Add(ttl),
	}, nil
}

// ProvisionSandbox boots a hardened E2B microVM, enforces global/workspace kill switches,
// and executes the ~1s P0-04 pre-flight egress + positive-control check BEFORE any code upload.
// On a pre-flight failure, it destroys the bad VM, retries once on a fresh VM, and trips
// global_paused if the retry also fails or >=2 failures occur in 10 minutes.
func (p *E2BProvider) ProvisionSandbox(ctx context.Context, params sandbox.CreateSandboxParams) (*MicroVMSandbox, error) {
	if !p.IsAvailable() {
		return nil, errors.New("E2B_API_KEY is not configured; cannot provision hardware-isolated microVM")
	}
	ks := p.KillSwitch()
	if ks != nil {
		if paused, reason, kErr := ks.IsGlobalPaused(ctx); kErr != nil {
			return nil, sandbox.ClassifyProviderError("e2b", kErr)
		} else if paused {
			return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("%w: global_paused (%s)", ErrSandboxPaused, reason))
		}
		if wsID := params.SandboxMetadata["workspace_id"]; wsID != "" {
			if wsPaused, reason, kErr := ks.IsWorkspacePaused(ctx, wsID); kErr != nil {
				return nil, sandbox.ClassifyProviderError("e2b", kErr)
			} else if wsPaused {
				return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("%w: ws_paused for %s (%s)", ErrSandboxPaused, wsID, reason))
			}
		}
	}

	templateID := p.selectTemplate(params)
	for attempt := 0; attempt < 2; attempt++ {
		inst, err := p.createSingleVM(ctx, params, templateID)
		if err != nil {
			return nil, err
		}

		report, pfErr := RunPreFlight(ctx, inst)
		if pfErr == nil && report.Status == PreFlightPassed {
			return inst, nil
		}

		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = inst.Cleanup(cleanCtx)
		cancel()

		pfClass := "egress_or_probe_failed"
		if errors.Is(pfErr, ErrPreFlightInfraFailure) {
			pfClass = "PREFLIGHT_INFRA_FAILURE"
		}
		telemetry.GetMetrics().RecordSandboxPreFlightFailure("vm_boot", pfClass)

		var recentCount int
		var tripped bool
		if ks != nil {
			recentCount, tripped, _ = ks.RecordPreFlightFailure(ctx, report.ErrorSummary())
		}
		if attempt == 1 || tripped || recentCount >= PreFlightTripThreshold {
			if ks != nil {
				_ = ks.SetGlobalPaused(ctx, true, report.ErrorSummary())
			}
			telemetry.GetMetrics().RecordSandboxPreFlightRetry("tripped_global_paused", report.ErrorSummary())
			slog.Error("E2B pre-flight failed and tripped global_paused kill switch",
				"attempt", attempt+1,
				"recent_failures_10m", recentCount,
				"reason", report.ErrorSummary(),
			)
			return nil, sandbox.ClassifyProviderError("e2b", pfErr)
		}

		telemetry.GetMetrics().RecordSandboxPreFlightRetry("recovered", report.ErrorSummary())
		slog.Warn("E2B pre-flight check failed on VM, destroying VM and retrying once on fresh VM",
			"attempt", attempt+1,
			"reason", report.ErrorSummary(),
		)
	}
	return nil, sandbox.ClassifyProviderError("e2b", ErrPreFlightInfraFailure)
}

// CreateSandboxWithRepo provisions a pre-flight-verified E2B microVM and (when OpaqueArchive is provided)
// unpacks the repository cleanly via scandrix-unpack. In production/staging, raw Git credentials
// (AuthToken / CloneURL fallback) and Shadowsocks ProxyHost are strictly prohibited fail-closed.
func (p *E2BProvider) CreateSandboxWithRepo(ctx context.Context, params sandbox.CreateSandboxParams) (sandbox.SandboxInstance, error) {
	if sandbox.IsProductionLikeEnv() {
		if strings.TrimSpace(p.cfg.ProxyHost) != "" {
			return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("%w: Shadowsocks ProxyHost is forbidden in hardened production/staging sandboxes", ErrPolicyViolation))
		}
		if strings.TrimSpace(params.AuthToken) != "" {
			return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("%w: raw AuthToken must never enter production/staging microVMs", ErrPolicyViolation))
		}
		if strings.TrimSpace(params.CloneURL) != "" && len(params.OpaqueArchive) == 0 {
			return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("%w: direct in-sandbox git clone fallback is disabled in production/staging (use OpaqueArchive from clone-enclave)", ErrPolicyViolation))
		}
	}

	inst, err := p.ProvisionSandbox(ctx, params)
	if err != nil {
		return nil, err
	}

	cleanupOnFailure := true
	defer func() {
		if cleanupOnFailure {
			_ = inst.Cleanup(ctx)
		}
	}()

	// 3. Configure Shadowsocks proxy if set
	if p.cfg.ProxyHost != "" {
		if err := inst.setupProxy(ctx, p.cfg); err != nil {
			return nil, fmt.Errorf("failed configuring proxy tunnel in sandbox: %w", err)
		}
	}

	// 4. Populate repo inside sandbox: prefer pre-fetched opaque enclave archive
	//    (worker never unpacks; E2B VM never receives Git tokens). Otherwise clone
	//    directly inside the sandbox when CloneURL is specified.
	if len(params.OpaqueArchive) > 0 {
		if err := inst.ExtractArchiveOpaque(ctx, params.OpaqueArchive); err != nil {
			return nil, fmt.Errorf("failed extracting opaque repository archive in E2B sandbox: %w", err)
		}
	} else if strings.TrimSpace(params.CloneURL) != "" {
		if err := inst.cloneRepository(ctx, params); err != nil {
			return nil, fmt.Errorf("failed cloning repository in E2B sandbox: %w", err)
		}
	}

	cleanupOnFailure = false
	return inst, nil
}

// MicroVMSandbox implements sandbox.SandboxInstance, sandbox.ISandbox, and sandbox.SnapshotCapableSandbox for remote containerized execution.
type MicroVMSandbox struct {
	mu                 sync.RWMutex
	id                 uuid.UUID
	e2bID              string
	remoteProvisioned  bool
	apiKey             string
	endpoint           string
	domain             string
	envdAccessToken    string
	trafficAccessToken string
	httpClient         *http.Client
	guard              *PolicyGuardTransport
	repoDir            string
	baseBranch         string
	files              map[string][]byte
	createdAt          time.Time
	expiresAt          time.Time
	destroyed          bool
}

// NewMicroVMSandbox initializes an isolated microVM sandbox lease (compatibility factory).
func NewMicroVMSandbox(apiKey, endpoint string, ttl time.Duration) *MicroVMSandbox {
	now := time.Now().UTC()
	if ttl <= 0 {
		ttl = time.Duration(defaultE2BTimeoutSec) * time.Second
	}
	guard := NewPolicyGuardTransport(defaultE2BTransport, endpoint)
	return &MicroVMSandbox{
		id:       uuid.New(),
		e2bID:    uuid.New().String(),
		apiKey:   apiKey,
		endpoint: endpoint,
		httpClient: &http.Client{
			Timeout:   defaultE2BHTTPClient.Timeout,
			Transport: guard,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return fmt.Errorf("%w: HTTP redirects are blocked on E2B client", ErrPolicyViolation)
			},
		},
		guard:     guard,
		repoDir:   repoDir,
		files:     make(map[string][]byte),
		createdAt: now,
		expiresAt: now.Add(ttl),
		destroyed: false,
	}
}

// TrafficAccessToken returns the E2B e2b-traffic-access-token issued on create
// for inbound guest-port probes (not required for envd Process/Start).
func (s *MicroVMSandbox) TrafficAccessToken() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.trafficAccessToken
}

// Domain returns the E2B sandbox ingress domain (e.g., e2b.app or e2b.dev).
func (s *MicroVMSandbox) Domain() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if d := strings.TrimSpace(s.domain); d != "" {
		return d
	}
	return defaultE2BDomain
}

func (s *MicroVMSandbox) GetID() uuid.UUID {
	return s.id
}

func (s *MicroVMSandbox) ProviderName() string {
	return "e2b"
}

func (s *MicroVMSandbox) ExternalSandboxID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.e2bID != "" {
		return s.e2bID
	}
	return s.id.String()
}

func (s *MicroVMSandbox) GetTier() sandbox.SandboxTier {
	return sandbox.TierMicroVM
}

func (s *MicroVMSandbox) GetRepoDir() string {
	return s.repoDir
}

func (s *MicroVMSandbox) GetBaseBranch() string {
	return s.baseBranch
}

func (s *MicroVMSandbox) RemoteCommands() sandbox.RemoteCommands {
	return sandbox.NewRemoteCommandAdapter(s.repoDir, s.Run, s.Run)
}

func (s *MicroVMSandbox) WriteFile(relPath string, data []byte) error {
	cleanRel, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.destroyed {
		s.mu.Unlock()
		return fmt.Errorf("sandbox %s already destroyed", s.id)
	}
	if s.files == nil {
		s.files = make(map[string][]byte)
	}
	s.files[cleanRel] = append([]byte(nil), data...)
	hasRemote := s.remoteProvisioned && s.apiKey != "" && s.endpoint != "" && s.e2bID != ""
	repoDirPath := s.repoDir
	s.mu.Unlock()

	if hasRemote {
		targetPath := path.Join(repoDirPath, cleanRel)
		b64 := base64.StdEncoding.EncodeToString(data)
		writeCmd := fmt.Sprintf("mkdir -p %s && printf '%%s' %s | base64 -d > %s",
			sandbox.ShSingleQuote(path.Dir(targetPath)),
			sandbox.ShSingleQuote(b64),
			sandbox.ShSingleQuote(targetPath),
		)
		writeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, runErr := s.runInDir(writeCtx, "", writeCmd, nil, 30*time.Second)
		if runErr != nil {
			return runErr
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("e2b remote WriteFile(%s) exit %d: %s", cleanRel, res.ExitCode, res.Stderr)
		}
	}
	return nil
}

func (s *MicroVMSandbox) ReadFile(relPath string) ([]byte, error) {
	cleanRel, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	if s.destroyed {
		s.mu.RUnlock()
		return nil, fmt.Errorf("sandbox %s already destroyed", s.id)
	}
	data, ok := s.files[cleanRel]
	hasRemote := s.remoteProvisioned && s.apiKey != "" && s.endpoint != "" && s.e2bID != ""
	repoDirPath := s.repoDir
	s.mu.RUnlock()

	if ok {
		return append([]byte(nil), data...), nil
	}
	if hasRemote {
		targetPath := path.Join(repoDirPath, cleanRel)
		readCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res, runErr := s.runInDir(readCtx, "", fmt.Sprintf("base64 -w0 -- %s 2>/dev/null || base64 -- %s", sandbox.ShSingleQuote(targetPath), sandbox.ShSingleQuote(targetPath)), nil, 20*time.Second)
		if runErr != nil {
			return nil, runErr
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("file %s not found in sandbox: %s", relPath, res.Stderr)
		}
		decoded, decErr := base64.StdEncoding.DecodeString(strings.ReplaceAll(strings.TrimSpace(res.Stdout), "\n", ""))
		if decErr == nil {
			return decoded, nil
		}
		return []byte(res.Stdout), nil
	}
	return nil, fmt.Errorf("file %s not found in sandbox", relPath)
}

// ExtractArchiveOpaque transfers compressed tar/tar.gz bytes into the microVM without
// unpacking on the worker host, enforcing the 16 MiB launch cap before transfer and delegating
// extraction to the VM's non-root scandrix-unpack helper.
func (s *MicroVMSandbox) ExtractArchiveOpaque(ctx context.Context, archive []byte) error {
	if int64(len(archive)) > sandbox.MaxLaunchArchiveBytes {
		return fmt.Errorf("%w: compressed archive %d bytes exceeds 16 MiB launch cap", sandbox.ErrArchiveTooLarge, len(archive))
	}
	if len(archive) == 0 {
		return errors.New("empty archive payload")
	}
	s.mu.RLock()
	destroyed := s.destroyed
	repoPath := s.repoDir
	s.mu.RUnlock()
	if destroyed {
		return fmt.Errorf("sandbox %s already destroyed", s.id)
	}

	b64 := base64.StdEncoding.EncodeToString(archive)
	unpackCmd := fmt.Sprintf(
		"command -v scandrix-unpack >/dev/null 2>&1 || { echo 'scandrix-unpack missing' >&2; exit 127; }; printf '%%s' %s | base64 -d | scandrix-unpack -dest %s",
		sandbox.ShSingleQuote(b64),
		sandbox.ShSingleQuote(repoPath),
	)
	res, err := s.runInDir(ctx, "", unpackCmd, nil, 60*time.Second)
	if err != nil {
		return err
	}
	if res == nil || res.ExitCode != 0 {
		code := -1
		stderr := "nil run result"
		if res != nil {
			code = res.ExitCode
			stderr = res.Stderr
		}
		if code == 2 {
			return fmt.Errorf("%w: %s", sandbox.ErrArchiveTooLarge, stderr)
		}
		return fmt.Errorf("scandrix-unpack exited %d: %s", code, stderr)
	}
	return nil
}

func (s *MicroVMSandbox) Run(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*sandbox.SandboxRunResult, error) {
	s.mu.RLock()
	repoDirPath := s.repoDir
	s.mu.RUnlock()
	return s.runInDir(ctx, repoDirPath, command, envs, timeout)
}

func (s *MicroVMSandbox) runInDir(ctx context.Context, cwd, command string, envs map[string]string, timeout time.Duration) (*sandbox.SandboxRunResult, error) {
	s.mu.RLock()
	if s.destroyed {
		s.mu.RUnlock()
		return nil, fmt.Errorf("sandbox %s already destroyed", s.id)
	}
	apiKey := s.apiKey
	endpoint := s.endpoint
	e2bID := s.e2bID
	domain := s.domain
	envdToken := s.envdAccessToken
	httpClient := s.httpClient
	files := s.files
	s.mu.RUnlock()

	start := time.Now()

	// 1. Remote execution via E2B envd ConnectRPC (process.Process/Start)
	if apiKey != "" && endpoint != "" {
		if strings.TrimSpace(envdToken) == "" {
			return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("%w: missing X-Access-Token for envd execution", ErrPolicyViolation))
		}
		filteredEnvs := sandbox.FilterEnv(envs)
		if timeout <= 0 {
			timeout = 60 * time.Second
		}
		execTimeout := timeout + 10*time.Second
		runCtx, cancel := context.WithTimeout(ctx, execTimeout)
		defer cancel()

		reqPayload := envdStartRequest{
			Process: envdProcessSpec{
				Cmd:  "/bin/bash",
				Args: []string{"-c", command},
				Envs: filteredEnvs,
				Cwd:  cwd,
			},
		}
		frame, err := encodeConnectFrame(reqPayload)
		if err != nil {
			return nil, sandbox.ClassifyProviderError("e2b", err)
		}

		cmdURL := resolveEnvdStartURL(endpoint, domain, e2bID)
		httpReq, err := http.NewRequestWithContext(runCtx, http.MethodPost, cmdURL, bytes.NewReader(frame))
		if err != nil {
			return nil, sandbox.ClassifyProviderError("e2b", err)
		}
		httpReq.Header.Set("Content-Type", "application/connect+json")
		httpReq.Header.Set("Connect-Protocol-Version", "1")
		httpReq.Header.Set("X-Access-Token", envdToken)

		client := sharedE2BClient(httpClient, execTimeout)

		resp, err := client.Do(httpReq)
		if err != nil {
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				return &sandbox.SandboxRunResult{
					ExitCode: -1,
					TimedOut: true,
					Duration: time.Since(start),
				}, sandbox.ClassifyProviderError("e2b", runCtx.Err())
			}
			return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("E2B command request failed: %w", err))
		}
		defer resp.Body.Close()

		rawResp, err := io.ReadAll(io.LimitReader(resp.Body, sandbox.MaxEnvdStreamBytes))
		if err != nil {
			return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("failed reading E2B command response: %w", err))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, sandbox.ClassifyHTTPResponse("e2b", resp.StatusCode, string(rawResp))
		}

		return parseConnectProcessStream(rawResp, start)
	}

	// 2. Production Security Gate: Untrusted code must execute within an isolated microVM.
	// Fail closed on production/staging environments; never bypass via ALLOW_UNSANDBOXED_COMMAND_EXECUTION.
	if sandbox.IsProductionLikeEnv() {
		return nil, errors.New("secure execution failed: E2B_API_KEY required; host command execution is prohibited in production")
	}

	// Development mock fallback: support cat on staged files in testing
	if strings.HasPrefix(command, "cat ") {
		target := strings.TrimSpace(strings.TrimPrefix(command, "cat "))
		target = strings.TrimPrefix(target, "-- ")
		target = strings.Trim(target, "'\"")
		if data, ok := files[target]; ok {
			return &sandbox.SandboxRunResult{
				Stdout:   string(data),
				ExitCode: 0,
				Duration: time.Since(start),
			}, nil
		}
	}

	// Development mock. It deliberately does NOT report success.
	//
	// This returned exit code 0 with "dev-mock-exec: <cmd>" on stdout, so any
	// pipeline that gates on the exit code -- notably a vulnerability scan -- saw
	// a clean run for a command that was never executed. A mock must be
	// unmistakably a mock in both its output and its status, so a missing sandbox
	// fails the check instead of quietly passing it (F-38, related to F-39).
	//
	// Callers already treat a non-zero exit as failure
	// (agent_deliberation.go), so this correctly fails the pipeline rather than
	// reporting work that never happened.
	return &sandbox.SandboxRunResult{
		Stdout: "dev-mock-exec: command NOT executed (" + command + "). " +
			"No sandbox was available; treat this result as a failure, not a pass.",
		ExitCode: devMockExitCode,
		Duration: time.Since(start),
	}, nil
}

// devMockExitCode marks a command that was never actually executed. 127 is the
// conventional "command not found", which is an accurate description: the real
// binary was never invoked.
const devMockExitCode = 127

var _ sandbox.SnapshotCapableSandbox = (*MicroVMSandbox)(nil)

// CaptureSnapshot pauses the remote E2B microVM via POST /sandboxes/{id}/pause
// and returns its sandbox ID for subsequent RestoreSnapshot calls.
func (s *MicroVMSandbox) CaptureSnapshot(ctx context.Context) (string, error) {
	s.mu.RLock()
	destroyed := s.destroyed
	remote := s.remoteProvisioned
	apiKey := s.apiKey
	endpoint := s.endpoint
	e2bID := s.e2bID
	httpClient := s.httpClient
	s.mu.RUnlock()

	if destroyed {
		return "", fmt.Errorf("sandbox %s already destroyed", s.id)
	}
	if !remote || apiKey == "" || endpoint == "" || e2bID == "" {
		return "", sandbox.ErrSnapshotUnsupported
	}

	pauseURL := fmt.Sprintf("%s/sandboxes/%s/pause", strings.TrimRight(endpoint, "/"), url.PathEscape(e2bID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pauseURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed creating E2B pause request: %w", err)
	}
	req.Header.Set("X-API-Key", apiKey)
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := sharedE2BClient(httpClient, 60*time.Second).Do(req)
	if err != nil {
		return "", sandbox.ClassifyProviderError("e2b", fmt.Errorf("E2B pause request failed: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		return e2bID, nil
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		return "", fmt.Errorf("%w: E2B pause returned HTTP %d", sandbox.ErrSnapshotUnsupported, resp.StatusCode)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return "", sandbox.ClassifyHTTPResponse("e2b", resp.StatusCode, string(body))
}

// RestoreSnapshot resumes a paused E2B microVM via POST /sandboxes/{id}/resume.
func (s *MicroVMSandbox) RestoreSnapshot(ctx context.Context, snapshotID string) error {
	s.mu.RLock()
	destroyed := s.destroyed
	remote := s.remoteProvisioned
	apiKey := s.apiKey
	endpoint := s.endpoint
	httpClient := s.httpClient
	s.mu.RUnlock()

	if destroyed {
		return fmt.Errorf("sandbox %s already destroyed", s.id)
	}
	if !remote || apiKey == "" || endpoint == "" {
		return sandbox.ErrSnapshotUnsupported
	}
	trimmedID := strings.TrimSpace(snapshotID)
	if trimmedID == "" {
		return fmt.Errorf("%w: empty snapshot ID", sandbox.ErrSnapshotNotFound)
	}

	resumeURL := fmt.Sprintf("%s/sandboxes/%s/resume", strings.TrimRight(endpoint, "/"), url.PathEscape(trimmedID))
	payloadBytes, _ := json.Marshal(map[string]any{"timeout": defaultE2BTimeoutSec})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resumeURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return fmt.Errorf("failed creating E2B resume request: %w", err)
	}
	req.Header.Set("X-API-Key", apiKey)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := sharedE2BClient(httpClient, 60*time.Second).Do(req)
	if err != nil {
		return sandbox.ClassifyProviderError("e2b", fmt.Errorf("E2B resume request failed: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		var sbxResp struct {
			SandboxID       string `json:"sandboxID"`
			Domain          string `json:"domain"`
			EnvdAccessToken string `json:"envdAccessToken"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&sbxResp); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("failed decoding E2B resume response: %w", err)
		}
		s.mu.Lock()
		if strings.TrimSpace(sbxResp.SandboxID) != "" {
			s.e2bID = strings.TrimSpace(sbxResp.SandboxID)
		} else {
			s.e2bID = trimmedID
		}
		if strings.TrimSpace(sbxResp.Domain) != "" {
			s.domain = strings.TrimSpace(sbxResp.Domain)
		}
		if sbxResp.EnvdAccessToken != "" {
			s.envdAccessToken = sbxResp.EnvdAccessToken
		}
		s.expiresAt = time.Now().UTC().Add(time.Duration(defaultE2BTimeoutSec) * time.Second)
		s.mu.Unlock()
		return nil
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return fmt.Errorf("%w: E2B sandbox %s returned HTTP %d", sandbox.ErrSnapshotNotFound, trimmedID, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		return fmt.Errorf("%w: E2B resume returned HTTP %d", sandbox.ErrSnapshotUnsupported, resp.StatusCode)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return sandbox.ClassifyHTTPResponse("e2b", resp.StatusCode, string(body))
}

func (s *MicroVMSandbox) Cleanup(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.destroyed = true
	s.files = nil

	var cleanupErr error
	if s.apiKey != "" && s.endpoint != "" && s.e2bID != "" {
		baseCtx := ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), 15*time.Second)
		defer cancel()

		delURL := fmt.Sprintf("%s/sandboxes/%s", strings.TrimRight(s.endpoint, "/"), url.PathEscape(s.e2bID))
		delReq, err := http.NewRequestWithContext(delCtx, http.MethodDelete, delURL, nil)
		if err != nil {
			cleanupErr = fmt.Errorf("failed building E2B cleanup DELETE request: %w", err)
		} else {
			delReq.Header.Set("X-API-Key", s.apiKey)
			delReq.Header.Set("Authorization", "Bearer "+s.apiKey)
			resp, err := s.httpClient.Do(delReq)
			if err != nil {
				cleanupErr = fmt.Errorf("E2B cleanup DELETE failed: %w", err)
			} else {
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusGone {
					cleanupErr = fmt.Errorf("E2B cleanup DELETE returned unexpected status %d", resp.StatusCode)
				}
			}
		}
		if cleanupErr != nil {
			slog.Warn("E2B sandbox cleanup DELETE failed", "e2b_id", s.e2bID, "error", cleanupErr)
		}
	}
	if s.guard != nil && s.e2bID != "" {
		s.guard.UnregisterSandbox(s.e2bID)
	}

	return cleanupErr
}

func parseTCPPort(raw string) (int, error) {
	if raw == "" || len(raw) > 5 {
		return 0, errors.New("invalid E2B_PROXY_PORT")
	}
	val := 0
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch < '0' || ch > '9' {
			return 0, errors.New("invalid E2B_PROXY_PORT")
		}
		val = val*10 + int(ch-'0')
	}
	if val < 1 || val > 65535 {
		return 0, errors.New("E2B_PROXY_PORT must be between 1 and 65535")
	}
	return val, nil
}

// setupProxy configures Shadowsocks inside the microVM via a 0600 temp JSON config
// so credentials are never exposed in /proc/*/cmdline.
func (s *MicroVMSandbox) setupProxy(ctx context.Context, cfg Config) error {
	port := strings.TrimSpace(cfg.ProxyPort)
	if port == "" {
		port = "8388"
	}
	portNum, err := parseTCPPort(port)
	if err != nil {
		return err
	}
	method := strings.TrimSpace(cfg.ProxyMethod)
	if method == "" {
		method = "aes-256-gcm"
	}
	if cfg.ProxyPassword == "" {
		return errors.New("E2B_PROXY_PASSWORD is required when E2B_PROXY_HOST is configured")
	}

	if strings.ContainsAny(cfg.ProxyHost, " \t\r\n\x00'\"") ||
		strings.ContainsAny(method, " \t\r\n\x00'\"") {
		return errors.New("invalid E2B proxy configuration parameters")
	}

	ssConfig := struct {
		Server       string `json:"server"`
		ServerPort   int    `json:"server_port"`
		LocalAddress string `json:"local_address"`
		LocalPort    int    `json:"local_port"`
		Password     string `json:"password"`
		Method       string `json:"method"`
	}{
		Server:       cfg.ProxyHost,
		ServerPort:   portNum,
		LocalAddress: "127.0.0.1",
		LocalPort:    1080,
		Password:     cfg.ProxyPassword,
		Method:       method,
	}
	cfgJSON, err := json.Marshal(ssConfig)
	if err != nil {
		return fmt.Errorf("failed to marshal proxy config: %w", err)
	}

	cmd := fmt.Sprintf(
		"CFG_FILE=\"$(umask 077 && mktemp /tmp/ss-XXXXXX.json)\" && trap 'rm -f \"$CFG_FILE\"' EXIT && printf '%%s' %s > \"$CFG_FILE\" && chmod 600 \"$CFG_FILE\" && sslocal -c \"$CFG_FILE\" -d && git config --global http.proxy socks5://127.0.0.1:1080",
		sandbox.ShSingleQuote(string(cfgJSON)),
	)

	res, err := s.runInDir(ctx, "", cmd, nil, 10*time.Second)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("proxy startup failed (exit %d): %s", res.ExitCode, res.Stderr)
	}
	return nil
}

// cloneRepository clones the repository inside the microVM
func (s *MicroVMSandbox) cloneRepository(ctx context.Context, params sandbox.CreateSandboxParams) error {
	plan, err := sandbox.BuildClonePlan(s.repoDir, params)
	if err != nil {
		return err
	}

	res, err := s.runInDir(ctx, "", plan.MainCmd, plan.Envs, 5*time.Minute)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("git clone failed in sandbox (exit %d): %s", res.ExitCode, res.Stderr)
	}

	if plan.PatchApply != "" {
		patchRes, err := s.runInDir(ctx, "", plan.PatchApply, nil, 30*time.Second)
		if err != nil {
			return fmt.Errorf("patch apply failed in sandbox: %w", err)
		}
		if patchRes == nil || patchRes.ExitCode != 0 {
			exitCode := -1
			stderr := "nil sandbox command result"
			if patchRes != nil {
				exitCode = patchRes.ExitCode
				stderr = patchRes.Stderr
			}
			return fmt.Errorf("patch apply failed in sandbox (exit %d): %s", exitCode, stderr)
		}
	}
	if plan.BaseFetchCmd != "" {
		baseRes, err := s.runInDir(ctx, "", plan.BaseFetchCmd, plan.Envs, 2*time.Minute)
		if err != nil {
			return fmt.Errorf("base branch fetch failed in sandbox: %w", err)
		}
		if baseRes == nil || baseRes.ExitCode != 0 {
			exitCode := -1
			stderr := "nil sandbox command result"
			if baseRes != nil {
				exitCode = baseRes.ExitCode
				stderr = baseRes.Stderr
			}
			return fmt.Errorf("base branch fetch failed in sandbox (exit %d): %s", exitCode, stderr)
		}
	}
	return nil
}

// RemoteCommands and ISandbox methods delegate to the shared validated adapter in contracts.
func (s *MicroVMSandbox) Grep(ctx context.Context, pattern, targetPath, glob string) (string, error) {
	return s.RemoteCommands().Grep(ctx, pattern, targetPath, glob)
}

func (s *MicroVMSandbox) Read(ctx context.Context, targetPath string, start, end int) (string, error) {
	return s.RemoteCommands().Read(ctx, targetPath, start, end)
}

func (s *MicroVMSandbox) ListDir(ctx context.Context, targetPath string, maxDepth int) (string, error) {
	return s.RemoteCommands().ListDir(ctx, targetPath, maxDepth)
}

func (s *MicroVMSandbox) Exec(ctx context.Context, command string) (*sandbox.SandboxRunResult, error) {
	return s.RemoteCommands().Exec(ctx, command)
}

func (s *MicroVMSandbox) RunCommand(ctx context.Context, req sandbox.CommandRequest) (*sandbox.CommandResult, error) {
	return sandbox.NewRemoteCommandAdapter(s.repoDir, s.Run, s.Run).RunCommand(ctx, req)
}

func (s *MicroVMSandbox) Destroy(ctx context.Context) error {
	return s.Cleanup(ctx)
}

type envdStartRequest struct {
	Process envdProcessSpec `json:"process"`
}

type envdProcessSpec struct {
	Cmd  string            `json:"cmd"`
	Args []string          `json:"args"`
	Envs map[string]string `json:"envs,omitempty"`
	Cwd  string            `json:"cwd,omitempty"`
}

type envdEndStreamFrame struct {
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type envdStreamEventFrame struct {
	Event struct {
		Data *struct {
			Stdout string `json:"stdout"`
			Stderr string `json:"stderr"`
		} `json:"data"`
		End *struct {
			ExitCode *int   `json:"exitCode"`
			Exited   bool   `json:"exited"`
			Status   string `json:"status"`
			Error    string `json:"error"`
		} `json:"end"`
	} `json:"event"`
}

func isLoopbackEndpoint(rawEndpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(rawEndpoint))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func resolveEnvdStartURL(endpoint, domain, e2bID string) string {
	if domain != "" && e2bID != "" && !isLoopbackEndpoint(endpoint) {
		return fmt.Sprintf("https://49983-%s.%s/process.Process/Start", url.PathEscape(e2bID), domain)
	}
	return fmt.Sprintf("%s/process.Process/Start", strings.TrimRight(endpoint, "/"))
}

func encodeConnectFrame(v any) ([]byte, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(payload) > math.MaxUint32-5 {
		return nil, fmt.Errorf("connect frame payload too large: %d bytes", len(payload))
	}
	frame := make([]byte, 5+len(payload))
	frame[0] = 0x00
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
	copy(frame[5:], payload)
	return frame, nil
}

func parseConnectProcessStream(raw []byte, start time.Time) (*sandbox.SandboxRunResult, error) {
	var stdoutBuf, stderrBuf strings.Builder
	var sawEnd bool
	exitCode := -1

	offset := 0
	for offset+5 <= len(raw) {
		flags := raw[offset]
		frameLen := int(binary.BigEndian.Uint32(raw[offset+1 : offset+5]))
		if frameLen < 0 || offset+5+frameLen > len(raw) {
			return nil, sandbox.ClassifyProviderError("e2b", errors.New("truncated E2B ConnectRPC stream frame"))
		}
		frameBytes := raw[offset+5 : offset+5+frameLen]
		offset += 5 + frameLen

		if flags&0x02 != 0 {
			var trailer envdEndStreamFrame
			if err := json.Unmarshal(frameBytes, &trailer); err != nil {
				return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("invalid E2B ConnectRPC trailer: %w", err))
			}
			if trailer.Error != nil && trailer.Error.Message != "" {
				if trailer.Error.Code == "deadline_exceeded" {
					return &sandbox.SandboxRunResult{
						Stdout:   stdoutBuf.String(),
						Stderr:   stderrBuf.String(),
						ExitCode: -1,
						TimedOut: true,
						Duration: time.Since(start),
					}, sandbox.ClassifyProviderError("e2b", fmt.Errorf("E2B command timed out: %s", trailer.Error.Message))
				}
				return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("E2B envd %s: %s", trailer.Error.Code, trailer.Error.Message))
			}
			continue
		}

		var evFrame envdStreamEventFrame
		if err := json.Unmarshal(frameBytes, &evFrame); err != nil {
			return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("invalid E2B ConnectRPC event: %w", err))
		}
		if evFrame.Event.Data != nil {
			if evFrame.Event.Data.Stdout != "" {
				decoded, err := base64.StdEncoding.DecodeString(evFrame.Event.Data.Stdout)
				if err != nil {
					return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("invalid E2B stdout base64: %w", err))
				}
				stdoutBuf.Write(decoded)
			}
			if evFrame.Event.Data.Stderr != "" {
				decoded, err := base64.StdEncoding.DecodeString(evFrame.Event.Data.Stderr)
				if err != nil {
					return nil, sandbox.ClassifyProviderError("e2b", fmt.Errorf("invalid E2B stderr base64: %w", err))
				}
				stderrBuf.Write(decoded)
			}
		}
		if evFrame.Event.End != nil {
			sawEnd = true
			end := evFrame.Event.End
			switch {
			case end.ExitCode != nil:
				exitCode = *end.ExitCode
			case end.Exited && end.Error == "":
				exitCode = 0
			case end.Status == "exit status 0":
				exitCode = 0
			default:
				exitCode = 1
				if end.Error != "" && stderrBuf.Len() == 0 {
					stderrBuf.WriteString(end.Error)
				}
			}
		}
	}

	if offset != len(raw) {
		return nil, sandbox.ClassifyProviderError("e2b", errors.New("trailing bytes in E2B ConnectRPC response"))
	}
	if !sawEnd {
		return nil, sandbox.ClassifyProviderError("e2b", errors.New("E2B command stream ended without completion event"))
	}

	return &sandbox.SandboxRunResult{
		Stdout:   sandbox.SanitizeSandboxStdio(stdoutBuf.String(), int(sandbox.MaxEnvdStreamBytes)),
		Stderr:   sandbox.SanitizeSandboxStdio(stderrBuf.String(), int(sandbox.MaxEnvdStreamBytes)),
		ExitCode: exitCode,
		Duration: time.Since(start),
	}, nil
}
