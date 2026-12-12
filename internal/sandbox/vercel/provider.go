package vercel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	defaultVercelBaseURL = "https://api.vercel.com"
	defaultVercelRepoDir = "/vercel/sandbox/repo"
	defaultVercelTTL     = 35 * time.Minute
)

// Config holds settings for provisioning Vercel Sandbox Firecracker microVMs.
type Config struct {
	Token       string
	Enabled     bool
	AccountSlug string
	ProjectID   string
	TeamID      string
	BaseURL     string
	DefaultTTL  time.Duration
	HTTPClient  *http.Client
}

// Provider implements contracts.ISandboxProvider using Vercel Sandbox REST v2/v3 endpoints.
type Provider struct {
	cfg        Config
	httpClient *http.Client
}

// NewProvider initializes a Vercel Sandbox provider.
func NewProvider(cfg Config) *Provider {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = defaultVercelBaseURL
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = defaultVercelTTL
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 90 * time.Second}
	}
	return &Provider{
		cfg:        cfg,
		httpClient: cfg.HTTPClient,
	}
}

func (p *Provider) IsAvailable() bool {
	return p.cfg.Enabled && strings.TrimSpace(p.cfg.Token) != ""
}

func (p *Provider) ProviderName() string {
	return "vercel"
}

// DestroyExternal terminates an orphaned Vercel Sandbox session by ID.
func (p *Provider) DestroyExternal(ctx context.Context, externalID string) error {
	return p.KillSession(ctx, externalID)
}

func (p *Provider) headers() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(p.cfg.Token),
	}
}

func (p *Provider) withScopeQuery(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	if strings.TrimSpace(p.cfg.TeamID) != "" {
		q.Set("teamId", strings.TrimSpace(p.cfg.TeamID))
	} else if strings.TrimSpace(p.cfg.AccountSlug) != "" {
		q.Set("slug", strings.TrimSpace(p.cfg.AccountSlug))
	}
	if strings.TrimSpace(p.cfg.ProjectID) != "" {
		q.Set("projectId", strings.TrimSpace(p.cfg.ProjectID))
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (p *Provider) CreateSandboxWithRepo(ctx context.Context, params sandbox.CreateSandboxParams) (sandbox.SandboxInstance, error) {
	if !p.IsAvailable() {
		return nil, &sandbox.SandboxProviderError{
			Provider: "vercel",
			Kind:     sandbox.ErrKindUnavailable,
			Err:      errors.New("Vercel Sandbox is not enabled or VERCEL_TOKEN is not configured"),
		}
	}

	timeoutMs := int(p.cfg.DefaultTTL.Milliseconds())
	if timeoutMs <= 0 {
		timeoutMs = int(defaultVercelTTL.Milliseconds())
	}

	createBody := map[string]any{
		"timeout":   timeoutMs,
		"resources": map[string]any{"vcpus": 2},
		"ports":     []int{},
	}
	if strings.TrimSpace(p.cfg.ProjectID) != "" {
		createBody["projectId"] = strings.TrimSpace(p.cfg.ProjectID)
	}

	var createResp struct {
		Session struct {
			ID     string `json:"id"`
			Cwd    string `json:"cwd"`
			Status string `json:"status"`
		} `json:"session"`
		Sandbox struct {
			ID string `json:"id"`
		} `json:"sandbox"`
	}

	createURL := p.withScopeQuery(p.cfg.BaseURL + "/v3/sandboxes")
	if _, _, err := sandbox.DoJSON(ctx, p.httpClient, "vercel", http.MethodPost, createURL, p.headers(), createBody, &createResp); err != nil {
		return nil, err
	}

	sessionID := strings.TrimSpace(createResp.Session.ID)
	if sessionID == "" {
		return nil, sandbox.ClassifyProviderError("vercel", errors.New("missing session.id in Vercel sandbox create response"))
	}

	cwd := strings.TrimRight(strings.TrimSpace(createResp.Session.Cwd), "/")
	if cwd == "" {
		cwd = "/vercel/sandbox"
	}
	repoDir := cwd + "/repo"
	if cwd == "" {
		repoDir = defaultVercelRepoDir
	}

	sbxUUID, err := uuid.Parse(sessionID)
	if err != nil || sbxUUID == uuid.Nil {
		sbxUUID = uuid.New()
	}

	inst := &Instance{
		id:          sbxUUID,
		sessionID:   sessionID,
		sandboxID:   createResp.Sandbox.ID,
		provider:    p,
		repoDir:     repoDir,
		baseCwd:     cwd,
		baseBranch:  params.BaseBranch,
		files:       make(map[string][]byte),
	}

	cleanupOnFail := true
	defer func() {
		if cleanupOnFail {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = inst.Cleanup(cleanCtx)
			cancel()
		}
	}()

	if err := sandbox.CloneIntoSandbox(ctx, "vercel", inst.repoDir, params, inst.runRaw); err != nil {
		return nil, err
	}

	cleanupOnFail = false
	return inst, nil
}

// KillSession terminates an existing Vercel Sandbox session by session ID.
func (p *Provider) KillSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(p.cfg.Token) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	stopURL := p.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/stop", p.cfg.BaseURL, url.PathEscape(sessionID)))
	_, _, err := sandbox.DoJSON(ctx, p.httpClient, "vercel", http.MethodPost, stopURL, p.headers(), map[string]any{}, nil)
	if err != nil {
		var perr *sandbox.SandboxProviderError
		if errors.As(err, &perr) && (perr.StatusCode == http.StatusNotFound || perr.StatusCode == http.StatusGone) {
			return nil
		}
	}
	return err
}

// Instance represents an active Vercel Sandbox session implementing contracts.SandboxInstance.
type Instance struct {
	mu         sync.RWMutex
	id         uuid.UUID
	sessionID  string
	sandboxID  string
	provider   *Provider
	repoDir    string
	baseCwd    string
	baseBranch string
	files      map[string][]byte
	destroyed  bool
}

func (s *Instance) GetID() uuid.UUID                { return s.id }
func (s *Instance) ProviderName() string            { return "vercel" }
func (s *Instance) ExternalSandboxID() string       { return s.sessionID }
func (s *Instance) GetTier() sandbox.SandboxTier    { return sandbox.TierMicroVM }
func (s *Instance) GetRepoDir() string              { return s.repoDir }
func (s *Instance) GetBaseBranch() string           { return s.baseBranch }
func (s *Instance) RemoteCommands() sandbox.RemoteCommands {
	return sandbox.NewRemoteCommandAdapter(s.repoDir, s.Run, s.Run)
}

func (s *Instance) WriteFile(relPath string, data []byte) error {
	cleanRel, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.destroyed {
		s.mu.Unlock()
		return fmt.Errorf("vercel sandbox %s already destroyed", s.sessionID)
	}
	if s.files == nil {
		s.files = make(map[string][]byte)
	}
	s.files[cleanRel] = append([]byte(nil), data...)
	s.mu.Unlock()

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	hdr := &tar.Header{
		Name: cleanRel,
		Mode: 0o644,
		Size: int64(len(data)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gzw.Close(); err != nil {
		return err
	}

	writeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	targetURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/fs/write", s.provider.cfg.BaseURL, url.PathEscape(s.sessionID)))
	req, err := http.NewRequestWithContext(writeCtx, http.MethodPost, targetURL, &buf)
	if err != nil {
		return sandbox.ClassifyProviderError("vercel", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(s.provider.cfg.Token))
	req.Header.Set("Content-Type", "application/gzip")
	req.Header.Set("x-cwd", s.repoDir)

	resp, err := s.provider.httpClient.Do(req)
	if err != nil {
		return sandbox.ClassifyProviderError("vercel", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return sandbox.ClassifyHTTPResponse("vercel", resp.StatusCode, string(raw))
	}
	return nil
}

func (s *Instance) ReadFile(relPath string) ([]byte, error) {
	cleanRel, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	if s.destroyed {
		s.mu.RUnlock()
		return nil, fmt.Errorf("vercel sandbox %s already destroyed", s.sessionID)
	}
	cached, ok := s.files[cleanRel]
	s.mu.RUnlock()

	readCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	readURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/fs/read", s.provider.cfg.BaseURL, url.PathEscape(s.sessionID)))
	_, raw, err := sandbox.DoJSON(readCtx, s.provider.httpClient, "vercel", http.MethodPost, readURL, s.provider.headers(), map[string]any{
		"path": cleanRel,
		"cwd":  s.repoDir,
	}, nil)
	if err != nil {
		if ok && len(cached) > 0 {
			return append([]byte(nil), cached...), nil
		}
		return nil, err
	}
	return raw, nil
}

func (s *Instance) Run(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*sandbox.SandboxRunResult, error) {
	return s.execInDir(ctx, s.repoDir, command, envs, timeout)
}

func (s *Instance) runRaw(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*sandbox.SandboxRunResult, error) {
	return s.execInDir(ctx, s.baseCwd, command, envs, timeout)
}

func (s *Instance) execInDir(ctx context.Context, cwd, command string, envs map[string]string, timeout time.Duration) (*sandbox.SandboxRunResult, error) {
	s.mu.RLock()
	destroyed := s.destroyed
	s.mu.RUnlock()
	if destroyed {
		return nil, fmt.Errorf("vercel sandbox %s already destroyed", s.sessionID)
	}

	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	start := time.Now()
	filtered := sandbox.FilterEnv(envs)

	cmdURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/cmd", s.provider.cfg.BaseURL, url.PathEscape(s.sessionID)))
	var startResp struct {
		Command struct {
			ID       string `json:"id"`
			ExitCode *int   `json:"exitCode"`
		} `json:"command"`
	}
	body := map[string]any{
		"command": "sh",
		"args":    []string{"-c", command},
		"cwd":     cwd,
		"timeout": int(timeout.Milliseconds()),
	}
	if len(filtered) > 0 {
		body["env"] = filtered
	}
	if _, _, err := sandbox.DoJSON(ctx, s.provider.httpClient, "vercel", http.MethodPost, cmdURL, s.provider.headers(), body, &startResp); err != nil {
		return nil, err
	}
	if startResp.Command.ID == "" {
		return nil, sandbox.ClassifyProviderError("vercel", errors.New("missing command.id from Vercel sandbox cmd response"))
	}

	// Wait for command completion
	waitCtx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()

	var exitCode int
	if startResp.Command.ExitCode != nil {
		exitCode = *startResp.Command.ExitCode
	} else {
		waitURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/cmd/%s?wait=true",
			s.provider.cfg.BaseURL, url.PathEscape(s.sessionID), url.PathEscape(startResp.Command.ID)))
		var finResp struct {
			Command struct {
				ExitCode *int `json:"exitCode"`
			} `json:"command"`
		}
		for {
			if _, _, err := sandbox.DoJSON(waitCtx, s.provider.httpClient, "vercel", http.MethodGet, waitURL, s.provider.headers(), nil, &finResp); err != nil {
				return nil, err
			}
			if finResp.Command.ExitCode != nil {
				exitCode = *finResp.Command.ExitCode
				break
			}
			select {
			case <-waitCtx.Done():
				return &sandbox.SandboxRunResult{
					ExitCode: -1,
					TimedOut: true,
					Duration: time.Since(start),
				}, sandbox.ClassifyProviderError("vercel", waitCtx.Err())
			case <-time.After(150 * time.Millisecond):
			}
		}
	}

	// Fetch stdout/stderr NDJSON logs
	logsURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/cmd/%s/logs",
		s.provider.cfg.BaseURL, url.PathEscape(s.sessionID), url.PathEscape(startResp.Command.ID)))
	_, rawLogs, logErr := sandbox.DoJSON(waitCtx, s.provider.httpClient, "vercel", http.MethodGet, logsURL, s.provider.headers(), nil, nil)
	var stdoutBuf, stderrBuf strings.Builder
	if logErr == nil && len(rawLogs) > 0 {
		for _, line := range strings.Split(string(rawLogs), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var entry struct {
				Stream string `json:"stream"`
				Data   any    `json:"data"`
			}
			if json.Unmarshal([]byte(line), &entry) == nil {
				switch entry.Stream {
				case "stdout":
					if s, ok := entry.Data.(string); ok {
						stdoutBuf.WriteString(s)
					}
				case "stderr":
					if s, ok := entry.Data.(string); ok {
						stderrBuf.WriteString(s)
					}
				}
			}
		}
	}

	return &sandbox.SandboxRunResult{
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
		ExitCode: exitCode,
		Duration: time.Since(start),
	}, nil
}

func (s *Instance) RunCommand(ctx context.Context, req sandbox.CommandRequest) (*sandbox.CommandResult, error) {
	return sandbox.NewRemoteCommandAdapter(s.repoDir, s.Run, s.Run).RunCommand(ctx, req)
}

func (s *Instance) Cleanup(ctx context.Context) error {
	s.mu.Lock()
	if s.destroyed {
		s.mu.Unlock()
		return nil
	}
	s.destroyed = true
	s.files = nil
	sessionID := s.sessionID
	s.mu.Unlock()

	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	_ = path.Clean(s.repoDir)
	return s.provider.KillSession(ctx, sessionID)
}

func (s *Instance) Destroy(ctx context.Context) error {
	return s.Cleanup(ctx)
}
