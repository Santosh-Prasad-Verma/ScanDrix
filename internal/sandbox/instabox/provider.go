package instabox

import (
	"bytes"
	"context"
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
	defaultInstaboxBaseURL = "https://api.instabox.sh"
	defaultInstaboxRepoDir = "/data/home/repo"
	defaultInstaboxTTLSec  = 15 * 60
	maxInstaboxTTLSec      = 24 * 60 * 60
	minInstaboxTTLSec      = 60
	maxInstaboxExecSec     = 600
	defaultPollInterval    = 250 * time.Millisecond
	opaqueArchiveRemoteTmp = "/tmp/scandrix-repo.tar.gz"
	maxListPages           = 50
	maxPolicyBodyBytes     = 1 << 20
)

var (
	instaboxIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	execPathPattern   = regexp.MustCompile(`^/v1/machines/([^/]+)/(exec|files|files/content)$`)
)

// Config configures the InstaBox Firecracker microVM provider (Tier 4 fallback).
type Config struct {
	BaseURL                string
	APIKey                 string
	Environment            string
	TemplateID             string
	TemplateStaticID       string
	TemplateTestID         string
	TemplateGraphID        string
	GuestUser              string
	VCPUs                  int
	MemMiB                 int
	DeleteAfterSec         int
	DefaultTTL             time.Duration
	RequireHardenedRuntime bool
	KillSwitch             contracts.KillSwitch
	HTTPClient             *http.Client
}

// Provider implements contracts.ISandboxProvider, contracts.RemoteSandboxDestroyer,
// and contracts.RemoteSandboxLister against the InstaBox REST API (https://api.instabox.sh/v1).
type Provider struct {
	mu         sync.RWMutex
	cfg        Config
	baseURL    string
	httpClient *http.Client
	killSwitch contracts.KillSwitch
	initErr    error
}

// NewProvider initializes a hardened InstaBox provider with method/path/body guards,
// origin pinning, redirect blocking, and bounded HTTP response readers.
func NewProvider(cfg Config) *Provider {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.TemplateID = strings.TrimSpace(cfg.TemplateID)
	cfg.TemplateStaticID = strings.TrimSpace(cfg.TemplateStaticID)
	cfg.TemplateTestID = strings.TrimSpace(cfg.TemplateTestID)
	cfg.TemplateGraphID = strings.TrimSpace(cfg.TemplateGraphID)
	cfg.GuestUser = strings.TrimSpace(cfg.GuestUser)

	var initErr error
	if cfg.APIKey != "" && !contracts.IsPrintableNonSpace(cfg.APIKey) {
		initErr = errors.New("security violation: INSTABOX_API_KEY contains whitespace or control bytes")
	}

	baseURL, _, normErr := contracts.NormalizeControlBaseURL(cfg.BaseURL, defaultInstaboxBaseURL, "/v1")
	if initErr == nil && normErr != nil {
		initErr = normErr
	}

	var httpClient *http.Client
	if initErr == nil {
		var hcErr error
		httpClient, hcErr = contracts.NewHardenedControlHTTPClientWithGuard(
			"instabox",
			baseURL,
			cfg.HTTPClient,
			90*time.Second,
			validateInstaboxRequest,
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

func (p *Provider) ProviderName() string { return "instabox" }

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

type networkPolicyPayload struct {
	Outbound     string   `json:"outbound"`
	AllowDomains []string `json:"allowDomains"`
	AllowCidrs   []string `json:"allowCidrs"`
}

type apiError struct {
	Code              string `json:"code"`
	Reason            string `json:"reason"`
	Message           string `json:"message"`
	OperationID       string `json:"operationId"`
	RetryAfterSeconds int    `json:"retryAfterSeconds"`
	Retryable         bool   `json:"retryable"`
}

type runtimeStatus struct {
	Ready           bool `json:"ready"`
	HostUnreachable bool `json:"hostUnreachable"`
}

type machinePayload struct {
	ID            string                `json:"id"`
	Name          string                `json:"name"`
	State         string                `json:"state"`
	CreatedAt     string                `json:"createdAt"`
	GuestUser     string                `json:"guestUser"`
	CooldownUntil *string               `json:"cooldownUntil"`
	Metadata      map[string]string     `json:"metadata"`
	Runtime       runtimeStatus         `json:"runtime"`
	LastError     *apiError             `json:"lastError"`
	NetworkPolicy *networkPolicyPayload `json:"networkPolicy,omitempty"`
}

type operationPayload struct {
	ID        string          `json:"id"`
	MachineID string          `json:"machineId"`
	State     string          `json:"state"`
	Phase     string          `json:"phase"`
	Error     *apiError       `json:"error"`
	Machine   *machinePayload `json:"machine"`
}

var stockUnsafeTemplates = map[string]struct{}{
	"agent-browser": {},
	"android":       {},
	"omarchy":       {},
	"ci":            {},
	"base":          {},
	"dev":           {},
	"universal":     {},
	"default":       {},
}

// IsStockUnsafeTemplate reports whether tmpl is empty or a known stock InstaBox template
// (which typically ships sudo or lacks scandrix-unpack/offline rules).
func IsStockUnsafeTemplate(tmpl string) bool {
	lower := strings.ToLower(strings.TrimSpace(tmpl))
	if lower == "" {
		return true
	}
	if strings.HasPrefix(lower, "stock:") || strings.HasPrefix(lower, "builtin:") {
		return true
	}
	_, bad := stockUnsafeTemplates[lower]
	return bad
}

// ValidateProductionConfig verifies InstaBox is configured with non-stock custom hardened
// templates and a non-root guest user before running in production/staging.
func (p *Provider) ValidateProductionConfig() error {
	if !p.IsAvailable() {
		if p != nil && p.initErr != nil {
			return p.initErr
		}
		return errors.New("INSTABOX_API_KEY is not configured")
	}
	if strings.EqualFold(strings.TrimSpace(p.cfg.GuestUser), "root") {
		return errors.New("security violation: INSTABOX_GUEST_USER cannot be root in production/staging")
	}
	hasDefault := strings.TrimSpace(p.cfg.TemplateID) != ""
	hasSplit := strings.TrimSpace(p.cfg.TemplateStaticID) != "" && strings.TrimSpace(p.cfg.TemplateTestID) != ""
	if !hasDefault && !hasSplit {
		return errors.New("production InstaBox fallback requires custom hardened INSTABOX_TEMPLATE_ID or both INSTABOX_TEMPLATE_STATIC_ID and INSTABOX_TEMPLATE_TEST_ID")
	}
	for _, pair := range []struct {
		name string
		val  string
	}{
		{"INSTABOX_TEMPLATE_ID", p.cfg.TemplateID},
		{"INSTABOX_TEMPLATE_STATIC_ID", p.cfg.TemplateStaticID},
		{"INSTABOX_TEMPLATE_TEST_ID", p.cfg.TemplateTestID},
		{"INSTABOX_TEMPLATE_GRAPH_ID", p.cfg.TemplateGraphID},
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

// DistinctTemplates returns de-duplicated configured InstaBox template identifiers.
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

// ProbeTemplates sequentially boots each configured InstaBox template offline, verifies
// pre-flight egress blocking (and optional runtime hardening), emits telemetry, and deletes every VM.
func (p *Provider) ProbeTemplates(ctx context.Context, checkHardening bool) error {
	if !p.IsAvailable() {
		return errors.New("instabox provider is not available (set INSTABOX_API_KEY)")
	}
	templates := p.DistinctTemplates()
	if len(templates) == 0 {
		return errors.New("no InstaBox template IDs configured")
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

	strictPolicy := networkPolicyPayload{
		Outbound:     "restricted",
		AllowDomains: []string{},
		AllowCidrs:   []string{},
	}
	ks := p.KillSwitch()

	for _, tmpl := range templates {
		meta, err := contracts.BuildHardenedMetadata(map[string]string{
			"stage":    "canary",
			"lease_id": "canary-" + uuid.NewString(),
		}, p.cfg.Environment, true)
		if err != nil {
			telemetry.GetMetrics().RecordSandboxCanaryProbe("instabox:"+tmpl, "meta_error", err.Error())
			return fmt.Errorf("instabox template %s metadata invalid: %w", tmpl, err)
		}
		sanitized := contracts.SanitizeSandboxMetadata(meta, 32, 64, 512)
		inst, bootErr := p.bootSingleMachine(ctx, contracts.CreateSandboxParams{}, tmpl, strictPolicy, sanitized)
		if bootErr != nil {
			telemetry.GetMetrics().RecordSandboxCanaryProbe("instabox:"+tmpl, "create_error", bootErr.Error())
			return fmt.Errorf("instabox template %s boot failed: %w", tmpl, bootErr)
		}
		if pfErr := contracts.VerifyPreFlightAndHardening(ctx, "instabox", ks, inst, inst.runIdempotentRaw, hardening); pfErr != nil {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			_ = inst.Cleanup(cleanCtx)
			cancel()
			status := "preflight_failed"
			if errors.Is(pfErr, contracts.ErrRuntimeHardeningFailed) {
				status = "hardening_failed"
			}
			telemetry.GetMetrics().RecordSandboxCanaryProbe("instabox:"+tmpl, status, pfErr.Error())
			return fmt.Errorf("instabox template %s failed probe: %w", tmpl, pfErr)
		}
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		_ = inst.Cleanup(cleanCtx)
		cancel()
		telemetry.GetMetrics().RecordSandboxCanaryProbe("instabox:"+tmpl, "pass", "")
	}
	return nil
}

// CreateSandboxWithRepo provisions a hardened InstaBox Firecracker microVM, enforces kill switches,
// restricted outbound networking, hardened metadata (env/lease_id), in-VM pre-flight verification
// (with 1-retry + global_paused circuit breaking), and safe repo extraction.
func (p *Provider) CreateSandboxWithRepo(ctx context.Context, params contracts.CreateSandboxParams) (contracts.SandboxInstance, error) {
	if p == nil {
		return nil, &contracts.SandboxProviderError{Provider: "instabox", Kind: contracts.ErrKindUnavailable, Err: errors.New("instabox provider is nil")}
	}
	if p.initErr != nil {
		return nil, contracts.ClassifyProviderError("instabox", p.initErr)
	}
	if p.cfg.APIKey == "" {
		return nil, &contracts.SandboxProviderError{Provider: "instabox", Kind: contracts.ErrKindAuth, Err: errors.New("INSTABOX_API_KEY is not configured")}
	}
	if contracts.IsProductionLikeEnv() {
		if err := p.ValidateProductionConfig(); err != nil {
			return nil, &contracts.SandboxProviderError{Provider: "instabox", Kind: contracts.ErrKindUnavailable, Err: err}
		}
	}

	hasOpaque := len(params.OpaqueArchive) > 0
	if contracts.IsProductionLikeEnv() && strings.TrimSpace(params.CloneURL) != "" && !hasOpaque {
		return nil, &contracts.SandboxProviderError{
			Provider: "instabox",
			Kind:     contracts.ErrKindInvalidRequest,
			Err:      errors.New("security policy: direct in-sandbox git clone fallback is disabled in production/staging"),
		}
	}
	if hasOpaque {
		if len(params.OpaqueArchive) > contracts.MaxOpaqueArchiveBytes {
			return nil, &contracts.SandboxProviderError{
				Provider: "instabox",
				Kind:     contracts.ErrKindInvalidRequest,
				Err:      fmt.Errorf("opaque archive exceeds %d byte cap", contracts.MaxOpaqueArchiveBytes),
			}
		}
	} else {
		if _, err := contracts.BuildClonePlan(defaultInstaboxRepoDir, params); err != nil {
			return nil, contracts.ClassifyProviderError("instabox", err)
		}
	}

	initialPolicy, needsPostCloneLockdown := resolveNetworkPolicy(params, hasOpaque)
	hardenedMeta, err := contracts.BuildHardenedMetadata(params.SandboxMetadata, p.cfg.Environment, !needsPostCloneLockdown)
	if err != nil {
		return nil, contracts.ClassifyProviderError("instabox", err)
	}
	sanitizedMeta := contracts.SanitizeSandboxMetadata(hardenedMeta, 32, 64, 512)
	selectedTemplate := contracts.SelectTemplateByTask(
		params.SandboxMetadata,
		p.cfg.TemplateID,
		p.cfg.TemplateStaticID,
		p.cfg.TemplateTestID,
		p.cfg.TemplateGraphID,
	)

	ks := p.KillSwitch()
	if err := contracts.CheckKillSwitch(ctx, "instabox", ks, hardenedMeta); err != nil {
		return nil, err
	}

	hardeningOpts := p.resolveRuntimeHardening(selectedTemplate)

	// Path A (Production / Enclave / No-Clone): Boot offline, verify PreFlight + runtime BEFORE any archive upload.
	if !needsPostCloneLockdown {
		bootedInst, err := contracts.RunPreFlightWithRetry(
			ctx,
			"instabox",
			ks,
			hardenedMeta,
			func(runCtx context.Context) (contracts.SandboxInstance, contracts.RunFunc, error) {
				inst, bootErr := p.bootSingleMachine(runCtx, params, selectedTemplate, initialPolicy, sanitizedMeta)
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
			if err := inst.uploadAndUnpackOpaque(ctx, params.OpaqueArchive); err != nil {
				return nil, err
			}
		} else if strings.TrimSpace(params.CloneURL) != "" {
			if err := contracts.CloneIntoSandbox(ctx, "instabox", inst.repoDir, params, inst.runRaw); err != nil {
				return nil, err
			}
		}
		cleanupOnFail = false
		return inst, nil
	}

	// Path B (Non-Prod Dev Direct Clone): Allow only single clone host during clone, lock down via PATCH,
	// and verify PreFlight + runtime hardening immediately after lockdown before executing untrusted PR code.
	for attempt := 0; attempt < 2; attempt++ {
		if err := contracts.CheckKillSwitch(ctx, "instabox", ks, hardenedMeta); err != nil {
			return nil, err
		}

		inst, err := p.bootSingleMachine(ctx, params, selectedTemplate, initialPolicy, sanitizedMeta)
		if err != nil {
			return nil, err
		}

		cleanupOnFail := true
		cleanInst := func() {
			if cleanupOnFail {
				cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				_ = inst.Cleanup(cleanCtx)
				cancel()
			}
		}

		if err := contracts.CloneIntoSandbox(ctx, "instabox", inst.repoDir, params, inst.runRaw); err != nil {
			cleanInst()
			return nil, err
		}
		if err := p.lockDownMachineNetwork(ctx, inst.externalID); err != nil {
			cleanInst()
			return nil, contracts.ClassifyProviderError("instabox", fmt.Errorf("post-clone network lockdown failed: %w", err))
		}
		if pfErr := contracts.VerifyPreFlightAndHardening(ctx, "instabox", ks, inst, inst.runIdempotentRaw, hardeningOpts); pfErr != nil {
			cleanInst()
			if attempt == 1 {
				return nil, pfErr
			}
			if paused, _, _ := isGlobalPausedSafe(ctx, ks); paused {
				return nil, pfErr
			}
			continue
		}

		cleanupOnFail = false
		return inst, nil
	}
	return nil, contracts.ClassifyProviderError("instabox", contracts.ErrPreFlightInfraFailure)
}

func isGlobalPausedSafe(ctx context.Context, ks contracts.KillSwitch) (bool, string, error) {
	if ks == nil {
		return false, "", nil
	}
	return ks.IsGlobalPaused(ctx)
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
		RequireUnpacker: contracts.IsProductionLikeEnv() && selectedTemplate != "",
	}
}

func (p *Provider) bootSingleMachine(
	ctx context.Context,
	params contracts.CreateSandboxParams,
	templateID string,
	policy networkPolicyPayload,
	metadata map[string]string,
) (*Instance, error) {
	createBody := map[string]any{
		"name":               buildMachineName(params.PRNumber),
		"deleteAfterSeconds": p.resolveDeleteAfterSeconds(),
		"networkPolicy":      policy,
		"metadata":           metadata,
	}
	if templateID != "" {
		createBody["templateId"] = templateID
	}
	if p.cfg.GuestUser != "" {
		createBody["guestUser"] = p.cfg.GuestUser
	}
	if p.cfg.VCPUs > 0 {
		createBody["vcpus"] = p.cfg.VCPUs
	}
	if p.cfg.MemMiB > 0 {
		createBody["memMiB"] = p.cfg.MemMiB
	}

	headers := p.headers()
	headers["Idempotency-Key"] = uuid.NewString()

	var rawResp map[string]json.RawMessage
	if _, err := contracts.RetryIdempotent(ctx, 3, func() (int, error) {
		status, _, err := contracts.DoJSON(ctx, p.httpClient, "instabox", http.MethodPost, p.baseURL+"/v1/machines", headers, createBody, &rawResp)
		return status, err
	}); err != nil {
		return nil, err
	}

	machine, err := p.waitUntilReady(ctx, rawResp)
	if err != nil {
		if machine != nil && machine.ID != "" {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = p.DestroyExternal(cleanCtx, machine.ID)
			cancel()
		}
		return nil, err
	}

	instID := uuid.New()
	if parsed, parseErr := uuid.Parse(machine.ID); parseErr == nil && parsed != uuid.Nil {
		instID = parsed
	}

	return &Instance{
		id:         instID,
		externalID: machine.ID,
		provider:   p,
		repoDir:    defaultInstaboxRepoDir,
		baseBranch: params.BaseBranch,
	}, nil
}

// ListRemoteSandboxes queries GET /v1/machines filtered by metadata.env so the background reaper
// sweeps paused/suspended and untracked running sandboxes strictly isolated by environment.
func (p *Provider) ListRemoteSandboxes(ctx context.Context, envTag string) ([]contracts.RemoteSandboxSummary, error) {
	if !p.IsAvailable() {
		return nil, nil
	}
	cleanEnv := contracts.NormalizeEnvTag(envTag)
	if cleanEnv == "" {
		return nil, errors.New("instabox ListRemoteSandboxes requires non-empty envTag")
	}

	var out []contracts.RemoteSandboxSummary
	cursor := ""
	seen := make(map[string]struct{})
	for page := 0; page < maxListPages; page++ {
		reqURL := fmt.Sprintf("%s/v1/machines?limit=100&metadata=%s",
			p.baseURL, url.QueryEscape("env:"+cleanEnv))
		if cursor != "" {
			reqURL += "&cursor=" + url.QueryEscape(cursor)
		}
		var pageResp struct {
			Machines   []machinePayload `json:"machines"`
			NextCursor *string          `json:"nextCursor"`
		}
		if _, _, err := contracts.DoJSON(ctx, p.httpClient, "instabox", http.MethodGet, reqURL, p.headers(), nil, &pageResp); err != nil {
			return nil, err
		}
		for _, m := range pageResp.Machines {
			id := strings.TrimSpace(m.ID)
			if id == "" {
				continue
			}
			state := strings.ToLower(strings.TrimSpace(m.State))
			switch state {
			case "deleted", "deleting":
				continue
			case "suspended", "suspending", "stopped":
				state = "paused"
			}
			out = append(out, contracts.RemoteSandboxSummary{
				ProviderName: "instabox",
				ExternalID:   id,
				State:        state,
				StartedAt:    m.CreatedAt,
				Metadata:     m.Metadata,
			})
		}
		if pageResp.NextCursor == nil || strings.TrimSpace(*pageResp.NextCursor) == "" {
			break
		}
		cursor = strings.TrimSpace(*pageResp.NextCursor)
		if _, dup := seen[cursor]; dup {
			break
		}
		seen[cursor] = struct{}{}
	}
	return out, nil
}

func (p *Provider) waitUntilReady(ctx context.Context, rawResp map[string]json.RawMessage) (*machinePayload, error) {
	if _, hasMachineID := rawResp["machineId"]; hasMachineID || hasJSONField(rawResp, "state") && !hasJSONField(rawResp, "runtime") {
		rawBytes, _ := json.Marshal(rawResp)
		var op operationPayload
		if err := json.Unmarshal(rawBytes, &op); err == nil && (op.ID != "" || op.MachineID != "") {
			mID := op.MachineID
			if mID == "" && op.Machine != nil {
				mID = op.Machine.ID
			}
			finalOp, err := p.pollOperation(ctx, op)
			if err != nil {
				return &machinePayload{ID: mID}, err
			}
			if finalOp.MachineID != "" {
				mID = finalOp.MachineID
			}
			if finalOp.Machine != nil && finalOp.Machine.ID != "" {
				mID = finalOp.Machine.ID
				if finalOp.Machine.Runtime.Ready && strings.EqualFold(finalOp.Machine.State, "running") {
					return finalOp.Machine, nil
				}
			}
			if mID == "" {
				return nil, contracts.ClassifyProviderError("instabox", errors.New("instabox operation succeeded without machineId"))
			}
			return p.pollMachineReady(ctx, mID)
		}
	}

	rawBytes, _ := json.Marshal(rawResp)
	var m machinePayload
	if err := json.Unmarshal(rawBytes, &m); err != nil || strings.TrimSpace(m.ID) == "" {
		return nil, contracts.ClassifyProviderError("instabox", errors.New("instabox response missing machine id"))
	}
	if m.Runtime.Ready && strings.EqualFold(m.State, "running") {
		return &m, nil
	}
	return p.pollMachineReady(ctx, m.ID)
}

func (p *Provider) pollOperation(ctx context.Context, op operationPayload) (*operationPayload, error) {
	cur := op
	for {
		switch strings.ToLower(strings.TrimSpace(cur.State)) {
		case "succeeded":
			return &cur, nil
		case "failed":
			return &cur, classifyOperationError(cur.Error)
		}
		if cur.ID == "" {
			break
		}
		if err := ctx.Err(); err != nil {
			return &cur, contracts.ClassifyProviderError("instabox", err)
		}

		waitSec := 25
		if dl, ok := ctx.Deadline(); ok {
			rem := int(time.Until(dl).Seconds())
			if rem < 1 {
				waitSec = 1
			} else if rem < waitSec {
				waitSec = rem
			}
		}
		opURL := fmt.Sprintf("%s/v1/operations/%s?wait=%ds", p.baseURL, url.PathEscape(cur.ID), waitSec)
		var next operationPayload
		if _, err := contracts.RetryIdempotent(ctx, 3, func() (int, error) {
			status, _, err := contracts.DoJSON(ctx, p.httpClient, "instabox", http.MethodGet, opURL, p.headers(), nil, &next)
			return status, err
		}); err != nil {
			return &cur, err
		}
		cur = next
		if cur.State == "queued" || cur.State == "running" {
			select {
			case <-ctx.Done():
				return &cur, contracts.ClassifyProviderError("instabox", ctx.Err())
			case <-time.After(defaultPollInterval):
			}
		}
	}
	return &cur, contracts.ClassifyProviderError("instabox", errors.New("instabox create did not report operation completion"))
}

func (p *Provider) pollMachineReady(ctx context.Context, machineID string) (*machinePayload, error) {
	targetURL := fmt.Sprintf("%s/v1/machines/%s", p.baseURL, url.PathEscape(machineID))
	for {
		var m machinePayload
		if _, err := contracts.RetryIdempotent(ctx, 3, func() (int, error) {
			status, _, err := contracts.DoJSON(ctx, p.httpClient, "instabox", http.MethodGet, targetURL, p.headers(), nil, &m)
			return status, err
		}); err != nil {
			return &machinePayload{ID: machineID}, err
		}
		if m.CooldownUntil != nil && strings.TrimSpace(*m.CooldownUntil) != "" {
			return &m, &contracts.SandboxProviderError{
				Provider: "instabox",
				Kind:     contracts.ErrKindQuota,
				Err:      errors.New("instabox machine entered cooldown before becoming ready"),
			}
		}
		if strings.EqualFold(m.State, "running") && m.Runtime.Ready && !m.Runtime.HostUnreachable {
			return &m, nil
		}
		switch strings.ToLower(strings.TrimSpace(m.State)) {
		case "error", "deleted", "deleting", "stopped", "stopping":
			msg := "instabox machine failed during startup (state=" + m.State + ")"
			if m.LastError != nil && m.LastError.Message != "" {
				msg += ": " + m.LastError.Message
			}
			return &m, &contracts.SandboxProviderError{
				Provider: "instabox",
				Kind:     contracts.ErrKindUnavailable,
				Err:      errors.New(msg),
			}
		}
		select {
		case <-ctx.Done():
			return &m, contracts.ClassifyProviderError("instabox", ctx.Err())
		case <-time.After(defaultPollInterval):
		}
	}
}

func (p *Provider) lockDownMachineNetwork(ctx context.Context, machineID string) error {
	patchURL := fmt.Sprintf("%s/v1/machines/%s", p.baseURL, url.PathEscape(machineID))
	body := map[string]any{
		"networkPolicy": networkPolicyPayload{
			Outbound:     "restricted",
			AllowDomains: []string{},
			AllowCidrs:   []string{},
		},
	}
	_, _, err := contracts.DoJSON(ctx, p.httpClient, "instabox", http.MethodPatch, patchURL, p.headers(), body, nil)
	return err
}

// DestroyExternal deletes an InstaBox machine using required Idempotency-Key and X-Confirm-Delete headers
// and waits for any async 202 delete operation to complete so concurrent-slot caps free cleanly.
func (p *Provider) DestroyExternal(ctx context.Context, externalID string) error {
	id := strings.TrimSpace(externalID)
	if !p.IsAvailable() || id == "" {
		return nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
	}

	deleteURL := fmt.Sprintf("%s/v1/machines/%s", p.baseURL, url.PathEscape(id))
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		headers := p.headers()
		headers["Idempotency-Key"] = uuid.NewString()
		headers["X-Confirm-Delete"] = id

		var op operationPayload
		status, err := contracts.RetryIdempotent(ctx, 3, func() (int, error) {
			st, _, e := contracts.DoJSON(ctx, p.httpClient, "instabox", http.MethodDelete, deleteURL, headers, nil, &op)
			return st, e
		})
		if status == http.StatusNotFound || status == http.StatusGone {
			return nil
		}
		if err == nil {
			if status == http.StatusAccepted && strings.TrimSpace(op.ID) != "" {
				state := strings.ToLower(strings.TrimSpace(op.State))
				if state == "queued" || state == "running" {
					if _, pollErr := p.pollOperation(ctx, op); pollErr != nil {
						var perr *contracts.SandboxProviderError
						if errors.As(pollErr, &perr) && (perr.StatusCode == http.StatusNotFound || perr.StatusCode == http.StatusGone) {
							return nil
						}
						return pollErr
					}
				}
			}
			return nil
		}
		lastErr = err
		if status != http.StatusConflict {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(300 * time.Millisecond):
		}
	}
	return lastErr
}

// validateInstaboxRequest enforces strict method, path, query, header, and JSON payload security invariants.
func validateInstaboxRequest(req *http.Request) error {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	p := req.URL.Path

	switch {
	case method == http.MethodPost && p == "/v1/machines":
		if req.URL.RawQuery != "" {
			return errors.New("security violation: unexpected query string on POST /v1/machines")
		}
		if strings.TrimSpace(req.Header.Get("Idempotency-Key")) == "" {
			return errors.New("security violation: POST /v1/machines requires Idempotency-Key header")
		}
		return inspectInstaboxCreateBody(req)

	case method == http.MethodPatch && strings.HasPrefix(p, "/v1/machines/"):
		id := strings.TrimPrefix(p, "/v1/machines/")
		if !instaboxIDPattern.MatchString(id) || req.URL.RawQuery != "" {
			return fmt.Errorf("security violation: disallowed PATCH target %q", p)
		}
		return inspectInstaboxPatchBody(req)

	case method == http.MethodDelete && strings.HasPrefix(p, "/v1/machines/"):
		id := strings.TrimPrefix(p, "/v1/machines/")
		if !instaboxIDPattern.MatchString(id) || req.URL.RawQuery != "" {
			return fmt.Errorf("security violation: invalid DELETE target %q", p)
		}
		if strings.TrimSpace(req.Header.Get("Idempotency-Key")) == "" || strings.TrimSpace(req.Header.Get("X-Confirm-Delete")) != id {
			return errors.New("security violation: DELETE /v1/machines/{id} requires Idempotency-Key and matching X-Confirm-Delete")
		}
		return nil

	case method == http.MethodGet && p == "/v1/machines":
		return validateInstaboxListQuery(req.URL.RawQuery)

	case method == http.MethodGet && strings.HasPrefix(p, "/v1/machines/"):
		id := strings.TrimPrefix(p, "/v1/machines/")
		if !instaboxIDPattern.MatchString(id) {
			break
		}
		return nil

	case method == http.MethodGet && strings.HasPrefix(p, "/v1/operations/"):
		id := strings.TrimPrefix(p, "/v1/operations/")
		if !instaboxIDPattern.MatchString(id) {
			return fmt.Errorf("security violation: invalid operation ID %q", id)
		}
		return nil
	}

	if m := execPathPattern.FindStringSubmatch(p); len(m) == 3 {
		if !instaboxIDPattern.MatchString(m[1]) {
			return fmt.Errorf("security violation: invalid machine ID in %q", p)
		}
		switch m[2] {
		case "exec":
			if method == http.MethodPost {
				return nil
			}
		case "files":
			if method == http.MethodPut {
				return nil
			}
		case "files/content":
			if method == http.MethodGet {
				return nil
			}
		}
	}

	return fmt.Errorf("security violation: %s %s blocked by instabox HTTP policy guard", method, p)
}

func validateInstaboxListQuery(rawQuery string) error {
	if rawQuery == "" {
		return nil
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return fmt.Errorf("security violation: malformed list query: %v", err)
	}
	for k := range vals {
		switch k {
		case "limit", "cursor", "metadata":
		default:
			return fmt.Errorf("security violation: unsupported list query key %q", k)
		}
	}
	return nil
}

func inspectInstaboxCreateBody(req *http.Request) error {
	if req.Body == nil {
		return errors.New("security violation: POST /v1/machines requires JSON body")
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxPolicyBodyBytes+1))
	_ = req.Body.Close()
	if err != nil {
		return err
	}
	if len(raw) > maxPolicyBodyBytes {
		return errors.New("security violation: POST /v1/machines body exceeds 1 MiB limit")
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	req.ContentLength = int64(len(raw))

	var body struct {
		DeleteAfterSeconds int                   `json:"deleteAfterSeconds"`
		NetworkPolicy      *networkPolicyPayload `json:"networkPolicy"`
		Metadata           map[string]string     `json:"metadata"`
		Secrets            json.RawMessage       `json:"secrets"`
		DirectSecrets      json.RawMessage       `json:"directSecrets"`
		EnvSecrets         json.RawMessage       `json:"envSecrets"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("security violation: invalid create JSON: %v", err)
	}
	if body.DeleteAfterSeconds < minInstaboxTTLSec || body.DeleteAfterSeconds > maxInstaboxTTLSec {
		return fmt.Errorf("security violation: deleteAfterSeconds=%d outside [%d,%d]", body.DeleteAfterSeconds, minInstaboxTTLSec, maxInstaboxTTLSec)
	}
	if body.NetworkPolicy == nil || !strings.EqualFold(body.NetworkPolicy.Outbound, "restricted") {
		return errors.New("security violation: networkPolicy.outbound must be 'restricted'")
	}
	if len(body.NetworkPolicy.AllowCidrs) > 0 {
		return errors.New("security violation: networkPolicy.allowCidrs must remain empty")
	}
	if contracts.IsProductionLikeEnv() && len(body.NetworkPolicy.AllowDomains) > 0 {
		return errors.New("security violation: networkPolicy.allowDomains must be empty in production/staging")
	}
	if len(body.Secrets) > 0 || len(body.DirectSecrets) > 0 || len(body.EnvSecrets) > 0 {
		return errors.New("security violation: instabox org secrets must never be injected into PR sandboxes")
	}
	if strings.TrimSpace(body.Metadata["env"]) == "" || strings.TrimSpace(body.Metadata["lease_id"]) == "" {
		return errors.New("security violation: metadata.env and metadata.lease_id are mandatory")
	}
	return nil
}

func inspectInstaboxPatchBody(req *http.Request) error {
	if req.Body == nil {
		return errors.New("security violation: PATCH /v1/machines/{id} requires JSON body")
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxPolicyBodyBytes+1))
	_ = req.Body.Close()
	if err != nil {
		return err
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	req.ContentLength = int64(len(raw))

	var body struct {
		NetworkPolicy *networkPolicyPayload `json:"networkPolicy"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("security violation: invalid PATCH JSON: %v", err)
	}
	if body.NetworkPolicy == nil ||
		!strings.EqualFold(body.NetworkPolicy.Outbound, "restricted") ||
		len(body.NetworkPolicy.AllowDomains) > 0 ||
		len(body.NetworkPolicy.AllowCidrs) > 0 {
		return errors.New("security violation: PATCH may only lock down networkPolicy to restricted with empty allowlists")
	}
	return nil
}

// Instance represents a running InstaBox Firecracker microVM.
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
func (i *Instance) ProviderName() string           { return "instabox" }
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
		return i.execShell(ctx, "/data/home", command, envs, timeout)
	})
}

func (i *Instance) Run(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return i.execShell(ctx, i.repoDir, command, envs, timeout)
}

func (i *Instance) runRaw(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	return i.execShell(ctx, "/data/home", command, envs, timeout)
}

func (i *Instance) execShell(ctx context.Context, cwd, command string, envs map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	i.mu.RLock()
	destroyed := i.destroyed
	i.mu.RUnlock()
	if destroyed {
		return nil, fmt.Errorf("instabox sandbox %s already destroyed", i.externalID)
	}

	timeoutSec := int(timeout.Seconds())
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	if timeoutSec > maxInstaboxExecSec {
		timeoutSec = maxInstaboxExecSec
	}

	execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second+15*time.Second)
	defer cancel()

	body := map[string]any{
		"cmd":            command,
		"cwd":            cwd,
		"timeoutSeconds": timeoutSec,
	}
	if safeEnvs := contracts.FilterEnv(envs); len(safeEnvs) > 0 {
		body["envs"] = safeEnvs
	}

	var out struct {
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		ExitCode  int    `json:"exitCode"`
		TimedOut  bool   `json:"timedOut"`
		Truncated bool   `json:"truncated"`
		OOMKilled bool   `json:"oomKilled"`
	}
	start := time.Now()
	execURL := fmt.Sprintf("%s/v1/machines/%s/exec", i.provider.baseURL, url.PathEscape(i.externalID))
	if _, _, err := contracts.DoJSON(execCtx, i.provider.httpClient, "instabox", http.MethodPost, execURL, i.provider.headers(), body, &out); err != nil {
		return nil, err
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
		Duration: time.Since(start),
		TimedOut: out.TimedOut,
	}, nil
}

func (i *Instance) WriteFile(relPath string, data []byte) error {
	cleanRel, err := contracts.CleanRelPath(relPath)
	if err != nil {
		return err
	}
	absPath, err := contracts.JoinRepoPath(i.repoDir, cleanRel)
	if err != nil {
		return err
	}
	return i.putBinaryFile(context.Background(), absPath, data, "0644")
}

func (i *Instance) putBinaryFile(ctx context.Context, absPath string, data []byte, mode string) error {
	i.mu.RLock()
	destroyed := i.destroyed
	i.mu.RUnlock()
	if destroyed {
		return fmt.Errorf("instabox sandbox %s already destroyed", i.externalID)
	}

	putCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	targetURL := fmt.Sprintf("%s/v1/machines/%s/files?path=%s&parents=true&mode=%s",
		i.provider.baseURL, url.PathEscape(i.externalID), url.QueryEscape(absPath), url.QueryEscape(mode))
	_, err := contracts.RetryIdempotent(putCtx, 3, func() (struct{}, error) {
		req, err := http.NewRequestWithContext(putCtx, http.MethodPut, targetURL, bytes.NewReader(data))
		if err != nil {
			return struct{}{}, contracts.ClassifyProviderError("instabox", err)
		}
		for k, v := range i.provider.headers() {
			req.Header.Set(k, v)
		}
		req.Header.Set("Content-Type", "application/octet-stream")

		resp, err := i.provider.httpClient.Do(req)
		if err != nil {
			return struct{}{}, contracts.ClassifyProviderError("instabox", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			snippet := netguard.ReadErrorSnippet(resp.Body, 4096)
			return struct{}{}, contracts.ClassifyHTTPResponse("instabox", resp.StatusCode, snippet)
		}
		return struct{}{}, nil
	})
	return err
}

func (i *Instance) ReadFile(relPath string) ([]byte, error) {
	i.mu.RLock()
	destroyed := i.destroyed
	i.mu.RUnlock()
	if destroyed {
		return nil, fmt.Errorf("instabox sandbox %s already destroyed", i.externalID)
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

	targetURL := fmt.Sprintf("%s/v1/machines/%s/files/content?path=%s",
		i.provider.baseURL, url.PathEscape(i.externalID), url.QueryEscape(absPath))
	return contracts.RetryIdempotent(readCtx, 3, func() ([]byte, error) {
		req, err := http.NewRequestWithContext(readCtx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, contracts.ClassifyProviderError("instabox", err)
		}
		for k, v := range i.provider.headers() {
			req.Header.Set(k, v)
		}

		resp, err := i.provider.httpClient.Do(req)
		if err != nil {
			return nil, contracts.ClassifyProviderError("instabox", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			snippet := netguard.ReadErrorSnippet(resp.Body, 4096)
			return nil, contracts.ClassifyHTTPResponse("instabox", resp.StatusCode, snippet)
		}

		data, err := netguard.ReadBodyBounded(resp.Body, netguard.DefaultMaxResponseBytes)
		if err != nil {
			return nil, contracts.ClassifyProviderError("instabox", err)
		}
		return data, nil
	})
}

func (i *Instance) uploadAndUnpackOpaque(ctx context.Context, archive []byte) error {
	if err := i.putBinaryFile(ctx, opaqueArchiveRemoteTmp, archive, "0600"); err != nil {
		return err
	}
	qRepo := contracts.ShSingleQuote(i.repoDir)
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
	res, err := i.runRaw(ctx, unpackCmd, nil, 90*time.Second)
	if err != nil {
		return contracts.ClassifyProviderError("instabox", fmt.Errorf("opaque archive extract failed: %w", err))
	}
	if res == nil || res.ExitCode != 0 {
		code := -1
		stderr := ""
		if res != nil {
			code = res.ExitCode
			stderr = strings.TrimSpace(res.Stderr)
		}
		return &contracts.SandboxProviderError{
			Provider: "instabox",
			Kind:     contracts.ErrKindInvalidRequest,
			Err:      fmt.Errorf("opaque archive extraction rejected (exit %d): %s", code, stderr),
		}
	}
	return nil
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

func (p *Provider) resolveDeleteAfterSeconds() int {
	sec := p.cfg.DeleteAfterSec
	if sec <= 0 && p.cfg.DefaultTTL > 0 {
		sec = int(p.cfg.DefaultTTL.Seconds())
	}
	if sec <= 0 {
		sec = defaultInstaboxTTLSec
	}
	if sec < minInstaboxTTLSec {
		sec = minInstaboxTTLSec
	}
	if sec > maxInstaboxTTLSec {
		sec = maxInstaboxTTLSec
	}
	return sec
}

func resolveNetworkPolicy(params contracts.CreateSandboxParams, hasOpaque bool) (networkPolicyPayload, bool) {
	strict := networkPolicyPayload{
		Outbound:     "restricted",
		AllowDomains: []string{},
		AllowCidrs:   []string{},
	}
	if !contracts.IsProductionLikeEnv() && !hasOpaque && strings.TrimSpace(params.CloneURL) != "" {
		if host := contracts.ExtractCloneHostname(params.CloneURL); host != "" {
			strict.AllowDomains = []string{host}
			return strict, true
		}
	}
	return strict, false
}

func buildMachineName(prNumber int) string {
	suffix := uuid.NewString()[:8]
	if prNumber > 0 {
		return "scandrix-pr" + strconv.Itoa(prNumber) + "-" + suffix
	}
	return "scandrix-" + suffix
}

func classifyOperationError(opErr *apiError) error {
	if opErr == nil {
		return contracts.ClassifyProviderError("instabox", errors.New("instabox machine creation operation failed"))
	}
	code := strings.ToLower(strings.TrimSpace(opErr.Code))
	status := http.StatusServiceUnavailable
	switch code {
	case "unauthenticated", "missing_key", "malformed_key", "invalid_key", "expired_key", "revoked_key", "session_expired":
		status = http.StatusUnauthorized
	case "missing_scope", "permission_denied", "template_not_allowed", "spec_not_allowed", "account_disabled":
		status = http.StatusForbidden
	case "credit_exhausted", "spend_limit_reached", "payment_method_required", "subscription_required", "early_allowance_ended", "quota_exceeded":
		status = http.StatusPaymentRequired
	case "rate_limited", "concurrency_limit", "queue_limit":
		status = http.StatusTooManyRequests
	case "bad_request", "unknown_field", "invalid_guest_user":
		status = http.StatusBadRequest
	}
	msg := strings.TrimSpace(opErr.Message)
	if msg == "" {
		msg = code
	}
	return contracts.ClassifyHTTPResponse("instabox", status, code+": "+msg)
}

func hasJSONField(m map[string]json.RawMessage, key string) bool {
	if len(m) == 0 {
		return false
	}
	_, ok := m[key]
	return ok
}

var _ contracts.ISandboxProvider = (*Provider)(nil)
var _ contracts.RemoteSandboxDestroyer = (*Provider)(nil)
var _ contracts.RemoteSandboxLister = (*Provider)(nil)
var _ contracts.TemplateCanaryProber = (*Provider)(nil)
var _ contracts.LoopbackSandboxProvider = (*Provider)(nil)
var _ contracts.SandboxInstance = (*Instance)(nil)
var _ contracts.RemoteSandboxIdentity = (*Instance)(nil)
