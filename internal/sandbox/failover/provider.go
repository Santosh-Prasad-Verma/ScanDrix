package failover

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
)

const (
	defaultSoftConcurrencyPerTier = 12
	maxCheckpointOps              = 500
	defaultRehydrateCmdTimeout    = 2 * time.Minute
)

// ProviderSlot defines one prioritized backend in the ordered sandbox failover chain.
type ProviderSlot struct {
	Name      string
	Provider  sandbox.ISandboxProvider
	SoftLimit int // Soft concurrency limit before overflowing burst load to the next healthy tier.
}

// HealthTracker records transient failures, quotas, and cooldown windows per provider slot safely across goroutines.
type HealthTracker struct {
	mu          sync.RWMutex
	cooldowns   map[int]time.Time
	lastFailAt  map[int]time.Time
	failCounts  map[int]int64
	lastReasons map[int]string
	nowFn       func() time.Time
}

// NewHealthTracker initializes a thread-safe provider health tracker.
func NewHealthTracker() *HealthTracker {
	return &HealthTracker{
		cooldowns:   make(map[int]time.Time),
		lastFailAt:  make(map[int]time.Time),
		failCounts:  make(map[int]int64),
		lastReasons: make(map[int]string),
		nowFn:       time.Now,
	}
}

// IsHealthy reports whether slot index idx is currently outside any cooldown window.
func (h *HealthTracker) IsHealthy(idx int) bool {
	now := h.nowFn()
	h.mu.RLock()
	until, ok := h.cooldowns[idx]
	h.mu.RUnlock()
	return !ok || !now.Before(until)
}

// RecordSuccess clears any active cooldown on slot idx after a healthy operation.
func (h *HealthTracker) RecordSuccess(idx int) {
	h.mu.Lock()
	delete(h.cooldowns, idx)
	h.failCounts[idx] = 0
	delete(h.lastReasons, idx)
	h.mu.Unlock()
}

// RecordFailure places slot idx into an error-appropriate cooldown window.
func (h *HealthTracker) RecordFailure(idx int, providerName string, err error) {
	if err == nil {
		return
	}
	classified := sandbox.ClassifyProviderError(providerName, err)
	cooldown := classified.CooldownDuration()
	if cooldown <= 0 {
		return
	}

	now := h.nowFn()
	h.mu.Lock()
	h.failCounts[idx]++
	h.lastFailAt[idx] = now
	h.lastReasons[idx] = err.Error()
	existing, ok := h.cooldowns[idx]
	nextUntil := now.Add(cooldown)
	if !ok || nextUntil.After(existing) {
		h.cooldowns[idx] = nextUntil
	}
	h.mu.Unlock()
}

// FailoverProvider orchestrates ordered provisioning, burst overflow under heavy concurrent load,
// and mid-session zero-context-loss failover across sandbox backends.
type FailoverProvider struct {
	slots  []ProviderSlot
	active []atomic.Int64
	health *HealthTracker

	mu        sync.RWMutex
	instances map[string]*ResilientSandboxInstance
}

// Options tunes FailoverProvider behavior.
type Options struct {
	DefaultSoftLimit int
	NowFunc          func() time.Time
}

// NewFailoverProvider constructs an ordered multi-provider failover coordinator.
func NewFailoverProvider(slots []ProviderSlot, opts Options) *FailoverProvider {
	softLimit := opts.DefaultSoftLimit
	if softLimit <= 0 {
		softLimit = defaultSoftConcurrencyPerTier
	}
	copied := make([]ProviderSlot, 0, len(slots))
	for i := range slots {
		if slots[i].Provider == nil {
			continue
		}
		limit := slots[i].SoftLimit
		if limit <= 0 {
			limit = softLimit
		}
		copied = append(copied, ProviderSlot{
			Name:      slots[i].Name,
			Provider:  slots[i].Provider,
			SoftLimit: limit,
		})
	}
	ht := NewHealthTracker()
	if opts.NowFunc != nil {
		ht.nowFn = opts.NowFunc
	}
	return &FailoverProvider{
		slots:     copied,
		active:    make([]atomic.Int64, len(copied)),
		health:    ht,
		instances: make(map[string]*ResilientSandboxInstance),
	}
}

func (f *FailoverProvider) IsAvailable() bool {
	for _, s := range f.slots {
		if s.Provider != nil && s.Provider.IsAvailable() {
			return true
		}
	}
	return false
}

// CreateSandboxWithRepo provisions a repository sandbox on the highest-priority healthy provider
// and returns a ResilientSandboxInstance that preserves context seamlessly across mid-session crashes.
func (f *FailoverProvider) CreateSandboxWithRepo(ctx context.Context, params sandbox.CreateSandboxParams) (sandbox.SandboxInstance, error) {
	if len(f.slots) == 0 {
		return nil, errors.New("no sandbox providers configured in failover chain")
	}

	inst, idx, err := f.provisionCandidate(ctx, params, nil)
	if err != nil {
		return nil, err
	}

	resilient := &ResilientSandboxInstance{
		id:           inst.GetID(),
		failover:     f,
		active:       inst,
		slotIdx:      idx,
		params:       cloneSandboxParams(params),
		writtenFiles: make(map[string][]byte),
	}
	f.registerInstance(resilient)
	return resilient, nil
}

// provisionCandidate tries tiers in strict priority order:
//
//	Pass 1: Healthy & below soft concurrency cap (prevents burst storms from hitting 429 on one provider)
//	Pass 2: Any healthy tier (even above soft cap, so spikes still succeed)
//	Pass 3: Recovery probe across cooldown tiers (if all tiers were temporarily marked unhealthy)
func (f *FailoverProvider) provisionCandidate(
	ctx context.Context,
	params sandbox.CreateSandboxParams,
	excluded map[int]bool,
) (sandbox.SandboxInstance, int, error) {
	order := f.candidateOrder(excluded)
	if len(order) == 0 {
		return nil, -1, errors.New("all sandbox failover providers exhausted")
	}

	var lastErr error
	tried := make(map[int]bool, len(order))
	for _, idx := range order {
		if ctx.Err() != nil {
			return nil, -1, ctx.Err()
		}
		tried[idx] = true
		slot := f.slots[idx]
		if !slot.Provider.IsAvailable() {
			continue
		}

		f.active[idx].Add(1)
		inst, err := slot.Provider.CreateSandboxWithRepo(ctx, params)
		if err == nil && inst != nil {
			f.health.RecordSuccess(idx)
			slog.Info("FailoverSandboxProvider: provisioned sandbox",
				"provider", slot.Name,
				"tier_index", idx,
				"active_on_tier", f.active[idx].Load(),
			)
			return inst, idx, nil
		}
		f.active[idx].Add(-1)

		if err == nil {
			err = fmt.Errorf("provider %s returned nil sandbox instance", slot.Name)
		}
		lastErr = err
		f.health.RecordFailure(idx, slot.Name, err)
		slog.Warn("FailoverSandboxProvider: tier provisioning failed; cascading to next tier",
			"provider", slot.Name,
			"tier_index", idx,
			"error", err,
		)
		if !sandbox.IsFailoverWorthy(err) {
			return nil, -1, err
		}
	}

	// Ensure no un-tried available provider was skipped if ctx remained valid
	for idx, slot := range f.slots {
		if ctx.Err() != nil {
			return nil, -1, ctx.Err()
		}
		if tried[idx] || excluded[idx] || !slot.Provider.IsAvailable() {
			continue
		}
		f.active[idx].Add(1)
		inst, err := slot.Provider.CreateSandboxWithRepo(ctx, params)
		if err == nil && inst != nil {
			f.health.RecordSuccess(idx)
			return inst, idx, nil
		}
		f.active[idx].Add(-1)
		lastErr = err
		f.health.RecordFailure(idx, slot.Name, err)
	}

	if lastErr == nil {
		lastErr = errors.New("no available sandbox provider succeeded")
	}
	return nil, -1, fmt.Errorf("all configured sandbox providers failed: %w", lastErr)
}

func (f *FailoverProvider) candidateOrder(excluded map[int]bool) []int {
	var pass1 []int // Healthy and below soft cap
	var pass2 []int // Healthy but currently busy (overflow)
	var pass3 []int // Currently in cooldown (last-resort probe)

	for idx, slot := range f.slots {
		if excluded[idx] || !slot.Provider.IsAvailable() {
			continue
		}
		if !f.health.IsHealthy(idx) {
			pass3 = append(pass3, idx)
			continue
		}
		if int(f.active[idx].Load()) < slot.SoftLimit {
			pass1 = append(pass1, idx)
		} else {
			pass2 = append(pass2, idx)
		}
	}

	out := make([]int, 0, len(pass1)+len(pass2)+len(pass3))
	out = append(out, pass1...)
	out = append(out, pass2...)
	out = append(out, pass3...)
	return out
}

func (f *FailoverProvider) registerInstance(inst *ResilientSandboxInstance) {
	f.mu.Lock()
	f.instances[inst.GetID().String()] = inst
	f.mu.Unlock()
}

func (f *FailoverProvider) unregisterInstance(id string) {
	f.mu.Lock()
	delete(f.instances, id)
	f.mu.Unlock()
}

// CleanupTrackedByID attempts to clean up an active ResilientSandboxInstance tracked by UUID or external ID.
func (f *FailoverProvider) CleanupTrackedByID(ctx context.Context, sandboxID string) (bool, error) {
	f.mu.RLock()
	inst, ok := f.instances[sandboxID]
	if !ok || inst == nil {
		for _, candidate := range f.instances {
			if candidate != nil && candidate.ExternalSandboxID() == sandboxID {
				inst = candidate
				ok = true
				break
			}
		}
	}
	f.mu.RUnlock()
	if !ok || inst == nil {
		return false, nil
	}
	return true, inst.Cleanup(ctx)
}

// DestroyByProvider delegates orphan deletion by persisted provider name and external VM ID across configured slots.
func (f *FailoverProvider) DestroyByProvider(ctx context.Context, providerName, externalID string) (bool, error) {
	if f == nil || externalID == "" {
		return false, nil
	}
	var lastErr error
	matched := false
	for _, slot := range f.slots {
		if slot.Provider == nil {
			continue
		}
		destroyer, ok := slot.Provider.(sandbox.RemoteSandboxDestroyer)
		if !ok {
			continue
		}
		if providerName != "" && !providerNamesMatch(providerName, slot.Name) && !providerNamesMatch(providerName, destroyer.ProviderName()) {
			continue
		}
		matched = true
		if err := destroyer.DestroyExternal(ctx, externalID); err == nil {
			return true, nil
		} else {
			lastErr = err
		}
	}
	return matched, lastErr
}

// SlotProviders returns a snapshot of configured provider slots for lifecycle/reaper registration.
func (f *FailoverProvider) SlotProviders() []ProviderSlot {
	out := make([]ProviderSlot, len(f.slots))
	copy(out, f.slots)
	return out
}

func providerNamesMatch(a, b string) bool {
	if a == b {
		return true
	}
	// Match "e2b" with "e2b-primary" / "e2b-fallback".
	if (a == "e2b" || a == "e2b-primary" || a == "e2b-fallback") &&
		(b == "e2b" || b == "e2b-primary" || b == "e2b-fallback") {
		return true
	}
	return false
}

// SlotOrder returns configured slot names in priority order (for diagnostics and tests).
func (f *FailoverProvider) SlotOrder() []string {
	out := make([]string, len(f.slots))
	for i, s := range f.slots {
		out[i] = s.Name
	}
	return out
}

type checkpointOpKind int

const (
	opWriteFile checkpointOpKind = iota + 1
	opRunCommand
)

type checkpointOp struct {
	kind    checkpointOpKind
	relPath string
	data    []byte
	command string
	envs    map[string]string
	timeout time.Duration
}

// ResilientSandboxInstance wraps an active SandboxInstance with a thread-safe chronological
// workspace checkpoint (written files + completed commands + repo params). If the underlying
// sandbox provider crashes, times out, gets evicted, or hits quota mid-session, it transparently
// spins up a replacement sandbox on the next healthy provider, replays all prior state to restore
// exact workspace context, and resumes the interrupted operation smoothly.
type ResilientSandboxInstance struct {
	id           uuid.UUID
	failover     *FailoverProvider
	stateMu      sync.RWMutex
	recoverMu    sync.Mutex
	active       sandbox.SandboxInstance
	slotIdx      int
	gen          uint64
	params       sandbox.CreateSandboxParams
	journal      []checkpointOp
	writtenFiles map[string][]byte
	closed       bool
}

func (r *ResilientSandboxInstance) GetID() uuid.UUID {
	return r.id
}

func (r *ResilientSandboxInstance) GetTier() sandbox.SandboxTier {
	r.stateMu.RLock()
	act := r.active
	r.stateMu.RUnlock()
	if act == nil {
		return sandbox.TierMicroVM
	}
	return act.GetTier()
}

func (r *ResilientSandboxInstance) GetRepoDir() string {
	r.stateMu.RLock()
	act := r.active
	r.stateMu.RUnlock()
	if act == nil {
		return "/workspace/repo"
	}
	return act.GetRepoDir()
}

func (r *ResilientSandboxInstance) GetBaseBranch() string {
	return r.params.BaseBranch
}

// CurrentProviderName returns the active backend tier currently backing this instance.
func (r *ResilientSandboxInstance) CurrentProviderName() string {
	r.stateMu.RLock()
	act := r.active
	idx := r.slotIdx
	r.stateMu.RUnlock()
	if ident, ok := act.(sandbox.RemoteSandboxIdentity); ok {
		if name := ident.ProviderName(); name != "" {
			return name
		}
	}
	if idx >= 0 && idx < len(r.failover.slots) {
		return r.failover.slots[idx].Name
	}
	return ""
}

// ProviderName implements contracts.RemoteSandboxIdentity for durable lease tracking.
func (r *ResilientSandboxInstance) ProviderName() string {
	return r.CurrentProviderName()
}

// ExternalSandboxID implements contracts.RemoteSandboxIdentity for durable lease tracking.
func (r *ResilientSandboxInstance) ExternalSandboxID() string {
	r.stateMu.RLock()
	act := r.active
	r.stateMu.RUnlock()
	if ident, ok := act.(sandbox.RemoteSandboxIdentity); ok {
		return ident.ExternalSandboxID()
	}
	return ""
}

func (r *ResilientSandboxInstance) RemoteCommands() sandbox.RemoteCommands {
	return sandbox.NewRemoteCommandAdapter(r.GetRepoDir(), r.runReadOnly, r.Run)
}

func (r *ResilientSandboxInstance) WriteFile(relPath string, data []byte) error {
	cleanRel, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return err
	}
	payload := append([]byte(nil), data...)

	maxTries := len(r.failover.slots)
	if maxTries < 1 {
		maxTries = 1
	}

	var lastErr error
	for attempt := 0; attempt < maxTries; attempt++ {
		act, idx, gen, closedErr := r.snapshotActive()
		if closedErr != nil {
			return closedErr
		}
		err := act.WriteFile(cleanRel, payload)
		if err == nil {
			r.failover.health.RecordSuccess(idx)
			r.appendCheckpoint(checkpointOp{
				kind:    opWriteFile,
				relPath: cleanRel,
				data:    payload,
			})
			return nil
		}
		lastErr = err
		if !sandbox.IsFailoverWorthy(err) || attempt == maxTries-1 {
			return err
		}
		if recErr := r.recover(context.Background(), idx, gen, err); recErr != nil {
			return recErr
		}
	}
	return lastErr
}

func (r *ResilientSandboxInstance) ReadFile(relPath string) ([]byte, error) {
	cleanRel, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}

	maxTries := len(r.failover.slots)
	if maxTries < 1 {
		maxTries = 1
	}

	var lastErr error
	for attempt := 0; attempt < maxTries; attempt++ {
		act, idx, gen, closedErr := r.snapshotActive()
		if closedErr != nil {
			return nil, closedErr
		}
		data, err := act.ReadFile(cleanRel)
		if err == nil {
			r.failover.health.RecordSuccess(idx)
			return data, nil
		}
		lastErr = err
		if !sandbox.IsFailoverWorthy(err) || attempt == maxTries-1 {
			break
		}
		if recErr := r.recover(context.Background(), idx, gen, err); recErr != nil {
			break
		}
	}

	// Serve checkpointed written file bytes if present after unrecoverable error.
	r.stateMu.RLock()
	cached, ok := r.writtenFiles[cleanRel]
	r.stateMu.RUnlock()
	if ok {
		return append([]byte(nil), cached...), nil
	}
	return nil, lastErr
}

func (r *ResilientSandboxInstance) Run(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*sandbox.SandboxRunResult, error) {
	return r.runWithCheckpoint(ctx, command, envs, timeout, true)
}

func (r *ResilientSandboxInstance) runReadOnly(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*sandbox.SandboxRunResult, error) {
	return r.runWithCheckpoint(ctx, command, envs, timeout, false)
}

func (r *ResilientSandboxInstance) runWithCheckpoint(
	ctx context.Context,
	command string,
	envs map[string]string,
	timeout time.Duration,
	recordInJournal bool,
) (*sandbox.SandboxRunResult, error) {
	maxTries := len(r.failover.slots)
	if maxTries < 1 {
		maxTries = 1
	}

	var lastErr error
	for attempt := 0; attempt < maxTries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		act, idx, gen, closedErr := r.snapshotActive()
		if closedErr != nil {
			return nil, closedErr
		}
		res, err := act.Run(ctx, command, envs, timeout)
		if err == nil {
			r.failover.health.RecordSuccess(idx)
			if recordInJournal {
				r.appendCheckpoint(checkpointOp{
					kind:    opRunCommand,
					command: command,
					envs:    copyStringMap(envs),
					timeout: timeout,
				})
			}
			return res, nil
		}
		lastErr = err
		// Never fail over on explicit caller context cancellation!
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, err
		}
		if !sandbox.IsFailoverWorthy(err) || attempt == maxTries-1 {
			return nil, err
		}
		if recErr := r.recover(ctx, idx, gen, err); recErr != nil {
			return nil, recErr
		}
	}
	return nil, lastErr
}

func (r *ResilientSandboxInstance) RunCommand(ctx context.Context, req sandbox.CommandRequest) (*sandbox.CommandResult, error) {
	return sandbox.NewRemoteCommandAdapter(r.GetRepoDir(), r.runReadOnly, r.Run).RunCommand(ctx, req)
}

var _ sandbox.SnapshotCapableSandbox = (*ResilientSandboxInstance)(nil)

// CaptureSnapshot delegates snapshot/pause to the active sandbox instance when supported.
func (r *ResilientSandboxInstance) CaptureSnapshot(ctx context.Context) (string, error) {
	act, _, _, closedErr := r.snapshotActive()
	if closedErr != nil {
		return "", closedErr
	}
	cap, ok := act.(sandbox.SnapshotCapableSandbox)
	if !ok {
		return "", sandbox.ErrSnapshotUnsupported
	}
	return cap.CaptureSnapshot(ctx)
}

// RestoreSnapshot delegates snapshot/resume to the active sandbox instance when supported.
func (r *ResilientSandboxInstance) RestoreSnapshot(ctx context.Context, snapshotID string) error {
	act, _, _, closedErr := r.snapshotActive()
	if closedErr != nil {
		return closedErr
	}
	cap, ok := act.(sandbox.SnapshotCapableSandbox)
	if !ok {
		return sandbox.ErrSnapshotUnsupported
	}
	return cap.RestoreSnapshot(ctx, snapshotID)
}

func (r *ResilientSandboxInstance) Cleanup(ctx context.Context) error {
	r.stateMu.Lock()
	if r.closed {
		r.stateMu.Unlock()
		return nil
	}
	r.closed = true
	act := r.active
	idx := r.slotIdx
	r.active = nil
	r.journal = nil
	r.writtenFiles = nil
	r.stateMu.Unlock()

	r.failover.unregisterInstance(r.id.String())
	if idx >= 0 && idx < len(r.failover.slots) {
		r.failover.active[idx].Add(-1)
	}
	if act != nil {
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		return act.Cleanup(ctx)
	}
	return nil
}

func (r *ResilientSandboxInstance) Destroy(ctx context.Context) error {
	return r.Cleanup(ctx)
}

func (r *ResilientSandboxInstance) snapshotActive() (sandbox.SandboxInstance, int, uint64, error) {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	if r.closed || r.active == nil {
		return nil, -1, r.gen, fmt.Errorf("sandbox %s already closed", r.id)
	}
	return r.active, r.slotIdx, r.gen, nil
}

func (r *ResilientSandboxInstance) appendCheckpoint(op checkpointOp) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.closed {
		return
	}
	if op.kind == opWriteFile {
		if r.writtenFiles == nil {
			r.writtenFiles = make(map[string][]byte)
		}
		r.writtenFiles[op.relPath] = append([]byte(nil), op.data...)
	}
	if len(r.journal) >= maxCheckpointOps {
		// Evict oldest command/file step safely while latest writtenFiles remain tracked.
		r.journal = append(r.journal[:0], r.journal[1:]...)
	}
	r.journal = append(r.journal, op)
}

func (r *ResilientSandboxInstance) recover(ctx context.Context, failedIdx int, seenGen uint64, cause error) error {
	r.recoverMu.Lock()
	defer r.recoverMu.Unlock()

	r.stateMu.RLock()
	if r.closed {
		r.stateMu.RUnlock()
		return fmt.Errorf("sandbox %s already closed", r.id)
	}
	if r.gen != seenGen {
		// Another concurrent goroutine already failed over to a healthy sandbox cleanly.
		r.stateMu.RUnlock()
		return nil
	}
	oldInst := r.active
	journalSnapshot := make([]checkpointOp, len(r.journal))
	copy(journalSnapshot, r.journal)
	filesSnapshot := make(map[string][]byte, len(r.writtenFiles))
	for k, v := range r.writtenFiles {
		filesSnapshot[k] = append([]byte(nil), v...)
	}
	r.stateMu.RUnlock()

	failedName := "unknown"
	if failedIdx >= 0 && failedIdx < len(r.failover.slots) {
		failedName = r.failover.slots[failedIdx].Name
	}
	r.failover.health.RecordFailure(failedIdx, failedName, cause)

	slog.Warn("FailoverSandboxProvider: mid-session failover triggered; preserving context",
		"failed_provider", failedName,
		"sandbox_id", r.id,
		"checkpoint_ops", len(journalSnapshot),
		"cause", cause,
	)

	excluded := map[int]bool{failedIdx: true}
	var newInst sandbox.SandboxInstance
	var newIdx int
	var lastErr error

	for {
		candInst, candIdx, err := r.failover.provisionCandidate(ctx, r.params, excluded)
		if err != nil {
			if lastErr != nil {
				return fmt.Errorf("mid-session failover failed after %s: %w", failedName, lastErr)
			}
			return fmt.Errorf("mid-session failover failed after %s: %w", failedName, err)
		}

		// Rehydrate checkpoint state in exact chronological order inside the new sandbox!
		replayErr := r.rehydrateInstance(ctx, candInst, journalSnapshot, filesSnapshot)
		if replayErr == nil {
			newInst = candInst
			newIdx = candIdx
			break
		}

		lastErr = replayErr
		r.failover.active[candIdx].Add(-1)
		candName := r.failover.slots[candIdx].Name
		r.failover.health.RecordFailure(candIdx, candName, replayErr)
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = candInst.Cleanup(cleanCtx)
		cancel()

		if !sandbox.IsFailoverWorthy(replayErr) {
			return replayErr
		}
		excluded[candIdx] = true
	}

	// Atomically promote replacement instance and adjust active counters.
	r.stateMu.Lock()
	if r.closed {
		r.stateMu.Unlock()
		r.failover.active[newIdx].Add(-1)
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = newInst.Cleanup(cleanCtx)
		cancel()
		return fmt.Errorf("sandbox %s closed during failover", r.id)
	}
	r.active = newInst
	r.slotIdx = newIdx
	r.gen++
	r.stateMu.Unlock()

	if failedIdx >= 0 && failedIdx < len(r.failover.slots) {
		r.failover.active[failedIdx].Add(-1)
	}
	if oldInst != nil {
		go func(inst sandbox.SandboxInstance) {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = inst.Cleanup(cleanCtx)
		}(oldInst)
	}

	slog.Info("FailoverSandboxProvider: mid-session failover completed with context restored",
		"from_provider", failedName,
		"to_provider", r.failover.slots[newIdx].Name,
		"sandbox_id", r.id,
		"replayed_ops", len(journalSnapshot),
	)
	return nil
}

func (r *ResilientSandboxInstance) rehydrateInstance(
	ctx context.Context,
	inst sandbox.SandboxInstance,
	journal []checkpointOp,
	filesSnapshot map[string][]byte,
) error {
	// Track which written files get restored via ordered journal vs older evicted writes.
	restoredInJournal := make(map[string]bool, len(filesSnapshot))
	for _, op := range journal {
		if op.kind == opWriteFile {
			restoredInJournal[op.relPath] = true
		}
	}
	for relPath, data := range filesSnapshot {
		if restoredInJournal[relPath] {
			continue
		}
		if err := inst.WriteFile(relPath, data); err != nil {
			return err
		}
	}

	for _, op := range journal {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch op.kind {
		case opWriteFile:
			if err := inst.WriteFile(op.relPath, op.data); err != nil {
				return err
			}
		case opRunCommand:
			t := op.timeout
			if t <= 0 {
				t = defaultRehydrateCmdTimeout
			}
			// Ignore non-zero shell exit codes during replay; only propagate provider/transport crashes.
			if _, err := inst.Run(ctx, op.command, op.envs, t); err != nil {
				return err
			}
		}
	}
	return nil
}

func cloneSandboxParams(in sandbox.CreateSandboxParams) sandbox.CreateSandboxParams {
	out := in
	if in.SandboxMetadata != nil {
		out.SandboxMetadata = copyStringMap(in.SandboxMetadata)
	}
	return out
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
