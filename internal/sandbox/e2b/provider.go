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
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
)

const (
	defaultE2BDomain     = "e2b.dev"
	defaultE2BTimeoutSec = 35 * 60 // 35 minutes ceiling
	repoDir              = "/home/user/repo"
)

// defaultDenyOutCIDRs blocks RFC1918 private networks, CGNAT, loopback, and
// link-local/cloud metadata ranges at the E2B microVM network boundary.
var defaultDenyOutCIDRs = []string{
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.168.0.0/16",
}

// Config holds options for connecting to E2B and spinning up microVMs.
type Config struct {
	APIKey          string
	Domain          string
	Endpoint        string
	TemplateID      string
	TemplateGraphID string
	ProxyHost       string
	ProxyPort       string
	ProxyPassword   string
	ProxyMethod     string
	AllowOut        []string
	DenyOut         []string
	HTTPClient      *http.Client
	DefaultTTL      time.Duration
}

// E2BProvider implements sandbox.ISandboxProvider using cloud-isolated E2B microVMs.
type E2BProvider struct {
	cfg        Config
	httpClient *http.Client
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
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = time.Duration(defaultE2BTimeoutSec) * time.Second
	}
	return &E2BProvider{
		cfg:        cfg,
		httpClient: cfg.HTTPClient,
	}
}

func (p *E2BProvider) IsAvailable() bool {
	return p.cfg.APIKey != ""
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
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil
	}
	return fmt.Errorf("unexpected E2B destroy status: %d", resp.StatusCode)
}

// CreateSandboxWithRepo provisions an E2B microVM and clones the target repo inside it.
func (p *E2BProvider) CreateSandboxWithRepo(ctx context.Context, params sandbox.CreateSandboxParams) (sandbox.SandboxInstance, error) {
	if !p.IsAvailable() {
		return nil, errors.New("E2B_API_KEY is not configured; cannot provision hardware-isolated microVM")
	}

	// 1. Choose template (graph template for graph build stages, default otherwise)
	templateID := p.cfg.TemplateID
	if params.SandboxMetadata != nil && (params.SandboxMetadata["stage"] == "graph-build" || params.SandboxMetadata["stage"] == "graph-incremental") {
		if p.cfg.TemplateGraphID != "" {
			templateID = p.cfg.TemplateGraphID
		}
	}

	// 2. Call E2B API: POST /sandboxes
	timeoutSec := int(p.cfg.DefaultTTL.Seconds())
	if timeoutSec <= 0 {
		timeoutSec = defaultE2BTimeoutSec
	}

	createPayload := map[string]any{
		"templateID": templateID,
		"timeout":    timeoutSec,
		"autoPause":  true,
		"network":    buildNetworkPolicy(p.cfg),
	}
	if len(params.SandboxMetadata) > 0 {
		createPayload["metadata"] = params.SandboxMetadata
	}
	payloadBytes, _ := json.Marshal(createPayload)

	req, err := http.NewRequestWithContext(ctx, "POST", p.cfg.Endpoint+"/sandboxes", bytes.NewReader(payloadBytes))
	if err != nil {
		return nil, fmt.Errorf("failed creating sandbox request: %w", err)
	}
	req.Header.Set("X-API-Key", p.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed communicating with E2B API: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, sandbox.ClassifyHTTPResponse("e2b", resp.StatusCode, string(body))
	}

	var sbxResp struct {
		SandboxID       string `json:"sandboxID"`
		Domain          string `json:"domain"`
		EnvdAccessToken string `json:"envdAccessToken"`
		EnvdVersion     string `json:"envdVersion"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sbxResp); err != nil {
		return nil, fmt.Errorf("failed decoding E2B create response: %w", err)
	}

	sbxUUID, _ := uuid.Parse(sbxResp.SandboxID)
	if sbxUUID == uuid.Nil {
		sbxUUID = uuid.New()
	}

	sbxDomain := strings.TrimSpace(sbxResp.Domain)
	if sbxDomain == "" {
		sbxDomain = p.cfg.Domain
	}

	inst := &MicroVMSandbox{
		id:                sbxUUID,
		e2bID:             sbxResp.SandboxID,
		remoteProvisioned: true,
		apiKey:            p.cfg.APIKey,
		endpoint:        p.cfg.Endpoint,
		domain:          sbxDomain,
		envdAccessToken: sbxResp.EnvdAccessToken,
		httpClient:      p.httpClient,
		repoDir:         repoDir,
		baseBranch:      params.BaseBranch,
		files:           make(map[string][]byte),
		createdAt:       time.Now().UTC(),
		expiresAt:       time.Now().UTC().Add(p.cfg.DefaultTTL),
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

	// 4. Clone repo inside sandbox
	if err := inst.cloneRepository(ctx, params); err != nil {
		return nil, fmt.Errorf("failed cloning repository in E2B sandbox: %w", err)
	}

	cleanupOnFailure = false
	return inst, nil
}

// MicroVMSandbox implements sandbox.SandboxInstance and sandbox.ISandbox for remote containerized execution.
type MicroVMSandbox struct {
	mu                sync.RWMutex
	id                uuid.UUID
	e2bID             string
	remoteProvisioned bool
	apiKey            string
	endpoint        string
	domain          string
	envdAccessToken string
	httpClient      *http.Client
	repoDir         string
	baseBranch      string
	files           map[string][]byte
	createdAt       time.Time
	expiresAt       time.Time
	destroyed       bool
}

// NewMicroVMSandbox initializes an isolated microVM sandbox lease (compatibility factory).
func NewMicroVMSandbox(apiKey, endpoint string, ttl time.Duration) *MicroVMSandbox {
	now := time.Now().UTC()
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	client := &http.Client{Timeout: 30 * time.Second}
	return &MicroVMSandbox{
		id:         uuid.New(),
		e2bID:      uuid.New().String(),
		apiKey:     apiKey,
		endpoint:   endpoint,
		httpClient: client,
		repoDir:    repoDir,
		files:      make(map[string][]byte),
		createdAt:  now,
		expiresAt:  now.Add(ttl),
		destroyed:  false,
	}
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
		if envdToken != "" {
			httpReq.Header.Set("X-Access-Token", envdToken)
		}

		client := httpClient
		if client == nil {
			client = &http.Client{Timeout: execTimeout}
		} else if client.Timeout > 0 && client.Timeout < execTimeout {
			client = &http.Client{
				Transport:     client.Transport,
				CheckRedirect: client.CheckRedirect,
				Jar:           client.Jar,
				Timeout:       execTimeout,
			}
		}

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

		rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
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

func (s *MicroVMSandbox) Cleanup(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.destroyed = true
	s.files = nil

	if s.apiKey != "" && s.endpoint != "" && s.e2bID != "" {
		delReq, err := http.NewRequestWithContext(ctx, "DELETE", fmt.Sprintf("%s/sandboxes/%s", s.endpoint, s.e2bID), nil)
		if err == nil {
			delReq.Header.Set("X-API-Key", s.apiKey)
			delReq.Header.Set("Authorization", "Bearer "+s.apiKey)
			resp, err := s.httpClient.Do(delReq)
			if err == nil {
				_ = resp.Body.Close()
			}
		}
	}

	return nil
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

func buildNetworkPolicy(cfg Config) map[string]any {
	seen := make(map[string]struct{}, len(defaultDenyOutCIDRs)+len(cfg.DenyOut))
	denyOut := make([]string, 0, len(defaultDenyOutCIDRs)+len(cfg.DenyOut))
	for _, cidr := range defaultDenyOutCIDRs {
		seen[cidr] = struct{}{}
		denyOut = append(denyOut, cidr)
	}
	for _, cidr := range cfg.DenyOut {
		trimmed := strings.TrimSpace(cidr)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; !ok {
			seen[trimmed] = struct{}{}
			denyOut = append(denyOut, trimmed)
		}
	}
	netCfg := map[string]any{
		"denyOut": denyOut,
	}
	if len(cfg.AllowOut) > 0 {
		netCfg["allowOut"] = cfg.AllowOut
	}
	return netCfg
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
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
		ExitCode: exitCode,
		Duration: time.Since(start),
	}, nil
}
