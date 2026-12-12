package contracts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// SandboxErrorKind categorizes remote sandbox failures for intelligent failover and cooldown decisions.
type SandboxErrorKind string

const (
	ErrKindQuota          SandboxErrorKind = "quota"
	ErrKindRateLimit      SandboxErrorKind = "rate_limit"
	ErrKindAuth           SandboxErrorKind = "auth"
	ErrKindUnavailable    SandboxErrorKind = "unavailable"
	ErrKindInvalidRequest SandboxErrorKind = "invalid_request"
)

// SandboxProviderError wraps provider HTTP or runtime failures with classification metadata
// so the failover orchestrator knows whether to fail over immediately and how long to cool down a tier.
type SandboxProviderError struct {
	Provider   string
	StatusCode int
	Kind       SandboxErrorKind
	Err        error
}

func (e *SandboxProviderError) Error() string {
	if e == nil {
		return ""
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s sandbox error (%s, HTTP %d): %v", e.Provider, e.Kind, e.StatusCode, e.Err)
	}
	return fmt.Sprintf("%s sandbox error (%s): %v", e.Provider, e.Kind, e.Err)
}

func (e *SandboxProviderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// CooldownDuration returns an appropriate tier backoff window for this error kind.
func (e *SandboxProviderError) CooldownDuration() time.Duration {
	if e == nil {
		return 0
	}
	switch e.Kind {
	case ErrKindAuth:
		return 15 * time.Minute
	case ErrKindQuota:
		return 10 * time.Minute
	case ErrKindRateLimit:
		return 30 * time.Second
	case ErrKindUnavailable:
		return 30 * time.Second
	default:
		return 0
	}
}

// ClassifyHTTPResponse maps non-2xx HTTP status codes and response bodies into a SandboxProviderError.
func ClassifyHTTPResponse(provider string, statusCode int, body string) error {
	snippet := strings.TrimSpace(body)
	if len(snippet) > 400 {
		snippet = snippet[:400] + "..."
	}
	lower := strings.ToLower(snippet)
	kind := ErrKindUnavailable

	switch statusCode {
	case 401, 403:
		kind = ErrKindAuth
	case 402:
		kind = ErrKindQuota
	case 429:
		if strings.Contains(lower, "quota") || strings.Contains(lower, "credit") || strings.Contains(lower, "billing") || strings.Contains(lower, "limit exceeded") {
			kind = ErrKindQuota
		} else {
			kind = ErrKindRateLimit
		}
	case 404, 408, 409, 410:
		kind = ErrKindUnavailable
	case 400, 422:
		if strings.Contains(lower, "quota") || strings.Contains(lower, "limit") || strings.Contains(lower, "capacity") || strings.Contains(lower, "credit") {
			kind = ErrKindQuota
		} else {
			kind = ErrKindInvalidRequest
		}
	default:
		if statusCode >= 500 {
			kind = ErrKindUnavailable
		} else if statusCode >= 400 {
			kind = ErrKindInvalidRequest
		}
	}

	return &SandboxProviderError{
		Provider:   provider,
		StatusCode: statusCode,
		Kind:       kind,
		Err:        errors.New(snippet),
	}
}

// ClassifyProviderError wraps arbitrary transport/runtime errors with SandboxErrorKind.
func ClassifyProviderError(provider string, err error) *SandboxProviderError {
	if err == nil {
		return nil
	}
	var existing *SandboxProviderError
	if errors.As(err, &existing) {
		return existing
	}

	kind := ErrKindUnavailable
	lower := strings.ToLower(err.Error())
	var netErr net.Error
	switch {
	case strings.Contains(lower, "quota") || strings.Contains(lower, "insufficient") || strings.Contains(lower, "billing") || strings.Contains(lower, "payment required"):
		kind = ErrKindQuota
	case strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests") || strings.Contains(lower, "429"):
		kind = ErrKindRateLimit
	case strings.Contains(lower, "unauthorized") || strings.Contains(lower, "forbidden") || strings.Contains(lower, "invalid api key"):
		kind = ErrKindAuth
	case errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded):
		kind = ErrKindUnavailable
	case strings.Contains(lower, "security violation") || strings.Contains(lower, "invalid clone url") || strings.Contains(lower, "invalid git ref"):
		kind = ErrKindInvalidRequest
	}

	return &SandboxProviderError{
		Provider: provider,
		Kind:     kind,
		Err:      err,
	}
}

// IsFailoverWorthy reports whether a failure indicates provider exhaustion/outage/destruction
// rather than an invalid caller argument or explicit caller cancellation.
func IsFailoverWorthy(err error) bool {
	if err == nil {
		return false
	}
	classified := ClassifyProviderError("sandbox", err)
	return classified.Kind != ErrKindInvalidRequest
}

// CleanRelPath validates a relative workspace path and rejects path traversal or absolute paths.
func CleanRelPath(relPath string) (string, error) {
	if strings.ContainsRune(relPath, '\x00') {
		return "", fmt.Errorf("security violation: invalid NUL byte in path")
	}
	cleanRel := filepath.Clean(relPath)
	if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) || cleanRel == ".." {
		return "", fmt.Errorf("security violation: path traversal attempt in sandbox file: %s", relPath)
	}
	return filepath.ToSlash(cleanRel), nil
}

// JoinRepoPath joins a relative path onto repoDir and returns its POSIX guest path safely.
func JoinRepoPath(repoDir, relPath string) (string, error) {
	cleanRel, err := CleanRelPath(relPath)
	if err != nil {
		return "", err
	}
	if cleanRel == "." {
		return repoDir, nil
	}
	return path.Join(repoDir, cleanRel), nil
}

// FilterEnv returns a clean copy of envs with dangerous dynamic-linker/proxy keys removed.
func FilterEnv(envs map[string]string) map[string]string {
	if len(envs) == 0 {
		return nil
	}
	out := make(map[string]string, len(envs))
	for k, v := range envs {
		if !IsBlockedEnvKey(k) {
			out[k] = v
		}
	}
	return out
}

// WrapCommandWithEnv safely prepends filtered POSIX environment exports and optionally cds into workdir.
func WrapCommandWithEnv(workdir, command string, envs map[string]string) string {
	filtered := FilterEnv(envs)
	var prefix strings.Builder
	if len(filtered) > 0 {
		keys := make([]string, 0, len(filtered))
		for k := range filtered {
			if isValidPOSIXEnvName(k) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			prefix.WriteString(k)
			prefix.WriteByte('=')
			prefix.WriteString(ShSingleQuote(filtered[k]))
			prefix.WriteByte(' ')
		}
	}

	core := command
	if prefix.Len() > 0 {
		core = prefix.String() + "sh -c " + ShSingleQuote(command)
	}
	if strings.TrimSpace(workdir) != "" {
		return fmt.Sprintf("mkdir -p %s && cd %s && %s", ShSingleQuote(workdir), ShSingleQuote(workdir), core)
	}
	return core
}

func isValidPOSIXEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// CloneScriptPlan contains validated shell commands and credentials for cloning a repo into any Linux sandbox.
type CloneScriptPlan struct {
	MainCmd      string
	BaseFetchCmd string
	PatchBytes   []byte
	PatchApply   string
	Envs         map[string]string
}

// BuildClonePlan validates clone URL/refs and constructs hardened non-interactive git clone steps.
func BuildClonePlan(repoDir string, params CreateSandboxParams) (*CloneScriptPlan, error) {
	if err := ValidateCloneURL(params.CloneURL, false); err != nil {
		return nil, err
	}
	if err := ValidateGitRef(params.Branch); err != nil {
		return nil, err
	}
	if err := ValidateGitRef(params.BaseBranch); err != nil {
		return nil, err
	}
	if err := ValidateGitRef(params.CheckoutSHA); err != nil {
		return nil, err
	}

	authHeader, err := BuildAuthHeader(params.Platform, params.AuthToken, params.AuthUsername)
	if err != nil {
		return nil, err
	}

	refspec := params.CheckoutSHA
	localRef := "cli-base"
	if refspec == "" {
		if params.PRNumber > 0 {
			refspec = GetPRRefspec(params.Platform, params.PRNumber, params.CloneURL, params.Branch)
			localRef = "pr-head"
		} else {
			refspec = "refs/heads/" + params.Branch
			localRef = "cli-head"
		}
	}

	safeRepoDir := ShSingleQuote(repoDir)
	safeCloneURL := ShSingleQuote(params.CloneURL)
	safeRefspec := ShSingleQuote(refspec)
	safeLocalRef := ShSingleQuote(localRef)

	gitHardening := "-c protocol.ext.allow=never -c protocol.file.allow=never -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.sshCommand=/bin/false -c submodule.recurse=false -c transfer.fsckObjects=true -c fetch.fsckObjects=true"
	fetchCmd := fmt.Sprintf("git %s fetch --depth=1 -- %s %s:%s", gitHardening, safeCloneURL, safeRefspec, safeLocalRef)
	envs := make(map[string]string)
	if authHeader != "" {
		fetchCmd = fmt.Sprintf("git %s -c http.extraHeader=\"$GIT_AUTH_HEADER\" fetch --depth=1 -- %s %s:%s", gitHardening, safeCloneURL, safeRefspec, safeLocalRef)
		envs["GIT_AUTH_HEADER"] = authHeader
	}

	mainCmd := strings.Join([]string{
		fmt.Sprintf("mkdir -p %s", safeRepoDir),
		fmt.Sprintf("git init %s", safeRepoDir),
		fmt.Sprintf("cd %s", safeRepoDir),
		"git config --local core.hooksPath /dev/null",
		"git config --local core.fsmonitor false",
		"git config --local core.sshCommand /bin/false",
		"git config --local submodule.recurse false",
		"git config --local protocol.file.allow never",
		"git config --local protocol.ext.allow never",
		"git config --local transfer.fsckObjects true",
		"git config --local fetch.fsckObjects true",
		fetchCmd,
		fmt.Sprintf("git checkout %s", safeLocalRef),
		fmt.Sprintf("git remote add origin %s", safeCloneURL),
		"git remote set-url --push origin no-push-allowed",
	}, " && ")

	var patchCmd string
	var patchBytes []byte
	if params.UnifiedDiff != "" {
		patchBytes = []byte(params.UnifiedDiff)
		b64 := base64.StdEncoding.EncodeToString(patchBytes)
		patchCmd = fmt.Sprintf(
			"cd %s && PATCH_FILE=\"$(mktemp)\" && trap 'rm -f \"$PATCH_FILE\"' EXIT && printf '%%s' %s | base64 -d > \"$PATCH_FILE\" && git config --local user.email scandrix-cli@scandrix.local && git config --local user.name 'ScanDrix CLI' && (git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c submodule.recurse=false apply --3way --whitespace=nowarn \"$PATCH_FILE\" || git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c submodule.recurse=false apply --whitespace=fix \"$PATCH_FILE\")",
			safeRepoDir, ShSingleQuote(b64),
		)
	}

	var baseFetchCmd string
	if params.BaseBranch != "" {
		safeBaseBranch := ShSingleQuote(params.BaseBranch)
		if authHeader != "" {
			baseFetchCmd = fmt.Sprintf("cd %s && git %s -c http.extraHeader=\"$GIT_AUTH_HEADER\" fetch --depth=1 -- %s refs/heads/%s:refs/remotes/origin/%s",
				safeRepoDir, gitHardening, safeCloneURL, safeBaseBranch, safeBaseBranch)
		} else {
			baseFetchCmd = fmt.Sprintf("cd %s && git %s fetch --depth=1 -- %s refs/heads/%s:refs/remotes/origin/%s",
				safeRepoDir, gitHardening, safeCloneURL, safeBaseBranch, safeBaseBranch)
		}
	}

	return &CloneScriptPlan{
		MainCmd:      mainCmd,
		BaseFetchCmd: baseFetchCmd,
		PatchBytes:   patchBytes,
		PatchApply:   patchCmd,
		Envs:         envs,
	}, nil
}

// RunFunc executes a shell command inside a sandbox workspace.
type RunFunc func(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*SandboxRunResult, error)

// RemoteCommandAdapter implements RemoteCommands and RunCommand uniformly for any SandboxInstance.
type RemoteCommandAdapter struct {
	repoDir  string
	readRun  RunFunc
	writeRun RunFunc
}

// NewRemoteCommandAdapter constructs a RemoteCommands + RunCommand bridge sharing validated path/flag logic.
func NewRemoteCommandAdapter(repoDir string, readRun, writeRun RunFunc) *RemoteCommandAdapter {
	if writeRun == nil {
		writeRun = readRun
	}
	if readRun == nil {
		readRun = writeRun
	}
	return &RemoteCommandAdapter{
		repoDir:  repoDir,
		readRun:  readRun,
		writeRun: writeRun,
	}
}

func (a *RemoteCommandAdapter) Grep(ctx context.Context, pattern, targetRel, glob string) (string, error) {
	targetPath, err := ResolveRepoPath(a.repoDir, targetRel)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(strings.TrimSpace(glob), "-") {
		return "", errors.New("invalid glob pattern")
	}
	safePattern := ShSingleQuote(pattern)
	safePath := ShSingleQuote(targetPath)
	globArg := ""
	if glob != "" {
		globArg = fmt.Sprintf(" --glob %s", ShSingleQuote(glob))
	}
	// Fallback to grep -rn if rg is absent on minimal container images.
	cmd := fmt.Sprintf("cd %s && (rg --no-heading -n%s -- %s %s 2>/dev/null || grep -rn -- %s %s)",
		ShSingleQuote(a.repoDir), globArg, safePattern, safePath, safePattern, safePath)
	res, err := a.readRun(ctx, cmd, nil, 30*time.Second)
	if err != nil {
		return "", err
	}
	if res.ExitCode >= 2 && res.Stderr != "" {
		return "Error: " + res.Stderr, nil
	}
	if res.Stdout == "" {
		return "No matches found.", nil
	}
	return res.Stdout, nil
}

func (a *RemoteCommandAdapter) Read(ctx context.Context, targetRel string, start, end int) (string, error) {
	targetPath, err := ResolveRepoPath(a.repoDir, targetRel)
	if err != nil {
		return "", err
	}
	safePath := ShSingleQuote(targetPath)
	cmd := fmt.Sprintf("cat -- %s", safePath)
	if !(start == 0 && end == 0) {
		startLine := start
		if startLine < 1 {
			startLine = 1
		}
		if end < startLine {
			end = startLine + 200
		}
		cmd = fmt.Sprintf("sed -n '%d,%dp' -- %s", startLine, end, safePath)
	}
	res, err := a.readRun(ctx, cmd, nil, 15*time.Second)
	if err != nil {
		return "", err
	}
	return res.Stdout, nil
}

func (a *RemoteCommandAdapter) ListDir(ctx context.Context, targetRel string, maxDepth int) (string, error) {
	targetPath, err := ResolveRepoPath(a.repoDir, targetRel)
	if err != nil {
		return "", err
	}
	if maxDepth <= 0 {
		maxDepth = 2
	}
	if maxDepth > 20 {
		maxDepth = 20
	}
	safePath := ShSingleQuote(targetPath)
	cmd := fmt.Sprintf("find %s -maxdepth %d -type f", safePath, maxDepth)
	res, err := a.readRun(ctx, cmd, nil, 30*time.Second)
	if err != nil {
		return "", err
	}
	return res.Stdout, nil
}

func (a *RemoteCommandAdapter) Exec(ctx context.Context, command string) (*SandboxRunResult, error) {
	cmd := fmt.Sprintf("cd %s && %s", ShSingleQuote(a.repoDir), command)
	return a.writeRun(ctx, cmd, nil, 30*time.Second)
}

func (a *RemoteCommandAdapter) RunCommand(ctx context.Context, req CommandRequest) (*CommandResult, error) {
	cmdStr := req.Command
	if len(req.Args) > 0 {
		quotedArgs := make([]string, len(req.Args))
		for i, arg := range req.Args {
			quotedArgs[i] = ShSingleQuote(arg)
		}
		cmdStr += " " + strings.Join(quotedArgs, " ")
	}
	timeout := time.Duration(req.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	res, err := a.writeRun(ctx, cmdStr, req.Env, timeout)
	if err != nil {
		return nil, err
	}
	return &CommandResult{
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
		ExitCode: res.ExitCode,
		Duration: res.Duration,
		TimedOut: res.TimedOut,
	}, nil
}

// CloneIntoSandbox validates parameters and runs hardened git clone / patch / base-fetch steps
// via runFn so all remote sandbox providers share one injection-safe bootstrap implementation.
func CloneIntoSandbox(ctx context.Context, providerName, repoDir string, params CreateSandboxParams, runFn RunFunc) error {
	plan, err := BuildClonePlan(repoDir, params)
	if err != nil {
		return err
	}

	res, err := runFn(ctx, plan.MainCmd, plan.Envs, 5*time.Minute)
	if err != nil {
		return ClassifyProviderError(providerName, fmt.Errorf("clone command transport failed: %w", err))
	}
	if res == nil || res.ExitCode != 0 {
		code := -1
		stderr := ""
		if res != nil {
			code = res.ExitCode
			stderr = res.Stderr
		}
		return fmt.Errorf("%s git clone failed (exit %d): %s", providerName, code, strings.TrimSpace(stderr))
	}

	if plan.PatchApply != "" {
		patchRes, err := runFn(ctx, plan.PatchApply, nil, 30*time.Second)
		if err != nil {
			return ClassifyProviderError(providerName, fmt.Errorf("patch apply failed in sandbox: %w", err))
		}
		if patchRes == nil || patchRes.ExitCode != 0 {
			exitCode := -1
			stderr := "nil sandbox command result"
			if patchRes != nil {
				exitCode = patchRes.ExitCode
				stderr = patchRes.Stderr
			}
			return ClassifyProviderError(providerName, fmt.Errorf("patch apply failed in sandbox (exit %d): %s", exitCode, stderr))
		}
	}
	if plan.BaseFetchCmd != "" {
		baseRes, err := runFn(ctx, plan.BaseFetchCmd, plan.Envs, 2*time.Minute)
		if err != nil {
			return ClassifyProviderError(providerName, fmt.Errorf("base branch fetch failed in sandbox: %w", err))
		}
		if baseRes == nil || baseRes.ExitCode != 0 {
			exitCode := -1
			stderr := "nil sandbox command result"
			if baseRes != nil {
				exitCode = baseRes.ExitCode
				stderr = baseRes.Stderr
			}
			return ClassifyProviderError(providerName, fmt.Errorf("base branch fetch failed in sandbox (exit %d): %s", exitCode, stderr))
		}
	}
	return nil
}

// DoJSON sends a bounded JSON HTTP request and classifies non-2xx responses for failover routing.
func DoJSON(
	ctx context.Context,
	client *http.Client,
	provider string,
	method string,
	targetURL string,
	headers map[string]string,
	reqBody any,
	out any,
) (int, []byte, error) {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}

	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, ClassifyProviderError(provider, fmt.Errorf("encode request: %w", err))
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, ClassifyProviderError(provider, err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, ClassifyProviderError(provider, err)
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if readErr != nil {
		return resp.StatusCode, nil, ClassifyProviderError(provider, readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, raw, ClassifyHTTPResponse(provider, resp.StatusCode, string(raw))
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, raw, ClassifyProviderError(provider, fmt.Errorf("decode response: %w", err))
		}
	}
	return resp.StatusCode, raw, nil
}
