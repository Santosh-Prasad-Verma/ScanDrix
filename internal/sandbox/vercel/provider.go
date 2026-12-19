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
	defaultVercelBaseURL   = "https://api.vercel.com"
	defaultVercelRepoDir   = "/vercel/sandbox/repo"
	defaultVercelTTL       = 15 * time.Minute
	minVercelTimeoutMs     = 60 * 1000
	maxVercelTimeoutMs     = 15 * 60 * 1000
	maxVercelExecTimeoutMs = 10 * 60 * 1000
	defaultVercelVCPUs     = 2
	maxVercelVCPUs         = 8
	maxListPages           = 50
	maxPolicyBodyBytes     = 1 << 20
	opaqueArchiveName      = "scandrix-repo.tar.gz"
	opaqueArchiveRemoteTmp = "/tmp/" + opaqueArchiveName
)

var (
	vercelIDPattern            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	vercelSnapshotPattern      = regexp.MustCompile(`^snap_[A-Za-z0-9_-]{4,128}$`)
	sessionCmdPattern          = regexp.MustCompile(`^/v2/sandboxes/sessions/([^/]+)/cmd$`)
	sessionCmdDetailPattern    = regexp.MustCompile(`^/v2/sandboxes/sessions/([^/]+)/cmd/([^/]+)(?:/(logs))?$`)
	sessionActionPattern       = regexp.MustCompile(`^/v2/sandboxes/sessions/([^/]+)/(fs/write|fs/read|network-policy|stop)$`)
	namedSandboxDeletePattern  = regexp.MustCompile(`^/v2/sandboxes/([^/]+)$`)
	allowedVercelQueryParamMap = map[string]struct{}{
		"teamId":    {},
		"slug":      {},
		"projectId": {},
		"project":   {},
		"limit":     {},
		"until":     {},
		"since":     {},
		"status":    {},
		"wait":      {},
	}
	stockUnsafeRuntimes = map[string]struct{}{
		"node22":     {},
		"node20":     {},
		"python3.13": {},
		"python3.12": {},
		"base":       {},
		"default":    {},
		"universal":  {},
		"ci":         {},
	}
)

// Config holds settings for provisioning hardened Vercel Sandbox Firecracker microVMs.
type Config struct {
	Token                  string
	Enabled                bool
	AccountSlug            string
	ProjectID              string
	TeamID                 string
	BaseURL                string
	Environment            string
	SnapshotID             string
	SnapshotStaticID       string
	SnapshotTestID         string
	SnapshotGraphID        string
	VCPUs                  int
	DefaultTTL             time.Duration
	RequireHardenedRuntime bool
	KillSwitch             contracts.KillSwitch
	HTTPClient             *http.Client
}

// Provider implements contracts.ISandboxProvider, contracts.RemoteSandboxDestroyer,
// contracts.RemoteSandboxLister, and contracts.TemplateCanaryProber against Vercel Sandbox REST APIs.
type Provider struct {
	mu         sync.RWMutex
	cfg        Config
	baseURL    string
	httpClient *http.Client
	killSwitch contracts.KillSwitch
	initErr    error
}

// NewProvider initializes a hardened Vercel Sandbox provider with origin pinning,
// redirect blocking, URL hygiene, and strict method/path/body validation.
func NewProvider(cfg Config) *Provider {
	cfg.Token = strings.TrimSpace(cfg.Token)
	cfg.AccountSlug = strings.TrimSpace(cfg.AccountSlug)
	cfg.ProjectID = strings.TrimSpace(cfg.ProjectID)
	cfg.TeamID = strings.TrimSpace(cfg.TeamID)
	cfg.SnapshotID = strings.TrimSpace(cfg.SnapshotID)
	cfg.SnapshotStaticID = strings.TrimSpace(cfg.SnapshotStaticID)
	cfg.SnapshotTestID = strings.TrimSpace(cfg.SnapshotTestID)
	cfg.SnapshotGraphID = strings.TrimSpace(cfg.SnapshotGraphID)

	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = defaultVercelTTL
	}
	if cfg.VCPUs <= 0 {
		cfg.VCPUs = defaultVercelVCPUs
	}
	if cfg.VCPUs > maxVercelVCPUs {
		cfg.VCPUs = maxVercelVCPUs
	}

	var initErr error
	if cfg.Token != "" && !contracts.IsPrintableNonSpace(cfg.Token) {
		initErr = errors.New("security violation: VERCEL_TOKEN contains whitespace or control bytes")
	}
	baseURL, _, normErr := contracts.NormalizeControlBaseURL(cfg.BaseURL, defaultVercelBaseURL)
	if initErr == nil && normErr != nil {
		initErr = normErr
	}
	var httpClient *http.Client
	if initErr == nil {
		var hcErr error
		httpClient, hcErr = contracts.NewHardenedControlHTTPClientWithGuard(
			"vercel",
			baseURL,
			cfg.HTTPClient,
			90*time.Second,
			validateVercelRequest,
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
	return p != nil && p.initErr == nil && p.cfg.Enabled && p.cfg.Token != ""
}

func (p *Provider) ProviderName() string {
	return "vercel"
}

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

// IsStockUnsafeSnapshot reports whether id is empty, a stock Vercel runtime name,
// or not a valid custom snapshot ID (`snap_*`).
func IsStockUnsafeSnapshot(id string) bool {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "builtin:") || strings.HasPrefix(lower, "stock:") {
		return true
	}
	if _, bad := stockUnsafeRuntimes[lower]; bad {
		return true
	}
	return !vercelSnapshotPattern.MatchString(trimmed)
}

// ValidateProductionConfig verifies Vercel Sandbox is scoped to a team/project and backed
// strictly by custom hardened `snap_*` snapshots before running in production/staging.
func (p *Provider) ValidateProductionConfig() error {
	if !p.IsAvailable() {
		if p != nil && p.initErr != nil {
			return p.initErr
		}
		return errors.New("VERCEL_TOKEN and VERCEL_SANDBOX_ENABLED=true are required")
	}
	if p.cfg.ProjectID == "" {
		return errors.New("production Vercel Sandbox requires VERCEL_PROJECT_ID")
	}
	if p.cfg.TeamID == "" && p.cfg.AccountSlug == "" {
		return errors.New("production Vercel Sandbox requires VERCEL_TEAM_ID or VERCEL_ACCOUNT_SLUG")
	}
	hasDefault := p.cfg.SnapshotID != ""
	hasSplit := p.cfg.SnapshotStaticID != "" && p.cfg.SnapshotTestID != ""
	if !hasDefault && !hasSplit {
		return errors.New("production Vercel Sandbox requires custom hardened VERCEL_SANDBOX_SNAPSHOT_ID or both VERCEL_SANDBOX_SNAPSHOT_STATIC_ID and VERCEL_SANDBOX_SNAPSHOT_TEST_ID")
	}
	for _, pair := range []struct {
		name string
		val  string
	}{
		{"VERCEL_SANDBOX_SNAPSHOT_ID", p.cfg.SnapshotID},
		{"VERCEL_SANDBOX_SNAPSHOT_STATIC_ID", p.cfg.SnapshotStaticID},
		{"VERCEL_SANDBOX_SNAPSHOT_TEST_ID", p.cfg.SnapshotTestID},
		{"VERCEL_SANDBOX_SNAPSHOT_GRAPH_ID", p.cfg.SnapshotGraphID},
	} {
		v := strings.TrimSpace(pair.val)
		if v == "" {
			continue
		}
		if IsStockUnsafeSnapshot(v) {
			return fmt.Errorf("security violation: %s=%q must be a custom hardened snap_* snapshot ID", pair.name, v)
		}
	}
	return nil
}

// DistinctTemplates returns de-duplicated configured Vercel snapshot IDs.
func (p *Provider) DistinctTemplates() []string {
	if p == nil {
		return nil
	}
	candidates := []string{
		p.cfg.SnapshotStaticID,
		p.cfg.SnapshotTestID,
		p.cfg.SnapshotID,
		p.cfg.SnapshotGraphID,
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

// ProbeTemplates boots each configured Vercel snapshot offline (deny-all, persistent=false),
// checks pre-flight egress blocking (and optional runtime hardening), emits telemetry, and deletes every sandbox.
func (p *Provider) ProbeTemplates(ctx context.Context, checkHardening bool) error {
	if !p.IsAvailable() {
		return errors.New("vercel sandbox provider is not available (set VERCEL_TOKEN and VERCEL_SANDBOX_ENABLED=true)")
	}
	snapshots := p.DistinctTemplates()
	if len(snapshots) == 0 {
		if checkHardening || contracts.IsProductionLikeEnv() {
			return errors.New("no Vercel Sandbox snap_* snapshot IDs configured")
		}
		snapshots = []string{""}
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

	for _, snapID := range snapshots {
		label := snapID
		if label == "" {
			label = "stock-runtime"
		}
		meta, err := contracts.BuildHardenedMetadata(map[string]string{
			"stage":    "canary",
			"lease_id": "canary-" + uuid.NewString(),
		}, p.cfg.Environment, true)
		if err != nil {
			telemetry.GetMetrics().RecordSandboxCanaryProbe("vercel:"+label, "meta_error", err.Error())
			return fmt.Errorf("vercel snapshot %s metadata invalid: %w", label, err)
		}
		inst, bootErr := p.bootSingleSandbox(ctx, contracts.CreateSandboxParams{}, snapID, map[string]any{"mode": "deny-all"}, meta)
		if bootErr != nil {
			telemetry.GetMetrics().RecordSandboxCanaryProbe("vercel:"+label, "create_error", bootErr.Error())
			return fmt.Errorf("vercel snapshot %s boot failed: %w", label, bootErr)
		}
		if pfErr := contracts.VerifyPreFlightAndHardening(ctx, "vercel", ks, inst, inst.runIdempotentRaw, hardening); pfErr != nil {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			_ = inst.Cleanup(cleanCtx)
			cancel()
			status := "preflight_failed"
			if errors.Is(pfErr, contracts.ErrRuntimeHardeningFailed) {
				status = "hardening_failed"
			}
			telemetry.GetMetrics().RecordSandboxCanaryProbe("vercel:"+label, status, pfErr.Error())
			return fmt.Errorf("vercel snapshot %s failed probe: %w", label, pfErr)
		}
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		_ = inst.Cleanup(cleanCtx)
		cancel()
		telemetry.GetMetrics().RecordSandboxCanaryProbe("vercel:"+label, "pass", "")
	}
	return nil
}

// DestroyExternal stops a running session ID or deletes a named scandrix-* sandbox cleanly.
func (p *Provider) DestroyExternal(ctx context.Context, externalID string) error {
	id := strings.TrimSpace(externalID)
	if id == "" || p == nil || p.cfg.Token == "" {
		return nil
	}
	if !vercelIDPattern.MatchString(id) {
		return fmt.Errorf("vercel security violation: invalid external sandbox id %q", id)
	}
	if strings.HasPrefix(id, "scandrix-") {
		return p.deleteNamedSandbox(ctx, id)
	}
	return p.KillSession(ctx, id)
}

// ListRemoteSandboxes lists active/paused Vercel sandboxes scoped to envTag via tags.env
// (ignoring stopped non-persistent or deleted sandboxes).
func (p *Provider) ListRemoteSandboxes(ctx context.Context, envTag string) ([]contracts.RemoteSandboxSummary, error) {
	if !p.IsAvailable() {
		return nil, errors.New("vercel sandbox provider is not available")
	}
	wantEnv := contracts.NormalizeEnvTag(envTag)
	var out []contracts.RemoteSandboxSummary
	var untilCursor string
	seenCursors := make(map[string]struct{})

	for page := 0; page < maxListPages; page++ {
		u, err := url.Parse(p.baseURL + "/v2/sandboxes")
		if err != nil {
			return nil, err
		}
		q := u.Query()
		if p.cfg.TeamID != "" {
			q.Set("teamId", p.cfg.TeamID)
		} else if p.cfg.AccountSlug != "" {
			q.Set("slug", p.cfg.AccountSlug)
		}
		if p.cfg.ProjectID != "" {
			q.Set("project", p.cfg.ProjectID)
		}
		q.Set("limit", "50")
		if untilCursor != "" {
			q.Set("until", untilCursor)
		}
		u.RawQuery = q.Encode()

		var resp struct {
			Sandboxes []struct {
				Name             string            `json:"name"`
				Status           string            `json:"status"`
				CurrentSessionID string            `json:"currentSessionId"`
				Persistent       bool              `json:"persistent"`
				CreatedAt        int64             `json:"createdAt"`
				Tags             map[string]string `json:"tags"`
			} `json:"sandboxes"`
			Pagination struct {
				Next any `json:"next"`
			} `json:"pagination"`
		}
		if _, err := contracts.RetryIdempotent(ctx, 3, func() (int, error) {
			st, _, e := contracts.DoJSON(ctx, p.httpClient, "vercel", http.MethodGet, u.String(), p.headers(), nil, &resp)
			return st, e
		}); err != nil {
			return nil, err
		}

		for _, sbx := range resp.Sandboxes {
			name := strings.TrimSpace(sbx.Name)
			if name == "" {
				continue
			}
			rawStatus := strings.ToLower(strings.TrimSpace(sbx.Status))
			if rawStatus == "deleted" || (rawStatus == "stopped" && !sbx.Persistent) {
				continue
			}
			recEnv := contracts.NormalizeEnvTag(sbx.Tags["env"])
			if wantEnv != "" && recEnv != wantEnv {
				continue
			}
			state := "running"
			switch rawStatus {
			case "paused", "snapshotting", "stopping", "stopped":
				state = "paused"
			}
			meta := make(map[string]string, len(sbx.Tags)+1)
			for k, v := range sbx.Tags {
				meta[k] = v
			}
			if sbx.CurrentSessionID != "" {
				meta["session_id"] = sbx.CurrentSessionID
			}
			started := ""
			if sbx.CreatedAt > 0 {
				started = time.UnixMilli(sbx.CreatedAt).UTC().Format(time.RFC3339)
			}
			out = append(out, contracts.RemoteSandboxSummary{
				ProviderName: "vercel",
				ExternalID:   name,
				State:        state,
				StartedAt:    started,
				Metadata:     meta,
			})
		}

		nextStr := formatCursor(resp.Pagination.Next)
		if nextStr == "" {
			break
		}
		if _, dup := seenCursors[nextStr]; dup {
			break
		}
		seenCursors[nextStr] = struct{}{}
		untilCursor = nextStr
	}
	return out, nil
}

func formatCursor(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case float64:
		if t <= 0 {
			return ""
		}
		return strconv.FormatInt(int64(t), 10)
	case int64:
		if t <= 0 {
			return ""
		}
		return strconv.FormatInt(t, 10)
	default:
		return ""
	}
}

func (p *Provider) headers() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + p.cfg.Token,
	}
}

func (p *Provider) withScopeQuery(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	if p.cfg.TeamID != "" {
		q.Set("teamId", p.cfg.TeamID)
	} else if p.cfg.AccountSlug != "" {
		q.Set("slug", p.cfg.AccountSlug)
	}
	if p.cfg.ProjectID != "" {
		q.Set("projectId", p.cfg.ProjectID)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (p *Provider) CreateSandboxWithRepo(ctx context.Context, params contracts.CreateSandboxParams) (contracts.SandboxInstance, error) {
	if !p.IsAvailable() {
		err := errors.New("Vercel Sandbox is not enabled or VERCEL_TOKEN is not configured")
		if p != nil && p.initErr != nil {
			err = p.initErr
		}
		return nil, &contracts.SandboxProviderError{
			Provider: "vercel",
			Kind:     contracts.ErrKindUnavailable,
			Err:      err,
		}
	}
	if contracts.IsProductionLikeEnv() {
		if err := p.ValidateProductionConfig(); err != nil {
			return nil, &contracts.SandboxProviderError{
				Provider: "vercel",
				Kind:     contracts.ErrKindUnavailable,
				Err:      err,
			}
		}
	}

	hasOpaque := len(params.OpaqueArchive) > 0
	if contracts.IsProductionLikeEnv() && strings.TrimSpace(params.CloneURL) != "" && !hasOpaque {
		return nil, &contracts.SandboxProviderError{
			Provider: "vercel",
			Kind:     contracts.ErrKindInvalidRequest,
			Err:      errors.New("security policy: direct in-sandbox git clone fallback is disabled in production/staging"),
		}
	}
	if hasOpaque {
		if len(params.OpaqueArchive) > contracts.MaxOpaqueArchiveBytes {
			return nil, &contracts.SandboxProviderError{
				Provider: "vercel",
				Kind:     contracts.ErrKindInvalidRequest,
				Err:      fmt.Errorf("opaque archive exceeds %d byte cap", contracts.MaxOpaqueArchiveBytes),
			}
		}
	} else {
		if _, err := contracts.BuildClonePlan(defaultVercelRepoDir, params); err != nil {
			return nil, contracts.ClassifyProviderError("vercel", err)
		}
	}

	initialPolicy, needsPostCloneLockdown := resolveNetworkPolicy(params, hasOpaque)
	hardenedMeta, err := contracts.BuildHardenedMetadata(params.SandboxMetadata, p.cfg.Environment, !needsPostCloneLockdown)
	if err != nil {
		return nil, contracts.ClassifyProviderError("vercel", err)
	}
	selectedSnapshot := contracts.SelectTemplateByTask(
		params.SandboxMetadata,
		p.cfg.SnapshotID,
		p.cfg.SnapshotStaticID,
		p.cfg.SnapshotTestID,
		p.cfg.SnapshotGraphID,
	)

	ks := p.KillSwitch()
	if err := contracts.CheckKillSwitch(ctx, "vercel", ks, hardenedMeta); err != nil {
		return nil, err
	}

	hardeningOpts := p.resolveRuntimeHardening(selectedSnapshot)

	// Path A (Production / Enclave / No-Clone): Boot offline deny-all, verify PreFlight + hardening BEFORE uploading code.
	if !needsPostCloneLockdown {
		bootedInst, err := contracts.RunPreFlightWithRetry(
			ctx,
			"vercel",
			ks,
			hardenedMeta,
			func(runCtx context.Context) (contracts.SandboxInstance, contracts.RunFunc, error) {
				inst, bootErr := p.bootSingleSandbox(runCtx, params, selectedSnapshot, initialPolicy, hardenedMeta)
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
				cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				_ = inst.Cleanup(cleanCtx)
				cancel()
			}
		}()

		if hasOpaque {
			if err := inst.uploadAndUnpackOpaque(ctx, params.OpaqueArchive); err != nil {
				return nil, err
			}
		} else if strings.TrimSpace(params.CloneURL) != "" {
			if err := contracts.CloneIntoSandbox(ctx, "vercel", inst.repoDir, params, inst.runRaw); err != nil {
				return nil, err
			}
		}
		cleanupOnFail = false
		return inst, nil
	}

	// Path B (Non-Prod Dev Direct Clone): Allow single clone host during clone, lock down to deny-all,
	// and verify PreFlight + runtime hardening immediately after lockdown.
	for attempt := 0; attempt < 2; attempt++ {
		if err := contracts.CheckKillSwitch(ctx, "vercel", ks, hardenedMeta); err != nil {
			return nil, err
		}

		inst, err := p.bootSingleSandbox(ctx, params, selectedSnapshot, initialPolicy, hardenedMeta)
		if err != nil {
			return nil, err
		}

		cleanupOnFail := true
		cleanInst := func() {
			if cleanupOnFail {
				cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				_ = inst.Cleanup(cleanCtx)
				cancel()
			}
		}

		if err := contracts.CloneIntoSandbox(ctx, "vercel", inst.repoDir, params, inst.runRaw); err != nil {
			cleanInst()
			return nil, err
		}
		if err := p.lockDownSessionNetwork(ctx, inst.sessionID); err != nil {
			cleanInst()
			return nil, contracts.ClassifyProviderError("vercel", fmt.Errorf("post-clone network lockdown failed: %w", err))
		}
		if pfErr := contracts.VerifyPreFlightAndHardening(ctx, "vercel", ks, inst, inst.runIdempotentRaw, hardeningOpts); pfErr != nil {
			cleanInst()
			if attempt == 1 {
				return nil, pfErr
			}
			if ks != nil {
				if paused, _, _ := ks.IsGlobalPaused(ctx); paused {
					return nil, pfErr
				}
			}
			continue
		}
		cleanupOnFail = false
		return inst, nil
	}
	return nil, contracts.ClassifyProviderError("vercel", contracts.ErrPreFlightInfraFailure)
}

func (p *Provider) resolveRuntimeHardening(selectedSnapshot string) *contracts.RuntimeHardeningOptions {
	if !p.cfg.RequireHardenedRuntime && !contracts.IsProductionLikeEnv() {
		return nil
	}
	return &contracts.RuntimeHardeningOptions{
		RequireNonRoot:  true,
		RequireNoSudo:   true,
		RequireExecTmp:  true,
		RequireUlimitF:  true,
		RequireUnpacker: contracts.IsProductionLikeEnv() && !IsStockUnsafeSnapshot(selectedSnapshot),
	}
}

func (p *Provider) resolveTimeoutMs() int {
	ms := int(p.cfg.DefaultTTL.Milliseconds())
	if ms <= 0 {
		ms = int(defaultVercelTTL.Milliseconds())
	}
	if ms < minVercelTimeoutMs {
		ms = minVercelTimeoutMs
	}
	if ms > maxVercelTimeoutMs {
		ms = maxVercelTimeoutMs
	}
	return ms
}

func (p *Provider) bootSingleSandbox(
	ctx context.Context,
	params contracts.CreateSandboxParams,
	snapshotID string,
	networkPolicy map[string]any,
	hardenedMeta map[string]string,
) (*Instance, error) {
	envTag := contracts.NormalizeEnvTag(hardenedMeta["env"])
	if envTag == "" {
		envTag = "development"
	}
	sbxName := buildSandboxName(envTag, params.PRNumber)

	createBody := map[string]any{
		"name":          sbxName,
		"persistent":    false,
		"timeout":       p.resolveTimeoutMs(),
		"resources":     map[string]any{"vcpus": p.cfg.VCPUs},
		"ports":         []int{},
		"networkPolicy": networkPolicy,
		"tags":          buildVercelTags(hardenedMeta),
	}
	if p.cfg.ProjectID != "" {
		createBody["projectId"] = p.cfg.ProjectID
	}
	if strings.TrimSpace(snapshotID) != "" {
		createBody["source"] = map[string]any{
			"type":       "snapshot",
			"snapshotId": strings.TrimSpace(snapshotID),
		}
	}

	var createResp struct {
		Session struct {
			ID     string `json:"id"`
			Cwd    string `json:"cwd"`
			Status string `json:"status"`
		} `json:"session"`
		Sandbox struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"sandbox"`
	}

	createURL := p.withScopeQuery(p.baseURL + "/v3/sandboxes")
	if _, _, err := contracts.DoJSON(ctx, p.httpClient, "vercel", http.MethodPost, createURL, p.headers(), createBody, &createResp); err != nil {
		return nil, err
	}

	sessionID := strings.TrimSpace(createResp.Session.ID)
	if sessionID == "" {
		return nil, contracts.ClassifyProviderError("vercel", errors.New("missing session.id in Vercel sandbox create response"))
	}
	resolvedName := strings.TrimSpace(createResp.Sandbox.Name)
	if resolvedName == "" {
		resolvedName = sbxName
	}

	cwd := strings.TrimRight(strings.TrimSpace(createResp.Session.Cwd), "/")
	if cwd == "" {
		cwd = "/vercel/sandbox"
	}
	repoDir := cwd + "/repo"

	sbxUUID, err := uuid.Parse(sessionID)
	if err != nil || sbxUUID == uuid.Nil {
		sbxUUID = uuid.New()
	}

	return &Instance{
		id:          sbxUUID,
		sessionID:   sessionID,
		sandboxID:   createResp.Sandbox.ID,
		sandboxName: resolvedName,
		provider:    p,
		repoDir:     repoDir,
		baseCwd:     cwd,
		baseBranch:  params.BaseBranch,
	}, nil
}

func (p *Provider) lockDownSessionNetwork(ctx context.Context, sessionID string) error {
	targetURL := p.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/network-policy", p.baseURL, url.PathEscape(sessionID)))
	_, _, err := contracts.DoJSON(ctx, p.httpClient, "vercel", http.MethodPost, targetURL, p.headers(), map[string]any{
		"mode": "deny-all",
	}, nil)
	return err
}

// KillSession terminates an existing Vercel Sandbox session by session ID.
func (p *Provider) KillSession(ctx context.Context, sessionID string) error {
	if p == nil || p.cfg.Token == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	stopURL := p.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/stop", p.baseURL, url.PathEscape(strings.TrimSpace(sessionID))))
	_, err := contracts.RetryIdempotent(ctx, 3, func() (int, error) {
		st, _, e := contracts.DoJSON(ctx, p.httpClient, "vercel", http.MethodPost, stopURL, p.headers(), map[string]any{}, nil)
		if e != nil {
			var perr *contracts.SandboxProviderError
			if errors.As(e, &perr) && (perr.StatusCode == http.StatusNotFound || perr.StatusCode == http.StatusGone) {
				return st, nil
			}
		}
		return st, e
	})
	return err
}

func (p *Provider) deleteNamedSandbox(ctx context.Context, sandboxName string) error {
	if p == nil || p.cfg.Token == "" || strings.TrimSpace(sandboxName) == "" {
		return nil
	}
	delURL := p.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/%s", p.baseURL, url.PathEscape(strings.TrimSpace(sandboxName))))
	_, err := contracts.RetryIdempotent(ctx, 3, func() (int, error) {
		st, _, e := contracts.DoJSON(ctx, p.httpClient, "vercel", http.MethodDelete, delURL, p.headers(), nil, nil)
		if e != nil {
			var perr *contracts.SandboxProviderError
			if errors.As(e, &perr) && (perr.StatusCode == http.StatusNotFound || perr.StatusCode == http.StatusGone) {
				return st, nil
			}
		}
		return st, e
	})
	return err
}

// Instance represents an active Vercel Sandbox session implementing contracts.SandboxInstance.
type Instance struct {
	mu          sync.RWMutex
	id          uuid.UUID
	sessionID   string
	sandboxID   string
	sandboxName string
	provider    *Provider
	repoDir     string
	baseCwd     string
	baseBranch  string
	destroyed   bool
}

func (s *Instance) GetID() uuid.UUID               { return s.id }
func (s *Instance) ProviderName() string           { return "vercel" }
func (s *Instance) ExternalSandboxID() string      { return s.sessionID }
func (s *Instance) GetTier() contracts.SandboxTier { return contracts.TierMicroVM }
func (s *Instance) GetRepoDir() string             { return s.repoDir }
func (s *Instance) GetBaseBranch() string          { return s.baseBranch }
func (s *Instance) RemoteCommands() contracts.RemoteCommands {
	return contracts.NewRemoteCommandAdapter(s.repoDir, s.Run, s.runIdempotent)
}

func (s *Instance) WriteFile(relPath string, data []byte) error {
	cleanRel, err := contracts.CleanRelPath(relPath)
	if err != nil {
		return err
	}
	s.mu.RLock()
	destroyed := s.destroyed
	s.mu.RUnlock()
	if destroyed {
		return fmt.Errorf("vercel sandbox %s already destroyed", s.sessionID)
	}
	return s.uploadSingleTarEntry(context.Background(), s.repoDir, cleanRel, 0o644, data)
}

func (s *Instance) uploadSingleTarEntry(ctx context.Context, cwd, name string, mode int64, data []byte) error {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	hdr := &tar.Header{
		Name: name,
		Mode: mode,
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

	writeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	targetURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/fs/write", s.provider.baseURL, url.PathEscape(s.sessionID)))
	payload := buf.Bytes()
	_, err := contracts.RetryIdempotent(writeCtx, 3, func() (int, error) {
		req, reqErr := http.NewRequestWithContext(writeCtx, http.MethodPost, targetURL, bytes.NewReader(payload))
		if reqErr != nil {
			return 0, contracts.ClassifyProviderError("vercel", reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+s.provider.cfg.Token)
		req.Header.Set("Content-Type", "application/gzip")
		req.Header.Set("x-cwd", cwd)

		resp, doErr := s.provider.httpClient.Do(req)
		if doErr != nil {
			return 0, contracts.ClassifyProviderError("vercel", doErr)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw := netguard.ReadErrorSnippet(resp.Body, 4096)
			return resp.StatusCode, contracts.ClassifyHTTPResponse("vercel", resp.StatusCode, raw)
		}
		return resp.StatusCode, nil
	})
	return err
}

// uploadAndUnpackOpaque wraps the hostile archive inside a clean single-file outer tar.gz
// uploaded to /tmp, then unpacks strictly inside the isolated VM via scandrix-unpack or safe Python tarfile.
func (s *Instance) uploadAndUnpackOpaque(ctx context.Context, archive []byte) error {
	if err := s.uploadSingleTarEntry(ctx, "/tmp", opaqueArchiveName, 0o600, archive); err != nil {
		return err
	}
	qRepo := contracts.ShSingleQuote(s.repoDir)
	qTmp := contracts.ShSingleQuote(opaqueArchiveRemoteTmp)
	pyScript := `import os, sys, tarfile
dest = os.path.realpath(sys.argv[1])
tf = tarfile.open(sys.argv[2], "r:gz")
members = tf.getmembers()
if len(members) > 50000 or sum(m.size for m in members) > 268435456:
    sys.exit(2)
for m in members:
    norm = m.name.replace("\\", "/")
    if m.issym() or m.islnk() or m.isdev() or os.path.isabs(norm) or ".." in norm.split("/"):
        sys.exit(3)
    target = os.path.realpath(os.path.join(dest, norm))
    if target != dest and not target.startswith(dest + os.sep):
        sys.exit(3)
    m.name = norm
    m.mode = m.mode & 0o777
tf.extractall(dest, members=members)`
	unpackCmd := fmt.Sprintf(
		"trap 'rm -f %s' EXIT && mkdir -p %s && "+
			"if command -v scandrix-unpack >/dev/null 2>&1; then scandrix-unpack -dest %s < %s; "+
			"elif command -v python3 >/dev/null 2>&1; then python3 -c %s %s %s; "+
			"else echo 'no safe unpacker available (scandrix-unpack or python3 required)' >&2; exit 127; fi",
		qTmp, qRepo, qRepo, qTmp, contracts.ShSingleQuote(pyScript), qRepo, qTmp,
	)
	res, err := s.runRaw(ctx, unpackCmd, nil, 90*time.Second)
	if err != nil {
		return contracts.ClassifyProviderError("vercel", fmt.Errorf("opaque archive extract failed: %w", err))
	}
	if res == nil || res.ExitCode != 0 {
		code := -1
		stderr := ""
		if res != nil {
			code = res.ExitCode
			stderr = strings.TrimSpace(res.Stderr)
		}
		return &contracts.SandboxProviderError{
			Provider: "vercel",
			Kind:     contracts.ErrKindInvalidRequest,
			Err:      fmt.Errorf("opaque archive extraction rejected (exit %d): %s", code, stderr),
		}
	}
	return nil
}

func (s *Instance) ReadFile(relPath string) ([]byte, error) {
	cleanRel, err := contracts.CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	destroyed := s.destroyed
	s.mu.RUnlock()
	if destroyed {
		return nil, fmt.Errorf("vercel sandbox %s already destroyed", s.sessionID)
	}

	readCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	readURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/fs/read", s.provider.baseURL, url.PathEscape(s.sessionID)))
	return contracts.RetryIdempotent(readCtx, 3, func() ([]byte, error) {
		_, raw, readErr := contracts.DoJSON(readCtx, s.provider.httpClient, "vercel", http.MethodPost, readURL, s.provider.headers(), map[string]any{
			"path": cleanRel,
			"cwd":  s.repoDir,
		}, nil)
		return raw, readErr
	})
}

func (s *Instance) Run(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return s.execInDir(ctx, s.repoDir, command, envs, timeout)
}

func (s *Instance) runIdempotent(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return contracts.RetryIdempotent(ctx, 3, func() (*contracts.SandboxRunResult, error) {
		return s.execInDir(ctx, s.repoDir, command, envs, timeout)
	})
}

func (s *Instance) runRaw(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return s.execInDir(ctx, s.baseCwd, command, envs, timeout)
}

func (s *Instance) runIdempotentRaw(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return contracts.RetryIdempotent(ctx, 3, func() (*contracts.SandboxRunResult, error) {
		return s.execInDir(ctx, s.baseCwd, command, envs, timeout)
	})
}

func (s *Instance) execInDir(ctx context.Context, cwd, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	s.mu.RLock()
	destroyed := s.destroyed
	s.mu.RUnlock()
	if destroyed {
		return nil, fmt.Errorf("vercel sandbox %s already destroyed", s.sessionID)
	}

	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	timeoutMs := int(timeout.Milliseconds())
	if timeoutMs > maxVercelExecTimeoutMs {
		timeoutMs = maxVercelExecTimeoutMs
	}
	start := time.Now()
	filtered := contracts.FilterEnv(envs)

	cmdURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/cmd", s.provider.baseURL, url.PathEscape(s.sessionID)))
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
		"timeout": timeoutMs,
	}
	if len(filtered) > 0 {
		body["env"] = filtered
	}
	if _, _, err := contracts.DoJSON(ctx, s.provider.httpClient, "vercel", http.MethodPost, cmdURL, s.provider.headers(), body, &startResp); err != nil {
		return nil, err
	}
	if startResp.Command.ID == "" {
		return nil, contracts.ClassifyProviderError("vercel", errors.New("missing command.id from Vercel sandbox cmd response"))
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout+15*time.Second)
	defer cancel()

	var exitCode int
	if startResp.Command.ExitCode != nil {
		exitCode = *startResp.Command.ExitCode
	} else {
		waitURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/cmd/%s?wait=true",
			s.provider.baseURL, url.PathEscape(s.sessionID), url.PathEscape(startResp.Command.ID)))
		for {
			var finResp struct {
				Command struct {
					ExitCode *int `json:"exitCode"`
				} `json:"command"`
			}
			if _, err := contracts.RetryIdempotent(waitCtx, 3, func() (int, error) {
				st, _, e := contracts.DoJSON(waitCtx, s.provider.httpClient, "vercel", http.MethodGet, waitURL, s.provider.headers(), nil, &finResp)
				return st, e
			}); err != nil {
				return nil, err
			}
			if finResp.Command.ExitCode != nil {
				exitCode = *finResp.Command.ExitCode
				break
			}
			select {
			case <-waitCtx.Done():
				return &contracts.SandboxRunResult{
					ExitCode: -1,
					TimedOut: true,
					Duration: time.Since(start),
				}, contracts.ClassifyProviderError("vercel", waitCtx.Err())
			case <-time.After(150 * time.Millisecond):
			}
		}
	}

	logsURL := s.provider.withScopeQuery(fmt.Sprintf("%s/v2/sandboxes/sessions/%s/cmd/%s/logs",
		s.provider.baseURL, url.PathEscape(s.sessionID), url.PathEscape(startResp.Command.ID)))
	rawLogs, logErr := contracts.RetryIdempotent(waitCtx, 3, func() ([]byte, error) {
		_, b, e := contracts.DoJSON(waitCtx, s.provider.httpClient, "vercel", http.MethodGet, logsURL, s.provider.headers(), nil, nil)
		return b, e
	})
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
					if str, ok := entry.Data.(string); ok {
						stdoutBuf.WriteString(str)
					}
				case "stderr":
					if str, ok := entry.Data.(string); ok {
						stderrBuf.WriteString(str)
					}
				}
			}
		}
	}

	return &contracts.SandboxRunResult{
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
		ExitCode: exitCode,
		Duration: time.Since(start),
	}, nil
}

func (s *Instance) RunCommand(ctx context.Context, req contracts.CommandRequest) (*contracts.CommandResult, error) {
	return contracts.NewRemoteCommandAdapter(s.repoDir, s.Run, s.runIdempotent).RunCommand(ctx, req)
}

func (s *Instance) Cleanup(ctx context.Context) error {
	s.mu.Lock()
	if s.destroyed {
		s.mu.Unlock()
		return nil
	}
	s.destroyed = true
	sessionID := s.sessionID
	sbxName := s.sandboxName
	s.mu.Unlock()

	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
	}
	_ = path.Clean(s.repoDir)
	stopErr := s.provider.KillSession(ctx, sessionID)
	var delErr error
	if sbxName != "" {
		delErr = s.provider.deleteNamedSandbox(ctx, sbxName)
	}
	if stopErr != nil {
		return stopErr
	}
	return delErr
}

func (s *Instance) Destroy(ctx context.Context) error {
	return s.Cleanup(ctx)
}

func resolveNetworkPolicy(params contracts.CreateSandboxParams, hasOpaque bool) (map[string]any, bool) {
	strict := map[string]any{"mode": "deny-all"}
	if !contracts.IsProductionLikeEnv() && !hasOpaque && strings.TrimSpace(params.CloneURL) != "" {
		if host := contracts.ExtractCloneHostname(params.CloneURL); host != "" {
			return map[string]any{
				"mode":           "custom",
				"allowedDomains": []string{host},
				"allowedCIDRs":   []string{},
				"deniedCIDRs":    []string{},
			}, true
		}
	}
	return strict, false
}

func buildVercelTags(meta map[string]string) map[string]string {
	// Vercel enforces a maximum of 5 tags per sandbox; reserve priority slots for env/lease_id/egress_policy.
	out := make(map[string]string, 5)
	priority := []string{"env", "lease_id", "egress_policy", "stage", "task_type", "workspace_id"}
	sanitized := contracts.SanitizeSandboxMetadata(meta, 16, 64, 128)
	for _, k := range priority {
		if len(out) >= 5 {
			break
		}
		if v := strings.TrimSpace(sanitized[k]); v != "" {
			out[k] = v
		}
	}
	for k, v := range sanitized {
		if len(out) >= 5 {
			break
		}
		if _, exists := out[k]; exists || strings.TrimSpace(v) == "" {
			continue
		}
		out[k] = v
	}
	return out
}

func buildSandboxName(envTag string, prNumber int) string {
	cleanEnv := contracts.NormalizeEnvTag(envTag)
	if cleanEnv == "" {
		cleanEnv = "dev"
	}
	suffix := uuid.NewString()[:8]
	if prNumber > 0 {
		return fmt.Sprintf("scandrix-%s-pr%d-%s", cleanEnv, prNumber, suffix)
	}
	return fmt.Sprintf("scandrix-%s-%s", cleanEnv, suffix)
}

func validateVercelRequest(req *http.Request) error {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	p := req.URL.Path

	if q := req.URL.RawQuery; q != "" {
		vals, err := url.ParseQuery(q)
		if err != nil {
			return fmt.Errorf("vercel security violation: malformed query string")
		}
		for k, vs := range vals {
			if len(vs) != 1 {
				return fmt.Errorf("vercel security violation: repeated query parameter %q forbidden", k)
			}
			if _, ok := allowedVercelQueryParamMap[k]; !ok {
				return fmt.Errorf("vercel security violation: query parameter %q forbidden on %s %s", k, method, p)
			}
		}
	}

	switch {
	case method == http.MethodPost && p == "/v3/sandboxes":
		return validateCreateBody(req)
	case method == http.MethodGet && p == "/v2/sandboxes":
		return nil
	case method == http.MethodDelete && namedSandboxDeletePattern.MatchString(p):
		m := namedSandboxDeletePattern.FindStringSubmatch(p)
		if !vercelIDPattern.MatchString(m[1]) {
			return fmt.Errorf("vercel security violation: invalid sandbox name %q", m[1])
		}
		return nil
	case method == http.MethodPost && sessionCmdPattern.MatchString(p):
		m := sessionCmdPattern.FindStringSubmatch(p)
		if !vercelIDPattern.MatchString(m[1]) {
			return fmt.Errorf("vercel security violation: invalid session id %q", m[1])
		}
		return nil
	case method == http.MethodGet && sessionCmdDetailPattern.MatchString(p):
		m := sessionCmdDetailPattern.FindStringSubmatch(p)
		if !vercelIDPattern.MatchString(m[1]) || !vercelIDPattern.MatchString(m[2]) {
			return fmt.Errorf("vercel security violation: invalid session or command id")
		}
		return nil
	case sessionActionPattern.MatchString(p) && method == http.MethodPost:
		m := sessionActionPattern.FindStringSubmatch(p)
		if !vercelIDPattern.MatchString(m[1]) {
			return fmt.Errorf("vercel security violation: invalid session id %q", m[1])
		}
		if m[2] == "network-policy" {
			return validateLockdownPolicyBody(req)
		}
		return nil
	default:
		return fmt.Errorf("vercel security violation: %s %s blocked by allowlist", method, p)
	}
}

func validateCreateBody(req *http.Request) error {
	raw, err := readAndRestoreBody(req)
	if err != nil {
		return err
	}
	var body struct {
		Persistent    *bool             `json:"persistent"`
		Timeout       int               `json:"timeout"`
		Ports         []int             `json:"ports"`
		Env           any               `json:"env"`
		Secrets       any               `json:"secrets"`
		Tags          map[string]string `json:"tags"`
		NetworkPolicy *struct {
			Mode           string   `json:"mode"`
			AllowedDomains []string `json:"allowedDomains"`
			AllowedCIDRs   []string `json:"allowedCIDRs"`
		} `json:"networkPolicy"`
		Source *struct {
			Type       string `json:"type"`
			SnapshotID string `json:"snapshotId"`
		} `json:"source"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("vercel security violation: invalid create JSON: %w", err)
	}
	if body.Env != nil || body.Secrets != nil {
		return errors.New("vercel security violation: env/secrets injection on sandbox create is forbidden")
	}
	if body.Persistent == nil || *body.Persistent {
		return errors.New("vercel security violation: persistent must be explicitly false")
	}
	if body.Timeout < minVercelTimeoutMs || body.Timeout > maxVercelTimeoutMs {
		return fmt.Errorf("vercel security violation: timeout %dms outside [%d, %d]", body.Timeout, minVercelTimeoutMs, maxVercelTimeoutMs)
	}
	if len(body.Ports) > 0 {
		return errors.New("vercel security violation: exposed inbound ports are forbidden on PR sandboxes")
	}
	if body.NetworkPolicy == nil {
		return errors.New("vercel security violation: networkPolicy is required")
	}
	switch strings.ToLower(strings.TrimSpace(body.NetworkPolicy.Mode)) {
	case "deny-all":
		if len(body.NetworkPolicy.AllowedDomains) > 0 || len(body.NetworkPolicy.AllowedCIDRs) > 0 {
			return errors.New("vercel security violation: deny-all policy must not carry allowlists")
		}
	case "custom":
		if contracts.IsProductionLikeEnv() {
			return errors.New("vercel security violation: custom networkPolicy forbidden in production/staging (deny-all required)")
		}
		if len(body.NetworkPolicy.AllowedCIDRs) > 0 || len(body.NetworkPolicy.AllowedDomains) != 1 {
			return errors.New("vercel security violation: dev custom networkPolicy allows exactly 1 clone domain and zero CIDRs")
		}
	default:
		return fmt.Errorf("vercel security violation: networkPolicy.mode=%q forbidden", body.NetworkPolicy.Mode)
	}
	if len(body.Tags) == 0 || strings.TrimSpace(body.Tags["env"]) == "" || strings.TrimSpace(body.Tags["lease_id"]) == "" {
		return errors.New("vercel security violation: tags.env and tags.lease_id are required")
	}
	if len(body.Tags) > 5 {
		return errors.New("vercel security violation: tags must not exceed Vercel's 5-tag cap")
	}
	if body.Source != nil {
		if body.Source.Type != "snapshot" || IsStockUnsafeSnapshot(body.Source.SnapshotID) {
			return errors.New("vercel security violation: source must reference a valid snap_* snapshot")
		}
	}
	return nil
}

func validateLockdownPolicyBody(req *http.Request) error {
	raw, err := readAndRestoreBody(req)
	if err != nil {
		return err
	}
	var body struct {
		Mode           string   `json:"mode"`
		AllowedDomains []string `json:"allowedDomains"`
		AllowedCIDRs   []string `json:"allowedCIDRs"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("vercel security violation: invalid network-policy JSON: %w", err)
	}
	if strings.ToLower(strings.TrimSpace(body.Mode)) != "deny-all" || len(body.AllowedDomains) > 0 || len(body.AllowedCIDRs) > 0 {
		return errors.New("vercel security violation: network-policy updates may only lock down to mode=deny-all")
	}
	return nil
}

func readAndRestoreBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, errors.New("vercel security violation: request body is required")
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxPolicyBodyBytes+1))
	_ = req.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("vercel security violation: reading request body: %w", err)
	}
	if len(raw) > maxPolicyBodyBytes {
		return nil, errors.New("vercel security violation: request body exceeds 1 MiB guard limit")
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	req.ContentLength = int64(len(raw))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
	return raw, nil
}

var _ contracts.ISandboxProvider = (*Provider)(nil)
var _ contracts.RemoteSandboxDestroyer = (*Provider)(nil)
var _ contracts.RemoteSandboxLister = (*Provider)(nil)
var _ contracts.TemplateCanaryProber = (*Provider)(nil)
var _ contracts.LoopbackSandboxProvider = (*Provider)(nil)
var _ contracts.SandboxInstance = (*Instance)(nil)
var _ contracts.RemoteSandboxIdentity = (*Instance)(nil)
