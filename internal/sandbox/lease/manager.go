package lease

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/local"
	"github.com/scandrix/backend/internal/sandbox/null"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	DefaultIdleTimeout = 5 * time.Minute  // 5 min default for interactive conversation flow
	ReviewIdleTimeout  = 30 * time.Second // 30s for automated review pipeline
	DefaultLeaseTTL    = 30 * time.Minute // 30 min default lease TTL before reaper cleans up
	CreateMaxAttempts  = 3
)

// LeaseBoundSandboxInstance wraps a SandboxInstance and intercepts Cleanup to route through LeaseManager.Release.
type LeaseBoundSandboxInstance struct {
	contracts.SandboxInstance
	onCleanup func(ctx context.Context) error
}

func (l *LeaseBoundSandboxInstance) Cleanup(ctx context.Context) error {
	if l.onCleanup != nil {
		return l.onCleanup(ctx)
	}
	return l.SandboxInstance.Cleanup(ctx)
}

// DestroyUnderlying tears down the underlying sandbox instance immediately without releasing the outer lease.
func (l *LeaseBoundSandboxInstance) DestroyUnderlying(ctx context.Context) error {
	if l == nil || l.SandboxInstance == nil {
		return nil
	}
	return l.SandboxInstance.Cleanup(ctx)
}

func (l *LeaseBoundSandboxInstance) Destroy(ctx context.Context) error {
	return l.Cleanup(ctx)
}

// SandboxLeaseManager coordinates isolated per-job microVMs/worktrees and Redis 1-slot concurrency leases.
type SandboxLeaseManager struct {
	provider       contracts.ISandboxProvider
	repo           ISandboxLeaseRepository
	cfg            *config.Config
	mu             sync.RWMutex
	semaphore      *RedisSandboxSemaphore
	leaseIDToPrKey map[string]string
	leaseIDToSlot  map[string]*SlotLease
}

// NewSandboxLeaseManager initializes a new lease manager.
func NewSandboxLeaseManager(
	provider contracts.ISandboxProvider,
	repo ISandboxLeaseRepository,
	cfg *config.Config,
) *SandboxLeaseManager {
	return &SandboxLeaseManager{
		provider:       provider,
		repo:           repo,
		cfg:            cfg,
		leaseIDToPrKey: make(map[string]string),
		leaseIDToSlot:  make(map[string]*SlotLease),
	}
}

// SetSemaphore attaches the fail-closed Redis 1-slot concurrency semaphore.
func (m *SandboxLeaseManager) SetSemaphore(sem *RedisSandboxSemaphore) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.semaphore = sem
}

func (m *SandboxLeaseManager) getSemaphore() *RedisSandboxSemaphore {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.semaphore
}

func (m *SandboxLeaseManager) resolveSlotTTL(sem *RedisSandboxSemaphore, leaseTTL time.Duration) time.Duration {
	if sem != nil && sem.DefaultSlotTTL() > 0 && leaseTTL <= 0 {
		return sem.DefaultSlotTTL()
	}
	if leaseTTL >= time.Second {
		return leaseTTL + DefaultSlotTTLMargin
	}
	if sem != nil && sem.DefaultSlotTTL() > 0 {
		return sem.DefaultSlotTTL()
	}
	return DefaultSlotTTL
}

// Acquire acquires an isolated per-job sandbox lease and 1 Redis concurrency slot.
// Existing or concurrent leases for the same prKey are NEVER shared across jobs (P0-06).
func (m *SandboxLeaseManager) Acquire(
	ctx context.Context,
	prKey, consumer string,
	leaseTTL time.Duration,
	cloneParams *contracts.CreateSandboxParams,
) (*contracts.AcquireResult, error) {
	if err := contracts.AssertValidPrKey(prKey); err != nil {
		return nil, err
	}
	dec, err := contracts.DecomposePrKey(prKey)
	if err != nil {
		return nil, err
	}

	if preDoc, findErr := m.repo.FindByPrKey(ctx, prKey); findErr == nil && preDoc != nil && preDoc.State == StateInvalidated {
		slog.Info("SandboxLeaseManager: requested prKey already INVALIDATED", "pr_key", prKey)
		return nil, &contracts.SandboxInvalidatedError{PrKey: prKey}
	}

	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	}

	slog.Info("SandboxLeaseManager: isolated acquire requested", "pr_key", prKey, "consumer", consumer)

	var slot *SlotLease
	sem := m.getSemaphore()
	if m.provider != nil && m.provider.IsAvailable() {
		if sem != nil {
			acquiredSlot, semErr := sem.AcquireSlot(ctx, dec.OrganizationID, m.resolveSlotTTL(sem, leaseTTL))
			if semErr != nil {
				return nil, fmt.Errorf("sandbox slot acquisition failed closed: %w", semErr)
			}
			slot = acquiredSlot
		} else if contracts.IsProductionLikeEnv() {
			telemetry.GetMetrics().RecordRedisSemaphoreError("Acquire_no_semaphore", ErrSemaphoreUnavailable)
			return nil, fmt.Errorf("%w: production/staging requires Redis sandbox semaphore (0 VMs permitted)", ErrSemaphoreUnavailable)
		}
	}

	releaseSlotOnErr := func() {
		if slot != nil && sem != nil {
			relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = sem.ReleaseSlot(relCtx, slot)
			slot = nil
		}
	}

	leaseID := uuid.New().String()
	leasePrKey, doc, err := m.acquireNonSharedLeaseRow(ctx, prKey, dec, leaseID, leaseTTL, consumer)
	if err != nil {
		releaseSlotOnErr()
		return nil, err
	}
	if doc.State == StateInvalidated {
		_, _ = m.repo.DecrementLease(ctx, leasePrKey)
		releaseSlotOnErr()
		slog.Info("SandboxLeaseManager: acquired INVALIDATED lease, decremented count", "pr_key", leasePrKey)
		return nil, &contracts.SandboxInvalidatedError{PrKey: leasePrKey}
	}

	// Atomically clear any scheduled idle-kill on this lease
	_ = m.repo.ClearKillAt(ctx, leasePrKey)

	preparedParams := cloneParamsWithLeaseMetadata(cloneParams, leaseID)
	res, err := m.handleCreatorPath(ctx, leasePrKey, leaseID, consumer, preparedParams)
	if err != nil {
		releaseSlotOnErr()
		return nil, err
	}

	if slot != nil {
		m.mu.Lock()
		m.leaseIDToSlot[leaseID] = slot
		m.mu.Unlock()
	}
	return res, nil
}

func (m *SandboxLeaseManager) acquireNonSharedLeaseRow(
	ctx context.Context,
	requestedPrKey string,
	dec *contracts.DecomposedPrKey,
	leaseID string,
	leaseTTL time.Duration,
	consumer string,
) (string, *SandboxLease, error) {
	doc, err := m.repo.UpsertAcquire(ctx, requestedPrKey, leaseTTL, consumer)
	if err != nil {
		return "", nil, fmt.Errorf("lease acquisition failed: %w", err)
	}
	if doc.State == StateInvalidated {
		return requestedPrKey, doc, nil
	}
	// Never share a prKey row across callers: if an active or cleaning row already
	// existed on requestedPrKey, roll back our refcount bump and allocate a distinct job key.
	if doc.State == StateCreating && doc.LeaseCount == 1 && doc.CleanupStatus != CleanupInProgress && doc.CleanupStatus != CleanupFailed {
		return requestedPrKey, doc, nil
	}

	_, _ = m.repo.DecrementLease(ctx, requestedPrKey)
	isolatedKey, err := contracts.BuildJobPrKey(dec.OrganizationID, dec.RepositoryID, sanitizePRSegment(dec.PRNumber), leaseID)
	if err != nil {
		return "", nil, fmt.Errorf("failed building non-shared job key: %w", err)
	}
	isolatedDoc, err := m.repo.UpsertAcquire(ctx, isolatedKey, leaseTTL, consumer)
	if err != nil {
		return "", nil, fmt.Errorf("isolated lease acquisition failed: %w", err)
	}
	return isolatedKey, isolatedDoc, nil
}

func sanitizePRSegment(pr string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(pr), ":", "-")
	if cleaned == "" {
		return "0"
	}
	return cleaned
}

func cloneParamsWithLeaseMetadata(in *contracts.CreateSandboxParams, leaseID string) *contracts.CreateSandboxParams {
	if in == nil {
		return nil
	}
	cp := *in
	meta := make(map[string]string, len(in.SandboxMetadata)+1)
	for k, v := range in.SandboxMetadata {
		meta[k] = v
	}
	if strings.TrimSpace(meta["lease_id"]) == "" {
		meta["lease_id"] = leaseID
	}
	cp.SandboxMetadata = meta
	return &cp
}

func (m *SandboxLeaseManager) handleCreatorPath(
	ctx context.Context,
	prKey, leaseID, consumer string,
	cloneParams *contracts.CreateSandboxParams,
) (*contracts.AcquireResult, error) {
	slog.Info("SandboxLeaseManager: creator path initializing sandbox", "pr_key", prKey, "consumer", consumer)

	var sandbox contracts.SandboxInstance
	var sandboxID string

	cleanupCreated := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		killFailed := false
		if sandbox != nil {
			if err := sandbox.Cleanup(cleanCtx); err != nil {
				killFailed = true
				slog.Warn("SandboxLeaseManager: failed killing sandbox during cleanup; retaining lease row for reaper retry",
					"pr_key", prKey, "sandbox_id", sandboxID, "error", err)
			}
		}
		if sandboxID != "" && local.IsLocalSandboxPath(sandboxID) {
			if err := local.DeleteLocalSandbox(sandboxID); err != nil {
				killFailed = true
				slog.Warn("SandboxLeaseManager: failed deleting local sandbox during cleanup; retaining lease row for reaper retry",
					"pr_key", prKey, "sandbox_id", sandboxID, "error", err)
			}
		}
		if !killFailed {
			_ = m.repo.Delete(cleanCtx, prKey)
		}
	}

	var err error
	if m.provider != nil && m.provider.IsAvailable() && cloneParams != nil {
		sandbox, err = m.createWithRetry(ctx, *cloneParams)
	} else {
		sandbox = null.NewNullSandboxInstance()
	}

	if err != nil {
		cleanupCreated()
		return nil, fmt.Errorf("failed to create sandbox: %w", err)
	}

	var providerName, externalID string
	if ident, ok := sandbox.(contracts.RemoteSandboxIdentity); ok {
		providerName = ident.ProviderName()
		externalID = ident.ExternalSandboxID()
	}

	repoDir := sandbox.GetRepoDir()
	if local.IsLocalSandboxPath(repoDir) {
		sandboxID = repoDir
	} else if externalID != "" {
		sandboxID = externalID
	} else if repoDir != "" {
		sandboxID = repoDir
	} else {
		sandboxID = sandbox.GetID().String()
	}

	// Update lease to READY with registered sandbox ID, provider identity, and external VM ID
	if err := m.repo.UpdateReadyWithProvider(ctx, prKey, sandboxID, providerName, externalID); err != nil {
		cleanupCreated()
		return nil, fmt.Errorf("failed to transition lease to READY: %w", err)
	}

	// Check for mid-create invalidation race (PR closed or force pushed while creating)
	latestDoc, err := m.repo.FindByPrKey(ctx, prKey)
	if err == nil && latestDoc != nil && latestDoc.State == StateInvalidated {
		slog.Warn("SandboxLeaseManager: lease invalidated mid-create, killing orphaned sandbox", "pr_key", prKey, "sandbox_id", sandboxID)
		cleanupCreated()
		return nil, &contracts.SandboxInvalidatedError{PrKey: prKey, MidCreate: true}
	}

	m.mu.Lock()
	m.leaseIDToPrKey[leaseID] = prKey
	m.mu.Unlock()

	wrapped := &LeaseBoundSandboxInstance{
		SandboxInstance: sandbox,
		onCleanup: func(cleanCtx context.Context) error {
			return m.Release(cleanCtx, leaseID, nil)
		},
	}

	slog.Info("SandboxLeaseManager: sandbox READY (cold create)", "pr_key", prKey, "lease_id", leaseID, "sandbox_id", sandboxID)
	return &contracts.AcquireResult{
		Sandbox:    wrapped,
		LeaseID:    leaseID,
		SandboxID:  sandboxID,
		WasCreated: true,
	}, nil
}

func (m *SandboxLeaseManager) createWithRetry(
	ctx context.Context,
	params contracts.CreateSandboxParams,
) (contracts.SandboxInstance, error) {
	var lastErr error
	backoffs := []time.Duration{1 * time.Second, 2 * time.Second}

	for attempt := 0; attempt < CreateMaxAttempts; attempt++ {
		instance, err := m.provider.CreateSandboxWithRepo(ctx, params)
		if err == nil {
			return instance, nil
		}
		lastErr = err

		if attempt == CreateMaxAttempts-1 {
			break
		}

		wait := backoffs[attempt]
		slog.Warn("SandboxLeaseManager: sandbox creation attempt failed, retrying",
			"attempt", attempt+1,
			"max_attempts", CreateMaxAttempts,
			"wait_ms", wait.Milliseconds(),
			"error", err,
		)

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}

	return nil, lastErr
}

// TransitionStage destroys previous (e.g. VM-A scandrix-static-vm) BEFORE creating a fresh
// nextStage microVM (e.g. VM-B scandrix-test-vm) under the already-held single Redis concurrency slot.
func (m *SandboxLeaseManager) TransitionStage(
	ctx context.Context,
	leaseID string,
	previous contracts.SandboxInstance,
	nextStage string,
	nextParams *contracts.CreateSandboxParams,
) (contracts.SandboxInstance, error) {
	if leaseID == "" {
		return nil, fmt.Errorf("TransitionStage requires non-empty leaseID")
	}

	m.mu.Lock()
	prKey, ok := m.leaseIDToPrKey[leaseID]
	m.mu.Unlock()
	if !ok || prKey == "" {
		return nil, fmt.Errorf("TransitionStage: unknown or already-released lease %q", leaseID)
	}

	// 1. Destroy previous VM cleanly BEFORE booting next-stage VM so max 1 VM exists per PR slot,
	// without calling LeaseBoundSandboxInstance.Cleanup (which would release the held lease & Redis slot).
	if previous != nil {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if unwrapper, ok := previous.(interface{ DestroyUnderlying(context.Context) error }); ok {
			_ = unwrapper.DestroyUnderlying(cleanCtx)
		} else {
			_ = previous.Cleanup(cleanCtx)
		}
		cancel()
	}

	if m.provider == nil || !m.provider.IsAvailable() || nextParams == nil {
		return nil, nil
	}

	paramsWithMeta := cloneParamsWithLeaseMetadata(nextParams, leaseID)
	if paramsWithMeta.SandboxMetadata == nil {
		paramsWithMeta.SandboxMetadata = make(map[string]string, 2)
	}
	if cleanStage := strings.TrimSpace(nextStage); cleanStage != "" {
		paramsWithMeta.SandboxMetadata["stage"] = cleanStage
	}

	nextVM, err := m.createWithRetry(ctx, *paramsWithMeta)
	if err != nil {
		return nil, fmt.Errorf("failed transitioning sandbox lease %q to stage %q: %w", leaseID, nextStage, err)
	}

	var providerName, externalID string
	if ident, ok := nextVM.(contracts.RemoteSandboxIdentity); ok {
		providerName = ident.ProviderName()
		externalID = ident.ExternalSandboxID()
	}
	nextSandboxID := externalID
	nextRepoDir := nextVM.GetRepoDir()
	if local.IsLocalSandboxPath(nextRepoDir) {
		nextSandboxID = nextRepoDir
	} else if nextSandboxID == "" && nextRepoDir != "" {
		nextSandboxID = nextRepoDir
	} else if nextSandboxID == "" {
		nextSandboxID = nextVM.GetID().String()
	}
	if err := m.repo.UpdateReadyWithProvider(ctx, prKey, nextSandboxID, providerName, externalID); err != nil {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = nextVM.Cleanup(cleanCtx)
		cancel()
		return nil, fmt.Errorf("failed updating lease %q for transitioned stage %q: %w", leaseID, nextStage, err)
	}

	wrappedNext := &LeaseBoundSandboxInstance{
		SandboxInstance: nextVM,
		onCleanup: func(cleanCtx context.Context) error {
			return m.Release(cleanCtx, leaseID, nil)
		},
	}

	slog.Info("SandboxLeaseManager: transitioned stage VM cleanly",
		"lease_id", leaseID,
		"pr_key", prKey,
		"stage", nextStage,
		"sandbox_id", nextSandboxID,
		"external_id", externalID,
	)
	return wrappedNext, nil
}

// Release releases a held lease and its Redis concurrency slot.
// When lease_count reaches 0, schedules an idle-kill or cleans local worktree.
func (m *SandboxLeaseManager) Release(ctx context.Context, leaseID string, opts *contracts.ReleaseOptions) error {
	m.mu.Lock()
	prKey, ok := m.leaseIDToPrKey[leaseID]
	if ok {
		delete(m.leaseIDToPrKey, leaseID)
	}
	slot := m.leaseIDToSlot[leaseID]
	delete(m.leaseIDToSlot, leaseID)
	sem := m.semaphore
	m.mu.Unlock()

	if slot != nil && sem != nil {
		defer func() {
			relCtx := ctx
			if relCtx == nil || relCtx.Err() != nil {
				var cancel context.CancelFunc
				relCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
			}
			_ = sem.ReleaseSlot(relCtx, slot)
		}()
	}

	if !ok {
		slog.Warn("SandboxLeaseManager: release called with unknown leaseId", "lease_id", leaseID)
		return nil
	}

	updated, err := m.repo.DecrementLease(ctx, prKey)
	if err != nil {
		return fmt.Errorf("failed to decrement lease: %w", err)
	}

	remainingLeases := 0
	if updated != nil {
		remainingLeases = updated.LeaseCount
	}
	slog.Info("SandboxLeaseManager: released lease", "lease_id", leaseID, "pr_key", prKey, "remaining_leases", remainingLeases)

	if updated != nil && updated.LeaseCount <= 0 && updated.SandboxID != "" {
		// Local sandbox path: immediate cleanup
		if local.IsLocalSandboxPath(updated.SandboxID) {
			claimed, err := m.repo.ClaimCleanup(ctx, prKey, updated.SandboxID, true)
			if err == nil && claimed != nil {
				if cleanErr := local.DeleteLocalSandbox(updated.SandboxID); cleanErr != nil {
					_, _ = m.repo.FailCleanup(ctx, prKey, updated.SandboxID, cleanErr.Error())
					slog.Warn("SandboxLeaseManager: local sandbox directory cleanup failed", "sandbox_id", updated.SandboxID, "error", cleanErr)
				} else {
					_, _ = m.repo.CompleteCleanup(ctx, prKey, updated.SandboxID)
					slog.Info("SandboxLeaseManager: local sandbox cleaned immediately", "sandbox_id", updated.SandboxID, "pr_key", prKey)
				}
			}
			return nil
		}

		// E2B microVM path: schedule idle-kill
		idleTimeout := DefaultIdleTimeout
		if opts != nil && opts.IdleTimeout > 0 {
			idleTimeout = opts.IdleTimeout
		}

		killAt := time.Now().UTC().Add(idleTimeout)
		_ = m.repo.SetKillAt(ctx, prKey, killAt)
		slog.Info("SandboxLeaseManager: scheduled idle-kill for microVM", "pr_key", prKey, "sandbox_id", updated.SandboxID, "kill_at", killAt)
	}

	return nil
}

// Invalidate invalidates a sandbox for the given prKey, called on PR close or force-push.
func (m *SandboxLeaseManager) Invalidate(ctx context.Context, prKey string) error {
	slog.Info("SandboxLeaseManager: invalidating sandbox lease", "pr_key", prKey)

	_ = m.repo.ClearKillAt(ctx, prKey)

	doc, err := m.repo.FindByPrKey(ctx, prKey)
	if err != nil {
		return err
	}
	if doc == nil {
		if strings.Count(prKey, ":") == 2 {
			// Invalidate any isolated per-job leases scoped under "{org}:{repo}:{pr}:*".
			return m.repo.MarkInvalidated(ctx, prKey)
		}
		slog.Info("SandboxLeaseManager: invalidate no-op (lease not found)", "pr_key", prKey)
		return nil
	}

	if doc.State == StateCreating {
		// Mid-create race: mark as INVALIDATED so the creator path terminates upon finish
		return m.repo.MarkInvalidated(ctx, prKey)
	}

	// READY or PAUSED state: cleanup local path or invalidate/delete remote lease
	if local.IsLocalSandboxPath(doc.SandboxID) {
		if doc.LeaseCount <= 0 {
			claimed, err := m.repo.ClaimCleanup(ctx, prKey, doc.SandboxID, true)
			if err == nil && claimed != nil {
				_ = local.DeleteLocalSandbox(doc.SandboxID)
				_, _ = m.repo.CompleteCleanup(ctx, prKey, doc.SandboxID)
			}
		} else {
			_ = m.repo.MarkInvalidated(ctx, prKey)
		}
		return nil
	}

	if strings.Count(prKey, ":") == 2 {
		_ = m.repo.MarkInvalidated(ctx, prKey)
	}

	// E2B path: delete lease record
	return m.repo.Delete(ctx, prKey)
}
