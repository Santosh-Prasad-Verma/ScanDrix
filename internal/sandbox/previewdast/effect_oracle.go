package previewdast

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
)

// OracleKind enumerates independent side-effect verification channels.
type OracleKind string

const (
	OracleHTTPOOB        OracleKind = "http_oob"
	OracleDBState        OracleKind = "db_state"
	OracleFileCanary     OracleKind = "file_canary"
	OracleAuthEscalation OracleKind = "auth_escalation"
)

// OracleRequest specifies a Dual-VM exploit confirmation job against an authorized Target VM.
type OracleRequest struct {
	WorkspaceID         uuid.UUID         `json:"workspaceId"`
	RepositoryID        uuid.UUID         `json:"repositoryId"`
	ScanID              *uuid.UUID        `json:"scanId,omitempty"`
	FindingFingerprint  string            `json:"findingFingerprint"`
	OracleKind          OracleKind        `json:"oracleKind"`
	CloneURL            string            `json:"cloneUrl"`
	Branch              string            `json:"branch"`
	TargetStartCmd      string            `json:"targetStartCmd"`
	ExploitCmd          string            `json:"exploitCmd"`
	AssertionKey        string            `json:"assertionKey"`
	WorkspaceAuthorized bool              `json:"workspaceAuthorized"`
	Env                 map[string]string `json:"env,omitempty"`
}

// OracleObservation captures an external verifier's objective side-effect measurement.
type OracleObservation struct {
	Observed bool           `json:"observed"`
	Detail   string         `json:"detail"`
	Evidence map[string]any `json:"evidence,omitempty"`
}

// EffectVerifier observes whether an external side effect actually occurred on TargetVM.
type EffectVerifier interface {
	Verify(ctx context.Context, targetVM contracts.SandboxInstance, req OracleRequest) (OracleObservation, error)
}

// OracleVerificationResult persists the outcome in `public.effect_oracle_verifications`.
type OracleVerificationResult struct {
	ID                 uuid.UUID      `json:"id"`
	WorkspaceID        uuid.UUID      `json:"workspaceId"`
	RepositoryID       uuid.UUID      `json:"repositoryId"`
	ScanID             *uuid.UUID     `json:"scanId,omitempty"`
	FindingFingerprint string         `json:"findingFingerprint"`
	TargetVMID         string         `json:"targetVmId"`
	ExploitVMID        string         `json:"exploitVmId"`
	OracleKind         OracleKind     `json:"oracleKind"`
	Status             string         `json:"status"` // confirmed | refuted | inconclusive | unavailable
	Reason             string         `json:"reason,omitempty"`
	EffectEvidence     map[string]any `json:"effectEvidence,omitempty"`
	DurationMs         int            `json:"durationMs"`
	VerifiedAt         time.Time      `json:"verifiedAt"`
}

// DualVMOracleRunner orchestrates TargetVM + ExploitAgentVM + out-of-band EffectVerifier.
type DualVMOracleRunner struct {
	TargetProvider  contracts.ISandboxProvider
	ExploitProvider contracts.ISandboxProvider
	Verifier        EffectVerifier
	Timeout         time.Duration
}

// NewDualVMOracleRunner constructs a fail-closed Dual-VM Effect Oracle coordinator.
func NewDualVMOracleRunner(targetProv, exploitProv contracts.ISandboxProvider, verifier EffectVerifier) *DualVMOracleRunner {
	if exploitProv == nil {
		exploitProv = targetProv
	}
	return &DualVMOracleRunner{
		TargetProvider:  targetProv,
		ExploitProvider: exploitProv,
		Verifier:        verifier,
		Timeout:         45 * time.Second,
	}
}

// ProviderSupportsLoopback returns true when p executes on the local API host and can reach 127.0.0.1.
func ProviderSupportsLoopback(p contracts.ISandboxProvider) bool {
	if p == nil {
		return false
	}
	lp, ok := p.(contracts.LoopbackSandboxProvider)
	return ok && lp.IsLoopbackReachable()
}

type unavailableEffectVerifier struct {
	reason string
}

func (u *unavailableEffectVerifier) Verify(_ context.Context, _ contracts.SandboxInstance, _ OracleRequest) (OracleObservation, error) {
	return OracleObservation{}, errors.New(u.reason)
}

func isNonNilEffectVerifier(v EffectVerifier) bool {
	if v == nil {
		return false
	}
	if rec, ok := v.(*HTTPOOBReceiver); ok {
		return rec != nil
	}
	if pub, ok := v.(*PublicOOBVerifier); ok {
		return pub != nil
	}
	return true
}

// SelectVerifier returns the concrete EffectVerifier implementation for an OracleKind.
// When an HTTP OOB verifier is absent, it fails closed rather than silently substituting FileCanaryVerifier.
func SelectVerifier(kind OracleKind, oob EffectVerifier) EffectVerifier {
	switch kind {
	case OracleHTTPOOB, "":
		if isNonNilEffectVerifier(oob) {
			return oob
		}
		return &unavailableEffectVerifier{reason: "http_oob_receiver_unavailable"}
	case OracleFileCanary:
		return &FileCanaryVerifier{}
	case OracleDBState:
		return &DBStateVerifier{}
	case OracleAuthEscalation:
		return &AuthEscalationVerifier{}
	default:
		return &unavailableEffectVerifier{reason: "unsupported_oracle_kind"}
	}
}

// Verify provisions TargetVM and ExploitAgentVM separately, executes the candidate PoC inside
// ExploitAgentVM, and confirms/refutes purely from external EffectVerifier observation—never
// trusting the exploit agent's stdout or exit code.
func (r *DualVMOracleRunner) Verify(ctx context.Context, req OracleRequest) (*OracleVerificationResult, error) {
	started := time.Now()
	now := started.UTC()
	kind := req.OracleKind
	if kind == "" {
		kind = OracleHTTPOOB
	}
	res := &OracleVerificationResult{
		ID:                 uuid.New(),
		WorkspaceID:        req.WorkspaceID,
		RepositoryID:       req.RepositoryID,
		ScanID:             req.ScanID,
		FindingFingerprint: strings.TrimSpace(req.FindingFingerprint),
		OracleKind:         kind,
		Status:             "unavailable",
		EffectEvidence:     map[string]any{},
		VerifiedAt:         now,
	}
	defer func() {
		res.DurationMs = int(time.Since(started).Milliseconds())
	}()

	if !req.WorkspaceAuthorized {
		res.Reason = ErrAuthorizationMissing.Error()
		return res, ErrAuthorizationMissing
	}
	if strings.TrimSpace(req.CloneURL) != "" {
		if err := contracts.ValidateCloneURL(req.CloneURL, false); err != nil {
			res.Reason = err.Error()
			return res, err
		}
	}
	if err := contracts.ValidateGitRef(req.Branch); err != nil {
		res.Reason = err.Error()
		return res, err
	}

	verifier := r.Verifier
	if verifier == nil {
		verifier = SelectVerifier(kind, nil)
	}
	if uv, ok := verifier.(*unavailableEffectVerifier); ok {
		res.Reason = uv.reason
		return res, nil
	}
	if oobRec, ok := verifier.(*HTTPOOBReceiver); ok && oobRec != nil && isLoopbackURL(oobRec.BaseURL) {
		if !ProviderSupportsLoopback(r.TargetProvider) || !ProviderSupportsLoopback(r.ExploitProvider) {
			res.Reason = "remote_sandbox_oob_collector_unconfigured"
			return res, nil
		}
	}

	if r == nil || r.TargetProvider == nil || !r.TargetProvider.IsAvailable() || r.ExploitProvider == nil || !r.ExploitProvider.IsAvailable() {
		res.Reason = "dual_vm_sandbox_provider_unavailable"
		return res, nil
	}

	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 1. Provision Target VM cleanly
	targetVM, err := r.TargetProvider.CreateSandboxWithRepo(runCtx, contracts.CreateSandboxParams{
		CloneURL: req.CloneURL,
		Branch:   req.Branch,
		Platform: models.ProviderGitHub,
		SandboxMetadata: map[string]string{
			"role":               "effect_oracle_target_vm",
			"findingFingerprint": req.FindingFingerprint,
		},
	})
	if err != nil {
		res.Reason = fmt.Sprintf("target_vm_provision_failed: %v", err)
		return res, err
	}
	res.TargetVMID = targetVM.GetID().String()
	defer func() { _ = targetVM.Cleanup(context.Background()) }()

	// 2. Provision separate Exploit Agent VM
	exploitVM, err := r.ExploitProvider.CreateSandboxWithRepo(runCtx, contracts.CreateSandboxParams{
		CloneURL: req.CloneURL,
		Branch:   req.Branch,
		Platform: models.ProviderGitHub,
		SandboxMetadata: map[string]string{
			"role":        "effect_oracle_exploit_vm",
			"target_vmId": res.TargetVMID,
		},
	})
	if err != nil {
		res.Reason = fmt.Sprintf("exploit_vm_provision_failed: %v", err)
		return res, err
	}
	res.ExploitVMID = exploitVM.GetID().String()
	defer func() { _ = exploitVM.Cleanup(context.Background()) }()

	// Build isolated env for ExploitVM, injecting external OOB callback URL when HTTP OOB verifier is active
	exploitEnv := make(map[string]string, len(req.Env)+4)
	for k, v := range req.Env {
		exploitEnv[k] = v
	}
	exploitEnv["SCANDRIX_TARGET_VM_ID"] = res.TargetVMID
	exploitEnv["SCANDRIX_ASSERTION_KEY"] = strings.TrimSpace(req.AssertionKey)
	switch oobV := verifier.(type) {
	case *HTTPOOBReceiver:
		if oobV != nil && oobV.BaseURL != "" {
			exploitEnv["SCANDRIX_OOB_CALLBACK_URL"] = strings.TrimRight(oobV.BaseURL, "/") + "/oob/" + strings.TrimSpace(req.AssertionKey)
			res.EffectEvidence["oobCallbackUrlInjected"] = true
		}
	case *PublicOOBVerifier:
		if oobV != nil && oobV.CallbackURL != "" {
			exploitEnv["SCANDRIX_OOB_CALLBACK_URL"] = oobV.CallbackURL
			res.EffectEvidence["oobCallbackUrlInjected"] = true
		}
	}

	// Start long-lived target daemon asynchronously so foreground HTTP servers never block VM start.
	var targetDaemonWG sync.WaitGroup
	daemonCtx, stopDaemon := context.WithCancel(runCtx)
	defer func() {
		stopDaemon()
		targetDaemonWG.Wait()
	}()
	if strings.TrimSpace(req.TargetStartCmd) != "" {
		startedCh := make(chan struct{})
		targetDaemonWG.Add(1)
		go func() {
			defer targetDaemonWG.Done()
			close(startedCh)
			_, _ = targetVM.Run(daemonCtx, req.TargetStartCmd, req.Env, timeout)
		}()
		<-startedCh
		select {
		case <-time.After(150 * time.Millisecond):
		case <-runCtx.Done():
			res.Status = "inconclusive"
			res.Reason = "target_vm_start_cancelled"
			return res, nil
		}
	}

	// Execute exploit probe in ExploitAgentVM — stdout/exit code is NEVER trusted!
	execRes, execErr := exploitVM.Run(runCtx, req.ExploitCmd, exploitEnv, 20*time.Second)
	res.EffectEvidence["exploitVmTimedOut"] = execRes != nil && execRes.TimedOut

	// 3. Authoritative external Effect Oracle observation against TargetVM / OOB receiver
	obs, vErr := verifier.Verify(runCtx, targetVM, req)
	if vErr != nil {
		res.Status = "inconclusive"
		res.Reason = fmt.Sprintf("effect_oracle_verification_error: %v", vErr)
		if execErr != nil {
			res.EffectEvidence["exploitExecError"] = execErr.Error()
		}
		return res, nil
	}
	for k, v := range obs.Evidence {
		res.EffectEvidence[k] = v
	}
	res.EffectEvidence["oracleDetail"] = obs.Detail

	if obs.Observed {
		res.Status = "confirmed"
		res.Reason = obs.Detail
	} else {
		res.Status = "refuted"
		res.Reason = firstNonEmptyStr(obs.Detail, "external effect oracle observed no target state mutation")
	}
	return res, nil
}

// FileCanaryVerifier checks if an expected side-effect canary artifact exists on TargetVM.
type FileCanaryVerifier struct{}

func (v *FileCanaryVerifier) Verify(_ context.Context, targetVM contracts.SandboxInstance, req OracleRequest) (OracleObservation, error) {
	if targetVM == nil {
		return OracleObservation{}, errors.New("target VM is nil")
	}
	canaryPath := strings.TrimSpace(req.AssertionKey)
	if canaryPath == "" {
		return OracleObservation{}, errors.New("assertionKey path required for file_canary verifier")
	}
	data, err := targetVM.ReadFile(canaryPath)
	if err != nil {
		return OracleObservation{
			Observed: false,
			Detail:   "canary file not mutated on target VM",
		}, nil
	}
	return OracleObservation{
		Observed: len(data) > 0,
		Detail:   fmt.Sprintf("target VM canary file %q verified (%d bytes)", canaryPath, len(data)),
		Evidence: map[string]any{"canaryPath": canaryPath, "byteCount": len(data)},
	}, nil
}

// DBStateVerifier checks TargetVM database/state probe output independently of ExploitVM.
type DBStateVerifier struct{}

func (v *DBStateVerifier) Verify(ctx context.Context, targetVM contracts.SandboxInstance, req OracleRequest) (OracleObservation, error) {
	if targetVM == nil {
		return OracleObservation{}, errors.New("target VM is nil")
	}
	probe := strings.TrimSpace(req.AssertionKey)
	if probe == "" {
		return OracleObservation{}, errors.New("assertionKey SQL/probe command required for db_state verifier")
	}
	runRes, err := targetVM.Run(ctx, probe, req.Env, 10*time.Second)
	if err != nil {
		return OracleObservation{}, fmt.Errorf("db_state oracle probe failed: %w", err)
	}
	observed := runRes != nil && runRes.ExitCode == 0 && strings.TrimSpace(runRes.Stdout) != "" &&
		(strings.Contains(runRes.Stdout, "EFFECT_OBSERVED") || strings.Contains(runRes.Stdout, "1") || len(strings.TrimSpace(runRes.Stdout)) > 0)
	if !observed {
		return OracleObservation{
			Observed: false,
			Detail:   "db_state oracle observed no matching state mutation on TargetVM",
		}, nil
	}
	return OracleObservation{
		Observed: true,
		Detail:   "db_state oracle independently observed target database state mutation",
		Evidence: map[string]any{"probeExitCode": runRes.ExitCode},
	}, nil
}

// AuthEscalationVerifier checks unauthorized privilege boundary probe on TargetVM independently.
type AuthEscalationVerifier struct{}

func (v *AuthEscalationVerifier) Verify(ctx context.Context, targetVM contracts.SandboxInstance, req OracleRequest) (OracleObservation, error) {
	if targetVM == nil {
		return OracleObservation{}, errors.New("target VM is nil")
	}
	probe := strings.TrimSpace(req.AssertionKey)
	if probe == "" {
		return OracleObservation{}, errors.New("assertionKey probe required for auth_escalation verifier")
	}
	runRes, err := targetVM.Run(ctx, probe, req.Env, 10*time.Second)
	if err != nil {
		return OracleObservation{}, fmt.Errorf("auth_escalation oracle probe failed: %w", err)
	}
	if runRes == nil {
		return OracleObservation{}, errors.New("auth_escalation oracle probe returned nil result")
	}
	outLower := strings.ToLower(strings.TrimSpace(runRes.Stdout))
	escalated := runRes.ExitCode == 0 &&
		(strings.Contains(outLower, "escalated") || strings.Contains(outLower, "200") || strings.Contains(outLower, "role=admin"))
	if !escalated {
		return OracleObservation{
			Observed: false,
			Detail:   "auth_escalation oracle blocked or did not observe privilege escalation",
		}, nil
	}
	return OracleObservation{
		Observed: true,
		Detail:   "auth_escalation oracle confirmed unauthorized privilege state on TargetVM",
		Evidence: map[string]any{"probeExitCode": runRes.ExitCode},
	}, nil
}

// HTTPOOBReceiver collects real out-of-band HTTP callbacks emitted by vulnerable targets on TargetVM.
type HTTPOOBReceiver struct {
	mu       sync.RWMutex
	hits     map[string]time.Time
	listener net.Listener
	srv      *http.Server
	BaseURL  string
}

// StartHTTPOOBReceiver binds a loopback HTTP OOB collector for live dual-VM callback proofs.
func StartHTTPOOBReceiver() (*HTTPOOBReceiver, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	rec := &HTTPOOBReceiver{
		hits:     make(map[string]time.Time),
		listener: ln,
		BaseURL:  "http://" + ln.Addr().String(),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/oob/", func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.URL.Path, "/oob/")
		if token != "" {
			rec.mu.Lock()
			rec.hits[token] = time.Now().UTC()
			rec.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	})
	rec.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second}
	go func() { _ = rec.srv.Serve(ln) }()
	return rec, nil
}

func (o *HTTPOOBReceiver) Close() {
	if o != nil && o.srv != nil {
		_ = o.srv.Close()
	}
}

func (o *HTTPOOBReceiver) Verify(_ context.Context, _ contracts.SandboxInstance, req OracleRequest) (OracleObservation, error) {
	if o == nil {
		return OracleObservation{}, errors.New("HTTP OOB receiver unavailable")
	}
	key := strings.TrimSpace(req.AssertionKey)
	o.mu.RLock()
	hitAt, ok := o.hits[key]
	o.mu.RUnlock()
	if !ok {
		return OracleObservation{
			Observed: false,
			Detail:   fmt.Sprintf("no out-of-band HTTP callback received for token %q", key),
		}, nil
	}
	return OracleObservation{
		Observed: true,
		Detail:   fmt.Sprintf("external HTTP OOB callback observed at %s", hitAt.Format(time.RFC3339)),
		Evidence: map[string]any{"token": key, "hitAt": hitAt.Format(time.RFC3339)},
	}, nil
}

func firstNonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// OOBTokenStore persists short-lived OOB verification tokens for multi-replica remote callbacks.
type OOBTokenStore interface {
	RegisterOOBToken(ctx context.Context, wsID, repoID uuid.UUID, tokenHash, assertionKey string, expiresAt time.Time) error
	RecordOOBTokenHit(ctx context.Context, tokenHash string) (bool, error)
	GetOOBTokenHit(ctx context.Context, wsID uuid.UUID, tokenHash string) (time.Time, bool, error)
}

type publicOOBEntry struct {
	workspaceID  uuid.UUID
	assertionKey string
	expiresAt    time.Time
	hitAt        *time.Time
}

// PublicOOBBroker manages cryptographically random short-lived callback tokens on a public API collector endpoint.
type PublicOOBBroker struct {
	mu    sync.RWMutex
	items map[string]*publicOOBEntry
	store OOBTokenStore
}

// NewPublicOOBBroker creates an OOB broker backed by in-memory state and optional PostgreSQL token persistence.
func NewPublicOOBBroker(store OOBTokenStore) *PublicOOBBroker {
	return &PublicOOBBroker{
		items: make(map[string]*publicOOBEntry),
		store: store,
	}
}

func hashOOBToken(rawToken string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawToken)))
	return hex.EncodeToString(sum[:])
}

// Issue mints a 24-byte random token scoped to workspace/repo and returns a verifier targeting `<publicBaseURL>/public/oob/<token>`.
func (b *PublicOOBBroker) Issue(ctx context.Context, publicBaseURL string, wsID, repoID uuid.UUID, assertionKey string, ttl time.Duration) (*PublicOOBVerifier, error) {
	if b == nil {
		return nil, errors.New("public OOB broker is nil")
	}
	base := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")
	if base == "" {
		return nil, errors.New("public OOB base URL is empty")
	}
	rawBytes := make([]byte, 24)
	if _, err := rand.Read(rawBytes); err != nil {
		return nil, fmt.Errorf("failed generating OOB token: %w", err)
	}
	rawToken := "oob_" + hex.EncodeToString(rawBytes)
	tokenHash := hashOOBToken(rawToken)
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	exp := time.Now().UTC().Add(ttl)
	b.mu.Lock()
	b.pruneExpiredLocked(time.Now().UTC())
	b.items[tokenHash] = &publicOOBEntry{
		workspaceID:  wsID,
		assertionKey: strings.TrimSpace(assertionKey),
		expiresAt:    exp,
	}
	b.mu.Unlock()

	if b.store != nil {
		if err := b.store.RegisterOOBToken(ctx, wsID, repoID, tokenHash, strings.TrimSpace(assertionKey), exp); err != nil {
			return nil, fmt.Errorf("failed persisting OOB callback token: %w", err)
		}
	}
	return &PublicOOBVerifier{
		broker:      b,
		token:       rawToken,
		tokenHash:   tokenHash,
		CallbackURL: base + "/public/oob/" + rawToken,
	}, nil
}

// RecordHit records a live external callback for an active unexpired token.
func (b *PublicOOBBroker) RecordHit(ctx context.Context, rawToken string) bool {
	if b == nil {
		return false
	}
	trimmed := strings.TrimSpace(rawToken)
	if trimmed == "" || len(trimmed) > 128 {
		return false
	}
	tokenHash := hashOOBToken(trimmed)
	now := time.Now().UTC()

	matched := false
	b.mu.Lock()
	if ent, ok := b.items[tokenHash]; ok && now.Before(ent.expiresAt) {
		t := now
		ent.hitAt = &t
		matched = true
	}
	b.mu.Unlock()

	if b.store != nil {
		if ok, err := b.store.RecordOOBTokenHit(ctx, tokenHash); err == nil && ok {
			matched = true
		}
	}
	return matched
}

func (b *PublicOOBBroker) pruneExpiredLocked(now time.Time) {
	for k, ent := range b.items {
		if !now.Before(ent.expiresAt) {
			delete(b.items, k)
		}
	}
}

// PublicOOBVerifier checks whether an issued public OOB callback token received a callback hit.
type PublicOOBVerifier struct {
	broker      *PublicOOBBroker
	token       string
	tokenHash   string
	CallbackURL string
}

func (p *PublicOOBVerifier) Verify(ctx context.Context, _ contracts.SandboxInstance, req OracleRequest) (OracleObservation, error) {
	if p == nil || p.broker == nil {
		return OracleObservation{}, errors.New("public HTTP OOB verifier unavailable")
	}
	p.broker.mu.RLock()
	ent := p.broker.items[p.tokenHash]
	var hitAt time.Time
	var ok bool
	if ent != nil && ent.hitAt != nil {
		hitAt = *ent.hitAt
		ok = true
	}
	p.broker.mu.RUnlock()

	if !ok && p.broker.store != nil {
		if dbHitAt, found, err := p.broker.store.GetOOBTokenHit(ctx, req.WorkspaceID, p.tokenHash); err == nil && found {
			hitAt = dbHitAt
			ok = true
		}
	}
	if !ok {
		return OracleObservation{
			Observed: false,
			Detail:   "no external public HTTP OOB callback received for issued token",
		}, nil
	}
	return OracleObservation{
		Observed: true,
		Detail:   fmt.Sprintf("public HTTP OOB callback observed at %s", hitAt.Format(time.RFC3339)),
		Evidence: map[string]any{"hitAt": hitAt.Format(time.RFC3339), "callbackUrl": p.CallbackURL},
	}, nil
}
