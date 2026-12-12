// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

// Package previewdast executes isolated container-based DAST checks against
// explicitly authorized and strictly allowlisted preview or staging targets.
package previewdast

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/pathguard"
)

const (
	defaultDASTImage      = "ghcr.io/scandrix/preview-dast:latest"
	defaultDASTRuntime    = "docker"
	defaultDASTTimeout    = 5 * time.Minute
	maxDASTTimeout        = 15 * time.Minute
	maxDASTReportBytes    = 4 << 20 // 4 MiB safety bound on container JSON output
	dastTargetSchemaErr   = "target origin is missing or outside explicit allowlist"
)

var (
	ErrDisabled             = errors.New("preview DAST runner is disabled")
	ErrAuthorizationMissing = errors.New("preview DAST target denied: explicit workspace authorization is required")
	ErrTargetNotAllowlisted = errors.New("preview DAST target denied: " + dastTargetSchemaErr)
	ErrWildcardNotAllowed   = errors.New("preview DAST allowlist denied: wildcard patterns are prohibited")
)

// CommandExecutor runs the configured container CLI via direct argv without shell invocation.
type CommandExecutor func(ctx context.Context, binary string, args []string) (stdout, stderr []byte, exitCode int, err error)

// Config defines fail-closed execution bounds for the preview DAST container runner.
type Config struct {
	Enabled           bool
	AllowLocalPreview bool
	RuntimeBinary     string // docker | podman
	Image             string
	WorkspaceRoot     string
	DefaultTimeout    time.Duration
	LookPathFn        func(string) (string, error)
	ExecFn            CommandExecutor
}

// Request describes a single preview/staging DAST scan against a target URL.
type Request struct {
	WorkspaceID         uuid.UUID
	RepositoryID        uuid.UUID
	ScanID              uuid.UUID
	TargetURL           string
	AllowedTargets      []string
	WorkspaceAuthorized bool
	OpenAPISpecPath     string
	ScanMode            string // quick | standard
	TimeoutSeconds      int
}

// Finding represents a normalized runtime vulnerability detected during DAST probing.
type Finding struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Remediation string `json:"remediation,omitempty"`
	Severity    string `json:"severity"`
	Endpoint    string `json:"endpoint,omitempty"`
	CWE         string `json:"cwe,omitempty"`
	Evidence    string `json:"evidence,omitempty"`
}

// Result reports either container DAST findings or a machine-readable absence status.
type Result struct {
	Status            string        `json:"status"` // completed | disabled | denied | failed
	UnavailableReason string        `json:"unavailableReason,omitempty"`
	TargetURL         string        `json:"targetUrl,omitempty"`
	Findings          []Finding     `json:"findings,omitempty"`
	ExitCode          int           `json:"exitCode"`
	Duration          time.Duration `json:"duration"`
	Summary           string        `json:"summary"`
}

// Runner orchestrates fail-closed preview DAST container scans.
type Runner struct {
	cfg Config
}

// AllowLocalPreviewFromEnv reports whether loopback/private preview targets are explicitly permitted.
func AllowLocalPreviewFromEnv() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("SCANDRIX_DAST_ALLOW_LOCAL_PREVIEW")), "true")
}

// NewRunnerFromEnv initializes a Runner from SCANDRIX_DAST_* environment settings.
func NewRunnerFromEnv() *Runner {
	enabled := strings.EqualFold(strings.TrimSpace(os.Getenv("SCANDRIX_DAST_ENABLED")), "true")
	allowLocal := strings.EqualFold(strings.TrimSpace(os.Getenv("SCANDRIX_DAST_ALLOW_LOCAL_PREVIEW")), "true")
	runtimeBin := strings.TrimSpace(os.Getenv("SCANDRIX_DAST_RUNTIME"))
	image := strings.TrimSpace(os.Getenv("SCANDRIX_DAST_IMAGE"))
	timeout := defaultDASTTimeout
	if raw := strings.TrimSpace(os.Getenv("SCANDRIX_DAST_TIMEOUT_SECONDS")); raw != "" {
		if sec, err := strconv.Atoi(raw); err == nil && sec >= 10 {
			timeout = time.Duration(sec) * time.Second
			if timeout > maxDASTTimeout {
				timeout = maxDASTTimeout
			}
		}
	}
	return NewRunner(Config{
		Enabled:           enabled,
		AllowLocalPreview: allowLocal,
		RuntimeBinary:     runtimeBin,
		Image:             image,
		DefaultTimeout:    timeout,
	})
}

// NewRunner constructs a Runner with hardened defaults for runtime, timeout, and process execution.
func NewRunner(cfg Config) *Runner {
	if strings.TrimSpace(cfg.RuntimeBinary) == "" {
		cfg.RuntimeBinary = defaultDASTRuntime
	}
	if strings.TrimSpace(cfg.Image) == "" {
		cfg.Image = defaultDASTImage
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = defaultDASTTimeout
	}
	if cfg.DefaultTimeout > maxDASTTimeout {
		cfg.DefaultTimeout = maxDASTTimeout
	}
	if cfg.LookPathFn == nil {
		cfg.LookPathFn = exec.LookPath
	}
	if cfg.ExecFn == nil {
		cfg.ExecFn = runContainerArgv
	}
	return &Runner{cfg: cfg}
}

// ValidateTarget checks authorization, builds an O(1) canonical origin set from AllowedTargets
// (rejecting any wildcards), and validates TargetURL via netguard against SSRF/private ranges.
func (r *Runner) ValidateTarget(req Request) (*url.URL, error) {
	if !req.WorkspaceAuthorized {
		return nil, ErrAuthorizationMissing
	}
	if strings.TrimSpace(req.TargetURL) == "" || len(req.AllowedTargets) == 0 {
		return nil, ErrTargetNotAllowlisted
	}

	opts := netguard.Options{
		BlockPrivateNetworks: !r.cfg.AllowLocalPreview,
		AllowHTTPLoopback:    r.cfg.AllowLocalPreview,
		DisableRedirects:     true,
	}

	allowedSet := make(map[string]struct{}, len(req.AllowedTargets))
	for _, entry := range req.AllowedTargets {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "*") {
			return nil, ErrWildcardNotAllowed
		}
		parsedAllowed, aErr := netguard.Validate(trimmed, opts)
		if aErr != nil {
			continue
		}
		allowedSet[canonicalOrigin(parsedAllowed)] = struct{}{}
	}
	if len(allowedSet) == 0 {
		return nil, ErrTargetNotAllowlisted
	}

	targetParsed, err := netguard.Validate(req.TargetURL, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTargetNotAllowlisted, err)
	}
	origin := canonicalOrigin(targetParsed)
	if _, ok := allowedSet[origin]; !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetNotAllowlisted, origin)
	}
	return targetParsed, nil
}

// ValidateAllowlistEntries enforces netguard + non-wildcard constraints on candidate DAST origins
// before persisting workspace configuration in PostgreSQL.
func ValidateAllowlistEntries(entries []string, allowLocal bool) ([]string, error) {
	opts := netguard.Options{
		BlockPrivateNetworks: !allowLocal,
		AllowHTTPLoopback:    allowLocal,
		DisableRedirects:     true,
	}
	seen := make(map[string]bool, len(entries))
	clean := make([]string, 0, len(entries))
	for _, raw := range entries {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "*") {
			return nil, ErrWildcardNotAllowed
		}
		parsed, err := netguard.Validate(trimmed, opts)
		if err != nil {
			return nil, fmt.Errorf("invalid allowlist origin %q: %w", trimmed, err)
		}
		orig := canonicalOrigin(parsed)
		if !seen[orig] {
			seen[orig] = true
			clean = append(clean, strings.TrimRight(parsed.String(), "/"))
		}
	}
	return clean, nil
}

// Run enforces authorization/allowlist/path checks and runs ScanDrix's hardened DAST container.
func (r *Runner) Run(ctx context.Context, req Request) (*Result, error) {
	start := time.Now()
	if r == nil || !r.cfg.Enabled {
		return &Result{
			Status:            "disabled",
			UnavailableReason: "dast_runner_disabled",
			Duration:          time.Since(start),
			Summary:           "Preview DAST scanning is disabled (SCANDRIX_DAST_ENABLED != true).",
		}, nil
	}

	validatedURL, err := r.ValidateTarget(req)
	if err != nil {
		return &Result{
			Status:            "denied",
			UnavailableReason: err.Error(),
			TargetURL:         strings.TrimSpace(req.TargetURL),
			Duration:          time.Since(start),
			Summary:           "Preview DAST scan rejected by target allowlist/authorization gate.",
		}, err
	}

	runtimeBase := filepath.Base(strings.TrimSpace(r.cfg.RuntimeBinary))
	if runtimeBase != "docker" && runtimeBase != "podman" {
		return &Result{
			Status:            "failed",
			UnavailableReason: "unsupported_container_runtime",
			Duration:          time.Since(start),
		}, fmt.Errorf("unsupported DAST container runtime %q: must be docker or podman", r.cfg.RuntimeBinary)
	}
	binPath, lpErr := r.cfg.LookPathFn(runtimeBase)
	if lpErr != nil || strings.TrimSpace(binPath) == "" {
		return &Result{
			Status:            "disabled",
			UnavailableReason: "container_runtime_unavailable",
			TargetURL:         validatedURL.String(),
			Duration:          time.Since(start),
			Summary:           fmt.Sprintf("Container runtime %q is not installed on worker host.", runtimeBase),
		}, nil
	}

	resolvedSpecHostPath := ""
	if spec := strings.TrimSpace(req.OpenAPISpecPath); spec != "" {
		if strings.TrimSpace(r.cfg.WorkspaceRoot) == "" {
			return &Result{
				Status:            "denied",
				UnavailableReason: "openapi_mount_root_unconfigured",
				Duration:          time.Since(start),
			}, errors.New("workspace root is required when OpenAPISpecPath is provided")
		}
		resolved, pErr := pathguard.ResolveExisting(r.cfg.WorkspaceRoot, spec)
		if pErr != nil {
			return &Result{
				Status:            "denied",
				UnavailableReason: "unsafe_openapi_spec_path",
				Duration:          time.Since(start),
			}, pErr
		}
		resolvedSpecHostPath = resolved
	}

	scanMode := strings.ToLower(strings.TrimSpace(req.ScanMode))
	if scanMode != "quick" && scanMode != "standard" {
		scanMode = "quick"
	}

	timeout := r.cfg.DefaultTimeout
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
		if timeout > maxDASTTimeout {
			timeout = maxDASTTimeout
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := buildHardenedContainerArgs(r.cfg.Image, validatedURL.String(), scanMode, resolvedSpecHostPath)
	stdout, stderr, exitCode, execErr := r.cfg.ExecFn(runCtx, binPath, args)
	if execErr != nil {
		return &Result{
			Status:            "failed",
			UnavailableReason: fmt.Sprintf("container_exec_error: %v", execErr),
			TargetURL:         validatedURL.String(),
			ExitCode:          exitCode,
			Duration:          time.Since(start),
			Summary:           strings.TrimSpace(string(stderr)),
		}, execErr
	}

	findings, parseErr := parseDASTOutput(stdout)
	if parseErr != nil {
		return &Result{
			Status:            "failed",
			UnavailableReason: fmt.Sprintf("invalid_dast_json_output: %v", parseErr),
			TargetURL:         validatedURL.String(),
			ExitCode:          exitCode,
			Duration:          time.Since(start),
			Summary:           strings.TrimSpace(string(stderr)),
		}, parseErr
	}

	return &Result{
		Status:    "completed",
		TargetURL: validatedURL.String(),
		Findings:  findings,
		ExitCode:  exitCode,
		Duration:  time.Since(start),
		Summary:   fmt.Sprintf("ScanDrix preview DAST completed against %s (%d findings).", validatedURL.Host, len(findings)),
	}, nil
}

func buildHardenedContainerArgs(image, targetURL, scanMode, openAPISpecHostPath string) []string {
	args := []string{
		"run", "--rm", "--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=256",
		"--memory=1g",
		"--cpus=1.0",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=128m",
	}
	if openAPISpecHostPath != "" {
		args = append(args, "-v", openAPISpecHostPath+":/workspace/openapi.json:ro")
	}
	args = append(args,
		image,
		"--target", targetURL,
		"--scan-mode", scanMode,
		"--output-json", "-",
	)
	if openAPISpecHostPath != "" {
		args = append(args, "--openapi", "/workspace/openapi.json")
	}
	return args
}

func runContainerArgv(ctx context.Context, binary string, args []string) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	out := outBuf.Bytes()
	if len(out) > maxDASTReportBytes {
		return out[:maxDASTReportBytes], errBuf.Bytes(), -1, fmt.Errorf("DAST output exceeded %d byte safety limit", maxDASTReportBytes)
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return out, errBuf.Bytes(), ee.ExitCode(), nil
		}
		return out, errBuf.Bytes(), -1, err
	}
	return out, errBuf.Bytes(), 0, nil
}

type dastReportEnvelope struct {
	Findings []Finding `json:"findings"`
}

func parseDASTOutput(raw []byte) ([]Finding, error) {
	if len(raw) > maxDASTReportBytes {
		return nil, fmt.Errorf("output exceeded %d bytes", maxDASTReportBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var env dastReportEnvelope
	if err := json.Unmarshal(trimmed, &env); err == nil && env.Findings != nil {
		return normalizeFindings(env.Findings), nil
	}
	var direct []Finding
	if err := json.Unmarshal(trimmed, &direct); err == nil {
		return normalizeFindings(direct), nil
	}
	return nil, errors.New("expected JSON object {findings:[...]} or array")
}

func normalizeFindings(in []Finding) []Finding {
	out := make([]Finding, 0, len(in))
	for _, f := range in {
		if strings.TrimSpace(f.Title) == "" {
			continue
		}
		sev := strings.ToLower(strings.TrimSpace(f.Severity))
		switch sev {
		case "critical", "high", "medium", "low":
		default:
			sev = "medium"
		}
		f.Severity = sev
		out = append(out, f)
	}
	return out
}

func canonicalOrigin(u *url.URL) string {
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return fmt.Sprintf("%s://%s:%s", scheme, host, port)
}
