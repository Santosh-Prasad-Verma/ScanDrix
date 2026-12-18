package sandscale

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	defaultSandscaleBaseURL    = "https://api.sandscale.dev"
	defaultSandscaleTemplateID = "builtin:base"
	defaultSandscaleRepoDir    = "/workspace/repo"
	defaultSandscaleTTLSec     = 15 * 60
	minSandscaleTTLSec         = 60
	maxSandscaleTTLSec         = 24 * 60 * 60
	defaultPollInterval        = 250 * time.Millisecond
	maxListPages               = 50
	maxPolicyBodyBytes         = 1 << 20
)

var (
	sandscaleIDPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	instanceRoutePattern = regexp.MustCompile(`^/api/v1/sandbox/instances/([^/]+)(?:/(exec|files|project))?$`)
	sha256HexPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	stockUnsafeTemplates = map[string]struct{}{
		"base":      {},
		"go":        {},
		"node":      {},
		"python":    {},
		"default":   {},
		"universal": {},
		"ci":        {},
	}
)

// IsDigestPinnedImage reports whether ref uses an immutable repo/image@sha256:<64 hex> digest.
func IsDigestPinnedImage(ref string) bool {
	trimmed := strings.TrimSpace(ref)
	repo, digest, ok := strings.Cut(trimmed, "@sha256:")
	if !ok || repo == "" || strings.ContainsAny(repo, " \t\r\n") {
		return false
	}
	return sha256HexPattern.MatchString(digest)
}

// IsStockUnsafeTemplate reports whether tmpl is empty, a stock Sandscale builtin template,
// or a non-digest-pinned OCI image reference (such as :latest).
func IsStockUnsafeTemplate(tmpl string) bool {
	trimmed := strings.TrimSpace(tmpl)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "builtin:") || strings.HasPrefix(lower, "stock:") {
		return true
	}
	if strings.ContainsAny(trimmed, "@/:") {
		return !IsDigestPinnedImage(trimmed)
	}
	_, bad := stockUnsafeTemplates[lower]
	return bad
}

// ValidateProductionConfig verifies Sandscale uses non-stock custom templates or digest-pinned
// @sha256 images before running in production/staging.
func (p *Provider) ValidateProductionConfig() error {
	if !p.IsAvailable() {
		if p != nil && p.initErr != nil {
			return p.initErr
		}
		return errors.New("SANDSCALE_API_KEY is not configured")
	}
	hasDefault := strings.TrimSpace(p.cfg.TemplateID) != ""
	hasSplit := strings.TrimSpace(p.cfg.TemplateStaticID) != "" && strings.TrimSpace(p.cfg.TemplateTestID) != ""
	if !hasDefault && !hasSplit {
		return errors.New("production Sandscale fallback requires custom hardened SANDSCALE_TEMPLATE_ID or both SANDSCALE_TEMPLATE_STATIC_ID and SANDSCALE_TEMPLATE_TEST_ID")
	}
	for _, pair := range []struct {
		name string
		val  string
	}{
		{"SANDSCALE_TEMPLATE_ID", p.cfg.TemplateID},
		{"SANDSCALE_TEMPLATE_STATIC_ID", p.cfg.TemplateStaticID},
		{"SANDSCALE_TEMPLATE_TEST_ID", p.cfg.TemplateTestID},
		{"SANDSCALE_TEMPLATE_GRAPH_ID", p.cfg.TemplateGraphID},
	} {
		v := strings.TrimSpace(pair.val)
		if v == "" {
			continue
		}
		lower := strings.ToLower(v)
		if strings.HasPrefix(lower, "builtin:") || strings.HasPrefix(lower, "stock:") {
			return fmt.Errorf("security violation: %s=%q is a stock template forbidden in production/staging", pair.name, v)
		}
		if strings.ContainsAny(v, "@/:") && !IsDigestPinnedImage(v) {
			return fmt.Errorf("security violation: %s=%q must use immutable @sha256:<64 hex> image digest", pair.name, v)
		}
		if IsStockUnsafeTemplate(v) {
			return fmt.Errorf("security violation: %s=%q is a stock template forbidden in production/staging", pair.name, v)
		}
	}
	return nil
}

// DistinctTemplates returns de-duplicated configured Sandscale template/image identifiers.
func (p *Provider) DistinctTemplates() []string {
	if p == nil {
		return nil
	}
	candidates := []string{
		p.cfg.TemplateStaticID,
		p.cfg.TemplateTestID,
		p.cfg.TemplateID,
		p.cfg.TemplateGraphID,
	}
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// ProbeTemplates sequentially boots each configured Sandscale template offline (network=none),
// verifies pre-flight egress blocking (and optional runtime hardening), emits telemetry, and deletes every VM.
func (p *Provider) ProbeTemplates(ctx context.Context, checkHardening bool) error {
	if !p.IsAvailable() {
		return errors.New("sandscale provider is not available (set SANDSCALE_API_KEY)")
	}
	templates := p.DistinctTemplates()
	if len(templates) == 0 {
		return errors.New("no Sandscale template IDs configured")
	}

	enforceHardening := checkHardening || p.cfg.RequireHardenedRuntime || contracts.IsProductionLikeEnv()
	var hardening *contracts.RuntimeHardeningOptions
	if enforceHardening {
		hardening = &contracts.RuntimeHardeningOptions{
			RequireNonRoot:  true,
			RequireNoSudo:   true,
			RequireExecTmp:  true,
			RequireUlimitF:  true,
			RequireUnpacker: true,
		}
	}
	ks := p.KillSwitch()

	for _, tmpl := range templates {
		meta, err := contracts.BuildHardenedMetadata(map[string]string{
			"stage":    "canary",
			"lease_id": "canary-" + uuid.NewString(),
		}, p.cfg.Environment, true)
		if err != nil {
			telemetry.GetMetrics().RecordSandboxCanaryProbe("sandscale:"+tmpl, "meta_error", err.Error())
			return fmt.Errorf("sandscale template %s metadata invalid: %w", tmpl, err)
		}
		sanitized := contracts.SanitizeSandboxMetadata(meta, 32, 64, 512)
		inst, bootErr := p.bootSingleInstance(ctx, contracts.CreateSandboxParams{}, tmpl, true, sanitized)
		if bootErr != nil {
			telemetry.GetMetrics().RecordSandboxCanaryProbe("sandscale:"+tmpl, "create_error", bootErr.Error())
			return fmt.Errorf("sandscale template %s boot failed: %w", tmpl, bootErr)
		}
		if pfErr := contracts.VerifyPreFlightAndHardening(ctx, "sandscale", ks, inst, inst.runIdempotentRaw, hardening); pfErr != nil {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			_ = inst.Cleanup(cleanCtx)
			cancel()
			status := "preflight_failed"
			if errors.Is(pfErr, contracts.ErrRuntimeHardeningFailed) {
				status = "hardening_failed"
			}
			telemetry.GetMetrics().RecordSandboxCanaryProbe("sandscale:"+tmpl, status, pfErr.Error())
			return fmt.Errorf("sandscale template %s failed probe: %w", tmpl, pfErr)
		}
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		_ = inst.Cleanup(cleanCtx)
		cancel()
		telemetry.GetMetrics().RecordSandboxCanaryProbe("sandscale:"+tmpl, "pass", "")
	}
	return nil
}

// Config configures the Sandscale Firecracker microVM provider (Tier 5 fallback).
type Config struct {
	BaseURL                string
	APIKey                 string
	Environment            string
	TemplateID             string
	TemplateStaticID       string
	TemplateTestID         string
	TemplateGraphID        string
	CPUCount               int
	MemMB                  int
	DiskMB                 int
	EnvironmentID          string
	DefaultTTL             time.Duration
	RequireHardenedRuntime bool
	KillSwitch             contracts.KillSwitch
	HTTPClient             *http.Client
}

// Provider implements contracts.ISandboxProvider, contracts.RemoteSandboxDestroyer,
// and contracts.RemoteSandboxLister against the Sandscale REST API (/api/v1/sandbox).
type Provider struct {
	mu         sync.RWMutex
	cfg        Config
	baseURL    string
	httpClient *http.Client
	killSwitch contracts.KillSwitch
	initErr    error
}

// NewProvider initializes a hardened Sandscale provider with method/path/body guards,
// origin pinning, redirect blocking, and bounded HTTP response readers.
func NewProvider(cfg Config) *Provider {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.TemplateID = strings.TrimSpace(cfg.TemplateID)
	cfg.TemplateStaticID = strings.TrimSpace(cfg.TemplateStaticID)
	cfg.TemplateTestID = strings.TrimSpace(cfg.TemplateTestID)
	cfg.TemplateGraphID = strings.TrimSpace(cfg.TemplateGraphID)
	cfg.EnvironmentID = strings.TrimSpace(cfg.EnvironmentID)

	var initErr error
	if cfg.APIKey != "" && !contracts.IsPrintableNonSpace(cfg.APIKey) {
		initErr = errors.New("security violation: SANDSCALE_API_KEY contains whitespace or control bytes")
	}

	baseURL, _, normErr := contracts.NormalizeControlBaseURL(
		cfg.BaseURL,
		defaultSandscaleBaseURL,
		"/api/v1/sandbox",
		"/api/v1",
	)
	if initErr == nil && normErr != nil {
		initErr = normErr
	}

	var httpClient *http.Client
	if initErr == nil {
		var hcErr error
		httpClient, hcErr = contracts.NewHardenedControlHTTPClientWithGuard(
			"sandscale",
			baseURL,
			cfg.HTTPClient,
			90*time.Second,
			validateSandscaleRequest,
		)
		if hcErr != nil {
			initErr = hcErr
		}
	}

	return &Provider{
		cfg:        cfg,
		baseURL:    baseURL,
		httpClient: httpClient,
		killSwitch: cfg.KillSwitch,
		initErr:    initErr,
	}
}

func (p *Provider) IsAvailable() bool {
	return p != nil && p.initErr == nil && p.cfg.APIKey != ""
}

func (p *Provider) ProviderName() string { return "sandscale" }

func (p *Provider) IsLoopbackReachable() bool { return false }

func (p *Provider) KillSwitch() contracts.KillSwitch {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.killSwitch
}

func (p *Provider) SetKillSwitch(ks contracts.KillSwitch) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.killSwitch = ks
	p.mu.Unlock()
}

func (p *Provider) headers() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + p.cfg.APIKey,
	}
}

// CreateSandboxWithRepo provisions a Firecracker microVM via POST /api/v1/sandbox/instances,
// enforces kill switches, hardened metadata (env/lease_id), in-VM pre-flight verification
// (with 1-retry + global_paused circuit breaking), and uploads OpaqueArchive via /project or clones in dev.
func (p *Provider) CreateSandboxWithRepo(ctx context.Context, params contracts.CreateSandboxParams) (contracts.SandboxInstance, error) {
	if p == nil {
		return nil, &contracts.SandboxProviderError{Provider: "sandscale", Kind: contracts.ErrKindUnavailable, Err: errors.New("sandscale provider is nil")}
	}
	if p.initErr != nil {
		return nil, contracts.ClassifyProviderError("sandscale", p.initErr)
	}
	if p.cfg.APIKey == "" {
		return nil, &contracts.SandboxProviderError{Provider: "sandscale", Kind: contracts.ErrKindAuth, Err: errors.New("SANDSCALE_API_KEY is not configured")}
	}
	if contracts.IsProductionLikeEnv() {
		if err := p.ValidateProductionConfig(); err != nil {
			return nil, &contracts.SandboxProviderError{Provider: "sandscale", Kind: contracts.ErrKindUnavailable, Err: err}
		}
	}

	hasOpaque := len(params.OpaqueArchive) > 0
	if contracts.IsProductionLikeEnv() && strings.TrimSpace(params.CloneURL) != "" && !hasOpaque {
		return nil, &contracts.SandboxProviderError{
			Provider: "sandscale",
			Kind:     contracts.ErrKindInvalidRequest,
			Err:      errors.New("security policy: direct in-sandbox git clone fallback is disabled in production/staging"),
		}
	}
	if hasOpaque {
		if len(params.OpaqueArchive) > contracts.MaxOpaqueArchiveBytes {
			return nil, &contracts.SandboxProviderError{
				Provider: "sandscale",
				Kind:     contracts.ErrKindInvalidRequest,
				Err:      fmt.Errorf("opaque archive exceeds %d byte cap", contracts.MaxOpaqueArchiveBytes),
			}
		}
	} else {
		if _, err := contracts.BuildClonePlan(defaultSandscaleRepoDir, params); err != nil {
			return nil, contracts.ClassifyProviderError("sandscale", err)
		}
	}

	offlineNetwork := hasOpaque || contracts.IsProductionLikeEnv() || strings.TrimSpace(params.CloneURL) == ""
	hardenedMeta, err := contracts.BuildHardenedMetadata(params.SandboxMetadata, p.cfg.Environment, offlineNetwork)
	if err != nil {
		return nil, contracts.ClassifyProviderError("sandscale", err)
	}
	sanitizedMeta := contracts.SanitizeSandboxMetadata(hardenedMeta, 32, 64, 512)

	selectedTemplate := contracts.SelectTemplateByTask(
		params.SandboxMetadata,
		p.cfg.TemplateID,
		p.cfg.TemplateStaticID,
		p.cfg.TemplateTestID,
		p.cfg.TemplateGraphID,
	)
	if selectedTemplate == "" {
		selectedTemplate = defaultSandscaleTemplateID
	}

	ks := p.KillSwitch()
	if err := contracts.CheckKillSwitch(ctx, "sandscale", ks, hardenedMeta); err != nil {
		return nil, err
	}

	hardeningOpts := p.resolveRuntimeHardening(selectedTemplate)

	// Path A (Offline / Enclave / Production): Boot with network=none, verify PreFlight + runtime BEFORE uploading code.
	if offlineNetwork {
		bootedInst, err := contracts.RunPreFlightWithRetry(
			ctx,
			"sandscale",
			ks,
			hardenedMeta,
			func(runCtx context.Context) (contracts.SandboxInstance, contracts.RunFunc, error) {
				inst, bootErr := p.bootSingleInstance(runCtx, params, selectedTemplate, true, sanitizedMeta)
				if bootErr != nil {
					return nil, nil, bootErr
				}
				return inst, inst.runIdempotentRaw, nil
			},
			hardeningOpts,
		)
		if err != nil {
			return nil, err
		}

		inst := bootedInst.(*Instance)
		cleanupOnFail := true
		defer func() {
			if cleanupOnFail {
				cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				_ = inst.Cleanup(cleanCtx)
				cancel()
			}
		}()

		if hasOpaque {
			if err := inst.uploadProjectArchive(ctx, params.OpaqueArchive); err != nil {
				return nil, err
			}
		}
		cleanupOnFail = false
		return inst, nil
	}

	// Path B (Non-Prod Dev Direct Clone): Check KillSwitch, boot, run dev clone, optionally verify runtime hardening.
	inst, err := p.bootSingleInstance(ctx, params, selectedTemplate, false, sanitizedMeta)
	if err != nil {
		return nil, err
	}
	cleanupOnFail := true
	defer func() {
		if cleanupOnFail {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = inst.Cleanup(cleanCtx)
			cancel()
		}
	}()

	if err := contracts.CloneIntoSandbox(ctx, "sandscale", inst.repoDir, params, inst.runRaw); err != nil {
		return nil, err
	}
	if hardeningOpts != nil {
		if hErr := contracts.VerifyRuntimeHardening(ctx, inst.runRaw, *hardeningOpts); hErr != nil {
			return nil, &contracts.SandboxProviderError{
				Provider: "sandscale",
				Kind:     contracts.ErrKindUnavailable,
				Err:      hErr,
			}
		}
	}
	cleanupOnFail = false
	return inst, nil
}

func (p *Provider) resolveRuntimeHardening(selectedTemplate string) *contracts.RuntimeHardeningOptions {
	if !p.cfg.RequireHardenedRuntime && !contracts.IsProductionLikeEnv() {
		return nil
	}
	return &contracts.RuntimeHardeningOptions{
		RequireNonRoot:  true,
		RequireNoSudo:   contracts.IsProductionLikeEnv() || p.cfg.RequireHardenedRuntime,
		RequireExecTmp:  true,
		RequireUlimitF:  true,
		RequireUnpacker: contracts.IsProductionLikeEnv() && !IsStockUnsafeTemplate(selectedTemplate),
	}
}

func (p *Provider) bootSingleInstance(
	ctx context.Context,
	params contracts.CreateSandboxParams,
	templateID string,
	offline bool,
	metadata map[string]string,
) (*Instance, error) {
	createBody := map[string]any{
		"name":        buildInstanceName(params.PRNumber),
		"ttl_seconds": p.resolveTTLSeconds(),
		"product":     "sandboxes",
		"metadata":    metadata,
		"labels":      metadata,
	}
	if strings.Contains(templateID, "@sha256:") {
		createBody["image"] = templateID
	} else {
		createBody["template_id"] = templateID
	}
	if offline {
		createBody["network"] = "none"
	} else if p.cfg.EnvironmentID != "" {
		createBody["environment_id"] = p.cfg.EnvironmentID
	}
	if p.cfg.CPUCount > 0 {
		createBody["cpu_count"] = p.cfg.CPUCount
	}
	if p.cfg.MemMB > 0 {
		createBody["mem_mb"] = p.cfg.MemMB
	}
	if p.cfg.DiskMB > 0 {
		createBody["disk_mb"] = p.cfg.DiskMB
	}

	var createResp struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	createURL := p.baseURL + "/api/v1/sandbox/instances"
	if _, _, err := contracts.DoJSON(ctx, p.httpClient, "sandscale", http.MethodPost, createURL, p.headers(), createBody, &createResp); err != nil {
		return nil, err
	}
	instanceID := strings.TrimSpace(createResp.ID)
	if instanceID == "" {
		return nil, contracts.ClassifyProviderError("sandscale", errors.New("sandscale create response missing instance id"))
	}

	if err := p.waitUntilRunning(ctx, instanceID, createResp.Status); err != nil {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_ = p.DestroyExternal(cleanCtx, instanceID)
		cancel()
		return nil, err
	}

	instUUID := uuid.New()
	if parsed, parseErr := uuid.Parse(instanceID); parseErr == nil && parsed != uuid.Nil {
		instUUID = parsed
	}

	return &Instance{
		id:         instUUID,
		externalID: instanceID,
		provider:   p,
		repoDir:    defaultSandscaleRepoDir,
		baseBranch: params.BaseBranch,
	}, nil
}

// ListRemoteSandboxes queries GET /api/v1/sandbox/instances paginated and filtered strictly by
// metadata.env (or labels.env) so background orphan reaping stays isolated per deployment environment.
func (p *Provider) ListRemoteSandboxes(ctx context.Context, envTag string) ([]contracts.RemoteSandboxSummary, error) {
	if !p.IsAvailable() {
		return nil, nil
	}
	cleanEnv := contracts.NormalizeEnvTag(envTag)
	if cleanEnv == "" {
		return nil, errors.New("sandscale ListRemoteSandboxes requires non-empty envTag")
	}

	var out []contracts.RemoteSandboxSummary
	cursor := ""
	seen := make(map[string]struct{})
	for page := 0; page < maxListPages; page++ {
		reqURL := fmt.Sprintf("%s/api/v1/sandbox/instances?limit=100", p.baseURL)
		if cursor != "" {
			reqURL += "&cursor=" + url.QueryEscape(cursor)
		}
		var pageResp struct {
			Data []struct {
				ID        string            `json:"id"`
				Status    string            `json:"status"`
				StartedAt string            `json:"started_at"`
				CreatedAt string            `json:"created_at"`
				Metadata  map[string]string `json:"metadata"`
				Labels    map[string]string `json:"labels"`
			} `json:"data"`
			NextCursor string `json:"next_cursor"`
			HasMore    bool   `json:"has_more"`
		}
		if _, _, err := contracts.DoJSON(ctx, p.httpClient, "sandscale", http.MethodGet, reqURL, p.headers(), nil, &pageResp); err != nil {
			return nil, err
		}
		for _, item := range pageResp.Data {
			id := strings.TrimSpace(item.ID)
			if id == "" {
				continue
			}
			meta := item.Metadata
			if len(meta) == 0 {
				meta = item.Labels
			}
			itemEnv := contracts.NormalizeEnvTag(meta["env"])
			if itemEnv != cleanEnv {
				continue
			}
			state := strings.ToLower(strings.TrimSpace(item.Status))
			switch state {
			case "terminated", "deleted", "failed", "error", "stopped":
				// Historical/ended instances stay visible in Sandscale GET /instances; skip during orphan reaping.
				continue
			case "suspended", "pausing":
				state = "paused"
			}
			started := item.StartedAt
			if started == "" {
				started = item.CreatedAt
			}
			out = append(out, contracts.RemoteSandboxSummary{
				ProviderName: "sandscale",
				ExternalID:   id,
				State:        state,
				StartedAt:    started,
				Metadata:     meta,
			})
		}
		nextCur := strings.TrimSpace(pageResp.NextCursor)
		if !pageResp.HasMore || nextCur == "" {
			break
		}
		if _, dup := seen[nextCur]; dup {
			break
		}
		seen[nextCur] = struct{}{}
		cursor = nextCur
	}
	return out, nil
}

func (p *Provider) waitUntilRunning(ctx context.Context, instanceID, initialStatus string) error {
	norm := strings.ToLower(strings.TrimSpace(initialStatus))
	if norm == "" || norm == "running" || norm == "ready" {
		return nil
	}
	statusURL := fmt.Sprintf("%s/api/v1/sandbox/instances/%s", p.baseURL, url.PathEscape(instanceID))
	for {
		switch norm {
		case "running", "ready":
			return nil
		case "failed", "error", "terminated", "stopped", "deleted":
			return &contracts.SandboxProviderError{
				Provider: "sandscale",
				Kind:     contracts.ErrKindUnavailable,
				Err:      fmt.Errorf("sandscale instance failed during boot (status=%s)", norm),
			}
		}
		select {
		case <-ctx.Done():
			return contracts.ClassifyProviderError("sandscale", ctx.Err())
		case <-time.After(defaultPollInterval):
		}

		var detail struct {
			Status       string `json:"status"`
			StatusReason string `json:"status_reason"`
		}
		if _, err := contracts.RetryIdempotent(ctx, 3, func() (int, error) {
			st, _, e := contracts.DoJSON(ctx, p.httpClient, "sandscale", http.MethodGet, statusURL, p.headers(), nil, &detail)
			return st, e
		}); err != nil {
			return err
		}
		norm = strings.ToLower(strings.TrimSpace(detail.Status))
		if norm == "failed" || norm == "error" || norm == "terminated" || norm == "stopped" || norm == "deleted" {
			reason := strings.TrimSpace(detail.StatusReason)
			if reason != "" {
				return &contracts.SandboxProviderError{
					Provider: "sandscale",
					Kind:     contracts.ErrKindUnavailable,
					Err:      fmt.Errorf("sandscale instance %s: %s", norm, reason),
				}
			}
		}
	}
}

// DestroyExternal terminates and removes a Sandscale instance by ID.
func (p *Provider) DestroyExternal(ctx context.Context, externalID string) error {
	id := strings.TrimSpace(externalID)
	if !p.IsAvailable() || id == "" {
		return nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}
	deleteURL := fmt.Sprintf("%s/api/v1/sandbox/instances/%s", p.baseURL, url.PathEscape(id))
	status, err := contracts.RetryIdempotent(ctx, 3, func() (int, error) {
		st, _, e := contracts.DoJSON(ctx, p.httpClient, "sandscale", http.MethodDelete, deleteURL, p.headers(), nil, nil)
		return st, e
	})
	if status == http.StatusNotFound || status == http.StatusGone {
		return nil
	}
	return err
}

// validateSandscaleRequest enforces strict method, path, query, and JSON body invariants on outbound API calls.
func validateSandscaleRequest(req *http.Request) error {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	p := req.URL.Path

	switch {
	case method == http.MethodPost && p == "/api/v1/sandbox/instances":
		if req.URL.RawQuery != "" {
			return errors.New("security violation: unexpected query string on POST /api/v1/sandbox/instances")
		}
		return inspectSandscaleCreateBody(req)

	case method == http.MethodGet && p == "/api/v1/sandbox/instances":
		return validateSandscaleListQuery(req.URL.RawQuery)
	}

	if m := instanceRoutePattern.FindStringSubmatch(p); len(m) == 3 {
		if !sandscaleIDPattern.MatchString(m[1]) {
			return fmt.Errorf("security violation: invalid sandscale instance ID %q", m[1])
		}
		sub := m[2]
		switch {
		case sub == "" && (method == http.MethodGet || method == http.MethodDelete) && req.URL.RawQuery == "":
			return nil
		case sub == "exec" && method == http.MethodPost && req.URL.RawQuery == "":
			return nil
		case sub == "project" && method == http.MethodPost:
			vals, err := url.ParseQuery(req.URL.RawQuery)
			if err != nil || strings.TrimSpace(vals.Get("dir")) == "" {
				return errors.New("security violation: POST .../project requires dir query parameter")
			}
			return nil
		case sub == "files" && (method == http.MethodPut || method == http.MethodGet):
			return nil
		}
	}

	return fmt.Errorf("security violation: %s %s blocked by sandscale HTTP policy guard", method, p)
}

func validateSandscaleListQuery(rawQuery string) error {
	if rawQuery == "" {
		return nil
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return fmt.Errorf("security violation: malformed list query: %v", err)
	}
	for k := range vals {
		switch k {
		case "limit", "cursor", "project_id", "status":
		default:
			return fmt.Errorf("security violation: unsupported list query key %q", k)
		}
	}
	return nil
}

func inspectSandscaleCreateBody(req *http.Request) error {
	if req.Body == nil {
		return errors.New("security violation: POST /instances requires JSON body")
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxPolicyBodyBytes+1))
	_ = req.Body.Close()
	if err != nil {
		return err
	}
	if len(raw) > maxPolicyBodyBytes {
		return errors.New("security violation: POST /instances body exceeds 1 MiB limit")
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	req.ContentLength = int64(len(raw))

	var body struct {
		TTLSeconds int               `json:"ttl_seconds"`
		Network    string            `json:"network"`
		Metadata   map[string]string `json:"metadata"`
		SecretRefs json.RawMessage   `json:"secret_refs"`
		VaultEnv   json.RawMessage   `json:"vault_env"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("security violation: invalid sandscale create JSON: %v", err)
	}
	if body.TTLSeconds < minSandscaleTTLSec || body.TTLSeconds > maxSandscaleTTLSec {
		return fmt.Errorf("security violation: ttl_seconds=%d outside [%d,%d]", body.TTLSeconds, minSandscaleTTLSec, maxSandscaleTTLSec)
	}
	if contracts.IsProductionLikeEnv() && !strings.EqualFold(strings.TrimSpace(body.Network), "none") {
		return errors.New("security violation: network must be 'none' in production/staging")
	}
	if len(body.SecretRefs) > 0 || len(body.VaultEnv) > 0 {
		return errors.New("security violation: platform secret_refs/vault_env forbidden on PR sandboxes")
	}
	if strings.TrimSpace(body.Metadata["env"]) == "" || strings.TrimSpace(body.Metadata["lease_id"]) == "" {
		return errors.New("security violation: metadata.env and metadata.lease_id are mandatory")
	}
	return nil
}

// Instance represents an active Sandscale Firecracker microVM.
type Instance struct {
	mu         sync.RWMutex
	id         uuid.UUID
	externalID string
	provider   *Provider
	repoDir    string
	baseBranch string
	destroyed  bool
}

func (i *Instance) GetID() uuid.UUID               { return i.id }
func (i *Instance) GetTier() contracts.SandboxTier { return contracts.TierMicroVM }
func (i *Instance) GetRepoDir() string             { return i.repoDir }
func (i *Instance) GetBaseBranch() string          { return i.baseBranch }
func (i *Instance) ProviderName() string           { return "sandscale" }
func (i *Instance) ExternalSandboxID() string      { return i.externalID }
func (i *Instance) RemoteCommands() contracts.RemoteCommands {
	return contracts.NewRemoteCommandAdapter(i.repoDir, i.runIdempotent, i.runRaw)
}

func (i *Instance) runIdempotent(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return contracts.RetryIdempotent(ctx, 3, func() (*contracts.SandboxRunResult, error) {
		return i.execShell(ctx, i.repoDir, command, envs, timeout)
	})
}

func (i *Instance) runIdempotentRaw(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return contracts.RetryIdempotent(ctx, 3, func() (*contracts.SandboxRunResult, error) {
		return i.execShell(ctx, "/workspace", command, envs, timeout)
	})
}

func (i *Instance) Run(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return i.execShell(ctx, i.repoDir, command, envs, timeout)
}

func (i *Instance) runRaw(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return i.execShell(ctx, "/workspace", command, envs, timeout)
}

func (i *Instance) execShell(ctx context.Context, workdir, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	i.mu.RLock()
	destroyed := i.destroyed
	i.mu.RUnlock()
	if destroyed {
		return nil, fmt.Errorf("sandscale sandbox %s already destroyed", i.externalID)
	}

	timeoutSec := int(timeout.Seconds())
	if timeoutSec <= 0 {
		timeoutSec = 60
	}

	execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second+15*time.Second)
	defer cancel()

	body := map[string]any{
		"command":     []string{"sh", "-c", command},
		"workdir":     workdir,
		"timeout_sec": timeoutSec,
		"wait":        true,
	}
	if safeEnvs := contracts.FilterEnv(envs); len(safeEnvs) > 0 {
		body["env"] = safeEnvs
	}

	var out struct {
		RunID      string `json:"run_id"`
		ExitCode   int    `json:"exit_code"`
		Stdout     string `json:"stdout"`
		Stderr     string `json:"stderr"`
		DurationMS int64  `json:"duration_ms"`
		OOMKilled  bool   `json:"oom_killed"`
		TimedOut   bool   `json:"timed_out"`
	}
	start := time.Now()
	execURL := fmt.Sprintf("%s/api/v1/sandbox/instances/%s/exec", i.provider.baseURL, url.PathEscape(i.externalID))
	if _, _, err := contracts.DoJSON(execCtx, i.provider.httpClient, "sandscale", http.MethodPost, execURL, i.provider.headers(), body, &out); err != nil {
		return nil, err
	}

	dur := time.Since(start)
	if out.DurationMS > 0 {
		dur = time.Duration(out.DurationMS) * time.Millisecond
	}
	stderr := out.Stderr
	exitCode := out.ExitCode
	if out.OOMKilled {
		if exitCode == 0 {
			exitCode = 137
		}
		if !strings.Contains(strings.ToLower(stderr), "oom") {
			if stderr != "" {
				stderr += "\n"
			}
			stderr += "process killed by sandbox OOM killer"
		}
	}
	return &contracts.SandboxRunResult{
		Stdout:   out.Stdout,
		Stderr:   stderr,
		ExitCode: exitCode,
		Duration: dur,
		TimedOut: out.TimedOut,
	}, nil
}

func (i *Instance) uploadProjectArchive(ctx context.Context, archive []byte) error {
	i.mu.RLock()
	destroyed := i.destroyed
	i.mu.RUnlock()
	if destroyed {
		return fmt.Errorf("sandscale sandbox %s already destroyed", i.externalID)
	}

	uploadCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	targetURL := fmt.Sprintf("%s/api/v1/sandbox/instances/%s/project?dir=%s",
		i.provider.baseURL, url.PathEscape(i.externalID), url.QueryEscape(i.repoDir))
	_, err := contracts.RetryIdempotent(uploadCtx, 3, func() (struct{}, error) {
		req, err := http.NewRequestWithContext(uploadCtx, http.MethodPost, targetURL, bytes.NewReader(archive))
		if err != nil {
			return struct{}{}, contracts.ClassifyProviderError("sandscale", err)
		}
		for k, v := range i.provider.headers() {
			req.Header.Set(k, v)
		}
		req.Header.Set("Content-Type", "application/gzip")

		resp, err := i.provider.httpClient.Do(req)
		if err != nil {
			return struct{}{}, contracts.ClassifyProviderError("sandscale", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			snippet := netguard.ReadErrorSnippet(resp.Body, 4096)
			return struct{}{}, contracts.ClassifyHTTPResponse("sandscale", resp.StatusCode, snippet)
		}
		return struct{}{}, nil
	})
	return err
}

func (i *Instance) WriteFile(relPath string, data []byte) error {
	i.mu.RLock()
	destroyed := i.destroyed
	i.mu.RUnlock()
	if destroyed {
		return fmt.Errorf("sandscale sandbox %s already destroyed", i.externalID)
	}

	cleanRel, err := contracts.CleanRelPath(relPath)
	if err != nil {
		return err
	}
	absPath, err := contracts.JoinRepoPath(i.repoDir, cleanRel)
	if err != nil {
		return err
	}

	writeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	targetURL := fmt.Sprintf("%s/api/v1/sandbox/instances/%s/files?path=%s&mode=0644",
		i.provider.baseURL, url.PathEscape(i.externalID), url.QueryEscape(absPath))
	body := map[string]any{
		"path":    absPath,
		"content": base64.StdEncoding.EncodeToString(data),
	}
	_, err = contracts.RetryIdempotent(writeCtx, 3, func() (int, error) {
		st, _, e := contracts.DoJSON(writeCtx, i.provider.httpClient, "sandscale", http.MethodPut, targetURL, i.provider.headers(), body, nil)
		return st, e
	})
	return err
}

func (i *Instance) ReadFile(relPath string) ([]byte, error) {
	i.mu.RLock()
	destroyed := i.destroyed
	i.mu.RUnlock()
	if destroyed {
		return nil, fmt.Errorf("sandscale sandbox %s already destroyed", i.externalID)
	}

	cleanRel, err := contracts.CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	absPath, err := contracts.JoinRepoPath(i.repoDir, cleanRel)
	if err != nil {
		return nil, err
	}

	readCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	targetURL := fmt.Sprintf("%s/api/v1/sandbox/instances/%s/files?path=%s&raw=true",
		i.provider.baseURL, url.PathEscape(i.externalID), url.QueryEscape(absPath))
	return contracts.RetryIdempotent(readCtx, 3, func() ([]byte, error) {
		req, err := http.NewRequestWithContext(readCtx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, contracts.ClassifyProviderError("sandscale", err)
		}
		for k, v := range i.provider.headers() {
			req.Header.Set(k, v)
		}

		resp, err := i.provider.httpClient.Do(req)
		if err != nil {
			return nil, contracts.ClassifyProviderError("sandscale", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			snippet := netguard.ReadErrorSnippet(resp.Body, 4096)
			return nil, contracts.ClassifyHTTPResponse("sandscale", resp.StatusCode, snippet)
		}

		raw, err := netguard.ReadBodyBounded(resp.Body, netguard.DefaultMaxResponseBytes)
		if err != nil {
			return nil, contracts.ClassifyProviderError("sandscale", err)
		}

		if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
			var pc struct {
				Type    string `json:"type"`
				Content string `json:"content"`
			}
			if jsonErr := json.Unmarshal(raw, &pc); jsonErr == nil && (pc.Type != "" || pc.Content != "") {
				if strings.EqualFold(pc.Type, "directory") {
					return nil, fmt.Errorf("sandscale ReadFile %q points to a directory", relPath)
				}
				if decoded, decErr := base64.StdEncoding.DecodeString(pc.Content); decErr == nil {
					return decoded, nil
				}
				return []byte(pc.Content), nil
			}
		}
		return raw, nil
	})
}

func (i *Instance) RunCommand(ctx context.Context, req contracts.CommandRequest) (*contracts.CommandResult, error) {
	return contracts.NewRemoteCommandAdapter(i.repoDir, i.Run, i.runRaw).RunCommand(ctx, req)
}

func (i *Instance) Cleanup(ctx context.Context) error {
	i.mu.Lock()
	if i.destroyed {
		i.mu.Unlock()
		return nil
	}
	i.destroyed = true
	extID := i.externalID
	i.mu.Unlock()

	return i.provider.DestroyExternal(ctx, extID)
}

func (i *Instance) Destroy(ctx context.Context) error { return i.Cleanup(ctx) }

func (p *Provider) resolveTTLSeconds() int {
	sec := int(p.cfg.DefaultTTL.Seconds())
	if sec <= 0 {
		sec = defaultSandscaleTTLSec
	}
	if sec < minSandscaleTTLSec {
		sec = minSandscaleTTLSec
	}
	if sec > maxSandscaleTTLSec {
		sec = maxSandscaleTTLSec
	}
	return sec
}

func buildInstanceName(prNumber int) string {
	suffix := uuid.NewString()[:8]
	if prNumber > 0 {
		return "scandrix-pr" + strconv.Itoa(prNumber) + "-" + suffix
	}
	return "scandrix-" + suffix
}

var _ contracts.ISandboxProvider = (*Provider)(nil)
var _ contracts.RemoteSandboxDestroyer = (*Provider)(nil)
var _ contracts.RemoteSandboxLister = (*Provider)(nil)
var _ contracts.TemplateCanaryProber = (*Provider)(nil)
var _ contracts.LoopbackSandboxProvider = (*Provider)(nil)
var _ contracts.SandboxInstance = (*Instance)(nil)
var _ contracts.RemoteSandboxIdentity = (*Instance)(nil)
