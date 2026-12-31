package lease

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/local"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	CleanupConcurrency   = 5
	ReaperInterval       = 60 * time.Second
	IdleKillInterval     = 30 * time.Second
	StaleCleanupDuration = 5 * time.Minute
	DefaultOrphanGrace   = 90 * time.Second
	maxReaperListPages   = 50
)

// SandboxLeaseReaper manages background garbage collection of expired, idle, and orphaned sandboxes.
type SandboxLeaseReaper struct {
	repo            ISandboxLeaseRepository
	cfg             *config.Config
	httpClient      *http.Client
	orphanGrace     time.Duration
	killFn          func(ctx context.Context, sandboxID string) error
	fallbackKillFn  func(ctx context.Context, sandboxID string) error
	killersMu       sync.RWMutex
	providerKillers map[string][]func(ctx context.Context, externalID string) error
	providerListers map[string]contracts.RemoteSandboxLister
}

// NewSandboxLeaseReaper creates a new lease reaper service with guarded v2 E2B HTTP transport.
func NewSandboxLeaseReaper(repo ISandboxLeaseRepository, cfg *config.Config) *SandboxLeaseReaper {
	apiURL := resolveReaperE2BEndpoint(cfg)
	baseTransport := netguard.WrapBoundedTransport(nil, netguard.DefaultMaxErrorBodyBytes)
	guard := e2b.NewPolicyGuardTransport(baseTransport, apiURL)
	return &SandboxLeaseReaper{
		repo:        repo,
		cfg:         cfg,
		orphanGrace: DefaultOrphanGrace,
		httpClient: &http.Client{
			Timeout:   15 * time.Second,
			Transport: guard,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return fmt.Errorf("%w: HTTP redirects blocked on reaper client", e2b.ErrPolicyViolation)
			},
		},
		providerKillers: make(map[string][]func(ctx context.Context, externalID string) error),
		providerListers: make(map[string]contracts.RemoteSandboxLister),
	}
}

// SetHTTPClient wraps client's Transport with E2B PolicyGuardTransport for reaper testability.
func (r *SandboxLeaseReaper) SetHTTPClient(client *http.Client) {
	if r == nil || client == nil {
		return
	}
	apiURL := resolveReaperE2BEndpoint(r.cfg)
	baseTransport := client.Transport
	if baseTransport == nil {
		baseTransport = netguard.WrapBoundedTransport(nil, netguard.DefaultMaxErrorBodyBytes)
	}
	timeout := client.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	r.httpClient = &http.Client{
		Timeout:   timeout,
		Transport: e2b.NewPolicyGuardTransport(baseTransport, apiURL),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("%w: HTTP redirects blocked on reaper client", e2b.ErrPolicyViolation)
		},
	}
}

// SetOrphanGrace configures the minimum age before running untracked VMs are reaped.
func (r *SandboxLeaseReaper) SetOrphanGrace(d time.Duration) {
	if r != nil {
		r.orphanGrace = d
	}
}

// Config exposes the application config attached to the reaper for multi-provider hook registration.
func (r *SandboxLeaseReaper) Config() *config.Config {
	if r == nil {
		return nil
	}
	return r.cfg
}

// RegisterProviderDestroyer registers an orphan-destruction callback for a cloud sandbox provider.
func (r *SandboxLeaseReaper) RegisterProviderDestroyer(providerName string, fn func(ctx context.Context, externalID string) error) {
	if r == nil || fn == nil {
		return
	}
	key := canonicalProviderName(providerName)
	if key == "" {
		return
	}
	r.killersMu.Lock()
	if r.providerKillers == nil {
		r.providerKillers = make(map[string][]func(ctx context.Context, externalID string) error)
	}
	r.providerKillers[key] = append(r.providerKillers[key], fn)
	r.killersMu.Unlock()
}

// RegisterProviderLister registers an environment-filtered sandbox lister for background orphan reaping.
func (r *SandboxLeaseReaper) RegisterProviderLister(l contracts.RemoteSandboxLister) {
	if r == nil || l == nil {
		return
	}
	key := canonicalProviderName(l.ProviderName())
	if key == "" {
		return
	}
	r.killersMu.Lock()
	if r.providerListers == nil {
		r.providerListers = make(map[string]contracts.RemoteSandboxLister)
	}
	r.providerListers[key] = l
	r.killersMu.Unlock()
}

func canonicalProviderName(raw string) string {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "e2b", "e2b-primary", "e2b-fallback":
		return "e2b"
	default:
		return norm
	}
}

// SetKillHook allows tests or custom providers to override the remote microVM kill routine.
func (r *SandboxLeaseReaper) SetKillHook(fn func(ctx context.Context, sandboxID string) error) {
	r.killFn = fn
}

// SetFallbackKillHook attaches an additional cleanup hook for multi-provider sandboxes tracked in memory.
func (r *SandboxLeaseReaper) SetFallbackKillHook(fn func(ctx context.Context, sandboxID string) error) {
	r.fallbackKillFn = fn
}

// ReapExpiredLeases reclaims expired DB leases AND polls E2B GET /v2/sandboxes?state=running,paused
// scoped by metadata.env so running and paused orphans cannot linger across worker crashes or pauses.
func (r *SandboxLeaseReaper) ReapExpiredLeases(ctx context.Context) error {
	now := time.Now().UTC()
	if r.repo != nil {
		expired, err := r.repo.FindExpired(ctx, now)
		if err != nil {
			return fmt.Errorf("failed querying expired leases: %w", err)
		}

		if len(expired) > 0 {
			slog.Info("SandboxLeaseReaper: sweeping expired leases", "expired_count", len(expired))
			if sweepErr := r.processConcurrently(ctx, expired, func(lease *SandboxLease) error {
				if local.IsLocalSandboxPath(lease.SandboxID) {
					return r.cleanupLocalLease(ctx, lease, false)
				}

				if lease.SandboxID != "" && lease.State != StateInvalidated {
					if err := r.killRemoteSandbox(ctx, lease); err != nil {
						slog.Warn("SandboxLeaseReaper: failed killing remote sandbox; retaining lease row for retry", "sandbox_id", lease.SandboxID, "provider", lease.ProviderName, "error", err)
						return err
					}
				}

				_ = r.repo.Delete(ctx, lease.PrKey)
				slog.Info("SandboxLeaseReaper: reaped expired lease", "pr_key", lease.PrKey, "sandbox_id", lease.SandboxID)
				return nil
			}); sweepErr != nil {
				return sweepErr
			}
		}
	}

	if err := r.ReapOrphanedE2BSandboxes(ctx); err != nil {
		return err
	}
	return r.ReapOrphanedListedSandboxes(ctx)
}

type e2bV2SandboxItem struct {
	SandboxID string            `json:"sandboxID"`
	State     string            `json:"state"`
	StartedAt string            `json:"startedAt"`
	Metadata  map[string]string `json:"metadata"`
}

// ReapOrphanedE2BSandboxes polls GET /v2/sandboxes?state=running,paused and destroys paused or
// untracked running sandboxes strictly matching this worker environment's metadata.env tag.
func (r *SandboxLeaseReaper) ReapOrphanedE2BSandboxes(ctx context.Context) error {
	if r == nil || r.cfg == nil {
		return nil
	}
	apiKey := strings.TrimSpace(r.cfg.E2BAPIKey)
	if apiKey == "" {
		return nil
	}
	apiURL := resolveReaperE2BEndpoint(r.cfg)
	targetEnv := resolveReaperEnvTag(r.cfg)
	if targetEnv == "" {
		return fmt.Errorf("SandboxLeaseReaper: unable to resolve target environment for orphan filtering")
	}

	var activeIDs map[string]struct{}
	if r.repo != nil {
		ids, err := r.repo.ListActiveExternalIDs(ctx, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("SandboxLeaseReaper: failed loading active leases before v2 sweep: %w", err)
		}
		activeIDs = ids
	}

	items, err := r.listE2BSandboxesV2(ctx, apiURL, apiKey)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	var orphanIDs []string
	orphanStates := make(map[string]string)
	for _, item := range items {
		sbxID := strings.TrimSpace(item.SandboxID)
		if sbxID == "" {
			continue
		}
		itemEnv := normalizeReaperEnvTag(item.Metadata["env"])
		if itemEnv == "" || itemEnv != targetEnv {
			// Strictly isolate by metadata.env so sibling environments or external sandboxes are never deleted.
			continue
		}

		isPaused := strings.EqualFold(strings.TrimSpace(item.State), "paused")
		_, isTrackedActive := activeIDs[sbxID]
		if !isPaused && isTrackedActive {
			continue
		}
		if !isPaused && r.orphanGrace > 0 {
			if startedAt, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(item.StartedAt)); parseErr == nil {
				if now.Sub(startedAt) < r.orphanGrace {
					continue
				}
			}
		}
		stateLabel := "running"
		if isPaused {
			stateLabel = "paused"
		}
		orphanStates[sbxID] = stateLabel
		orphanIDs = append(orphanIDs, sbxID)
	}

	if len(orphanIDs) == 0 {
		return nil
	}

	slog.Warn("SandboxLeaseReaper: reaping env-matched orphaned/paused E2B sandboxes",
		"env", targetEnv,
		"orphan_count", len(orphanIDs),
	)
	var firstErr error
	var errMu sync.Mutex
	var leases []*SandboxLease
	for _, id := range orphanIDs {
		leases = append(leases, &SandboxLease{
			SandboxID:         id,
			ExternalSandboxID: id,
			ProviderName:      "e2b",
		})
	}
	_ = r.processConcurrently(ctx, leases, func(item *SandboxLease) error {
		if delErr := r.deleteE2BSandbox(ctx, apiURL, apiKey, item.SandboxID); delErr != nil {
			slog.Warn("SandboxLeaseReaper: failed deleting orphaned v2 E2B sandbox", "sandbox_id", item.SandboxID, "error", delErr)
			errMu.Lock()
			if firstErr == nil {
				firstErr = delErr
			}
			errMu.Unlock()
		} else {
			telemetry.GetMetrics().RecordSandboxOrphanReaped(targetEnv, orphanStates[item.SandboxID])
		}
		return nil
	})
	return firstErr
}

// ReapOrphanedListedSandboxes polls every registered non-E2B RemoteSandboxLister (InstaBox, Sandscale)
// scoped by metadata.env and removes paused/suspended boxes plus untracked running boxes past orphanGrace.
func (r *SandboxLeaseReaper) ReapOrphanedListedSandboxes(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.killersMu.RLock()
	listers := make([]contracts.RemoteSandboxLister, 0, len(r.providerListers))
	for _, l := range r.providerListers {
		if l != nil {
			listers = append(listers, l)
		}
	}
	r.killersMu.RUnlock()
	if len(listers) == 0 {
		return nil
	}

	targetEnv := resolveReaperEnvTag(r.cfg)
	if targetEnv == "" {
		return nil
	}

	var activeIDs map[string]struct{}
	if r.repo != nil {
		ids, err := r.repo.ListActiveExternalIDs(ctx, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("SandboxLeaseReaper: failed loading active leases before multi-provider sweep: %w", err)
		}
		activeIDs = ids
	}

	now := time.Now().UTC()
	var firstErr error
	for _, lister := range listers {
		items, err := lister.ListRemoteSandboxes(ctx, targetEnv)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			slog.Warn("SandboxLeaseReaper: failed listing remote sandboxes", "provider", lister.ProviderName(), "error", err)
			continue
		}
		var orphanLeases []*SandboxLease
		orphanStates := make(map[string]string)
		for _, item := range items {
			id := strings.TrimSpace(item.ExternalID)
			if id == "" {
				continue
			}
			itemEnv := normalizeReaperEnvTag(item.Metadata["env"])
			if itemEnv == "" || itemEnv != targetEnv {
				continue
			}
			st := strings.ToLower(strings.TrimSpace(item.State))
			isPaused := st == "paused" || st == "suspended" || st == "stopped"
			_, isTrackedActive := activeIDs[id]
			if !isPaused && isTrackedActive {
				continue
			}
			if !isPaused && r.orphanGrace > 0 {
				if startedAt, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(item.StartedAt)); parseErr == nil {
					if now.Sub(startedAt) < r.orphanGrace {
						continue
					}
				}
			}
			stateLabel := "running"
			if isPaused {
				stateLabel = "paused"
			}
			orphanStates[id] = stateLabel
			orphanLeases = append(orphanLeases, &SandboxLease{
				SandboxID:         id,
				ExternalSandboxID: id,
				ProviderName:      lister.ProviderName(),
			})
		}
		if len(orphanLeases) == 0 {
			continue
		}
		_ = r.processConcurrently(ctx, orphanLeases, func(leaseItem *SandboxLease) error {
			if delErr := r.killRemoteSandbox(ctx, leaseItem); delErr != nil {
				slog.Warn("SandboxLeaseReaper: failed deleting orphaned remote sandbox",
					"provider", leaseItem.ProviderName,
					"sandbox_id", leaseItem.ExternalSandboxID,
					"error", delErr,
				)
				if firstErr == nil {
					firstErr = delErr
				}
			} else {
				telemetry.GetMetrics().RecordSandboxOrphanReaped(targetEnv, orphanStates[leaseItem.ExternalSandboxID])
			}
			return nil
		})
	}
	return firstErr
}

func (r *SandboxLeaseReaper) listE2BSandboxesV2(ctx context.Context, apiURL, apiKey string) ([]e2bV2SandboxItem, error) {
	var all []e2bV2SandboxItem
	nextToken := ""
	seenTokens := make(map[string]struct{})

	for page := 0; page < maxReaperListPages; page++ {
		reqURL := fmt.Sprintf("%s/v2/sandboxes?state=running,paused&limit=100", strings.TrimRight(apiURL, "/"))
		if nextToken != "" {
			reqURL += "&nextToken=" + url.QueryEscape(nextToken)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, fmt.Errorf("SandboxLeaseReaper: failed creating v2 list request: %w", err)
		}
		req.Header.Set("X-API-Key", apiKey)
		resp, err := r.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("SandboxLeaseReaper: v2 list request failed: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("SandboxLeaseReaper: reading v2 list response: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("SandboxLeaseReaper: GET /v2/sandboxes returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var pageItems []e2bV2SandboxItem
		if err := json.Unmarshal(body, &pageItems); err != nil {
			return nil, fmt.Errorf("SandboxLeaseReaper: decoding v2 sandbox list: %w", err)
		}
		all = append(all, pageItems...)

		tok := strings.TrimSpace(resp.Header.Get("X-Next-Token"))
		if tok == "" {
			break
		}
		if _, dup := seenTokens[tok]; dup {
			break
		}
		seenTokens[tok] = struct{}{}
		nextToken = tok
	}
	return all, nil
}

func (r *SandboxLeaseReaper) deleteE2BSandbox(ctx context.Context, apiURL, apiKey, sandboxID string) error {
	if r.killFn != nil {
		return r.killFn(ctx, sandboxID)
	}
	delURL := fmt.Sprintf("%s/sandboxes/%s", strings.TrimRight(apiURL, "/"), url.PathEscape(sandboxID))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, delURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", apiKey)
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil
	}
	return fmt.Errorf("unexpected E2B kill status: %d", resp.StatusCode)
}

func resolveReaperE2BEndpoint(cfg *config.Config) string {
	if cfg != nil && strings.TrimSpace(cfg.E2BEndpoint) != "" {
		return strings.TrimRight(strings.TrimSpace(cfg.E2BEndpoint), "/")
	}
	domain := "e2b.dev"
	if cfg != nil && strings.TrimSpace(cfg.E2BDomain) != "" {
		domain = strings.TrimSpace(cfg.E2BDomain)
	}
	return "https://api." + domain
}

func resolveReaperEnvTag(cfg *config.Config) string {
	runtimeEnv := ""
	for _, key := range []string{"APP_ENV", "ENVIRONMENT", "SCANDRIX_ENV", "GO_ENV"} {
		if v := normalizeReaperEnvTag(os.Getenv(key)); v != "" {
			runtimeEnv = v
			break
		}
	}
	cfgEnv := ""
	if cfg != nil {
		cfgEnv = normalizeReaperEnvTag(string(cfg.Environment))
	}
	if contracts.IsProductionLikeEnv() {
		if runtimeEnv == "production" || runtimeEnv == "staging" {
			return runtimeEnv
		}
		if cfgEnv == "production" || cfgEnv == "staging" {
			return cfgEnv
		}
		return ""
	}
	if cfgEnv != "" {
		return cfgEnv
	}
	if runtimeEnv != "" {
		return runtimeEnv
	}
	return "development"
}

func normalizeReaperEnvTag(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "prod", "production":
		return "production"
	case "stage", "staging":
		return "staging"
	case "dev", "development":
		return "development"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// KillIdleSandboxes terminates microVMs whose idle-kill timestamp (kill_at) has elapsed.
func (r *SandboxLeaseReaper) KillIdleSandboxes(ctx context.Context) error {
	now := time.Now().UTC()
	ready, err := r.repo.FindReadyToKill(ctx, now)
	if err != nil {
		return fmt.Errorf("failed querying idle leases: %w", err)
	}

	if len(ready) == 0 {
		return nil
	}

	slog.Info("SandboxLeaseReaper: sweeping idle sandboxes", "idle_count", len(ready))
	return r.processConcurrently(ctx, ready, func(lease *SandboxLease) error {
		if local.IsLocalSandboxPath(lease.SandboxID) {
			return r.cleanupLocalLease(ctx, lease, true)
		}

		if lease.SandboxID != "" {
			if err := r.killRemoteSandbox(ctx, lease); err != nil {
				slog.Warn("SandboxLeaseReaper: failed killing idle remote sandbox; retaining lease row for retry", "sandbox_id", lease.SandboxID, "provider", lease.ProviderName, "error", err)
				return err
			}
		}

		_ = r.repo.Delete(ctx, lease.PrKey)
		slog.Info("SandboxLeaseReaper: killed idle sandbox and removed lease", "pr_key", lease.PrKey, "sandbox_id", lease.SandboxID)
		return nil
	})
}

func (r *SandboxLeaseReaper) cleanupLocalLease(ctx context.Context, lease *SandboxLease, requireLeaseCountZero bool) error {
	if lease.SandboxID == "" || !local.IsLocalSandboxPath(lease.SandboxID) {
		return nil
	}

	current, err := r.repo.FindByPrKey(ctx, lease.PrKey)
	if err != nil || current == nil {
		return nil
	}
	if requireLeaseCountZero && current.LeaseCount > 0 {
		return nil
	}

	// Reset stale in_progress claims older than 5m left by crashed workers
	staleThreshold := time.Now().UTC().Add(-StaleCleanupDuration)
	_ = r.repo.ResetStaleCleanup(ctx, lease.PrKey, staleThreshold)

	claimed, err := r.repo.ClaimCleanup(ctx, lease.PrKey, lease.SandboxID, requireLeaseCountZero)
	if err != nil || claimed == nil {
		return nil
	}

	if cleanErr := local.DeleteLocalSandbox(lease.SandboxID); cleanErr != nil {
		_, _ = r.repo.FailCleanup(ctx, lease.PrKey, lease.SandboxID, cleanErr.Error())
		slog.Warn("SandboxLeaseReaper: local cleanup failed", "pr_key", lease.PrKey, "sandbox_id", lease.SandboxID, "error", cleanErr)
		return cleanErr
	}

	_, _ = r.repo.CompleteCleanup(ctx, lease.PrKey, lease.SandboxID)
	slog.Info("SandboxLeaseReaper: cleaned local sandbox directory", "pr_key", lease.PrKey, "sandbox_id", lease.SandboxID)
	return nil
}

func (r *SandboxLeaseReaper) killRemoteSandbox(ctx context.Context, lease *SandboxLease) error {
	if lease == nil {
		return nil
	}
	targetID := strings.TrimSpace(lease.ExternalSandboxID)
	if targetID == "" {
		targetID = strings.TrimSpace(lease.SandboxID)
	}
	if targetID == "" {
		return nil
	}

	if r.killFn != nil {
		return r.killFn(ctx, targetID)
	}

	provKey := canonicalProviderName(lease.ProviderName)
	if provKey != "" {
		r.killersMu.RLock()
		destroyers := append([]func(ctx context.Context, externalID string) error(nil), r.providerKillers[provKey]...)
		r.killersMu.RUnlock()
		if len(destroyers) > 0 {
			var lastDestroyErr error
			for _, fn := range destroyers {
				if err := fn(ctx, targetID); err == nil {
					return nil
				} else {
					lastDestroyErr = err
				}
			}
			if r.fallbackKillFn != nil {
				if err := r.fallbackKillFn(ctx, lease.SandboxID); err == nil {
					return nil
				}
			}
			return lastDestroyErr
		}
	}

	if r.fallbackKillFn != nil {
		if err := r.fallbackKillFn(ctx, lease.SandboxID); err == nil {
			return nil
		}
		if targetID != lease.SandboxID {
			if err := r.fallbackKillFn(ctx, targetID); err == nil {
				return nil
			}
		}
	}

	if provKey != "" && provKey != "e2b" {
		return fmt.Errorf("no destroyer registered for persisted sandbox provider %q", lease.ProviderName)
	}

	apiURL := resolveReaperE2BEndpoint(r.cfg)
	var keys []string
	if r.cfg != nil {
		if r.cfg.E2BAPIKey != "" {
			keys = append(keys, r.cfg.E2BAPIKey)
		}
		if !contracts.IsProductionLikeEnv() && r.cfg.E2BFallbackAPIKey != "" && r.cfg.E2BFallbackAPIKey != r.cfg.E2BAPIKey {
			keys = append(keys, r.cfg.E2BFallbackAPIKey)
		}
	}
	if len(keys) == 0 {
		return nil
	}

	var lastErr error
	for _, apiKey := range keys {
		if err := r.deleteE2BSandbox(ctx, apiURL, apiKey, targetID); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return lastErr
}

func (r *SandboxLeaseReaper) processConcurrently(
	ctx context.Context,
	leases []*SandboxLease,
	fn func(l *SandboxLease) error,
) error {
	sem := make(chan struct{}, CleanupConcurrency)
	var wg sync.WaitGroup

	for _, l := range leases {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case sem <- struct{}{}:
		}

		wg.Add(1)
		go func(item *SandboxLease) {
			defer wg.Done()
			defer func() { <-sem }()
			_ = fn(item)
		}(l)
	}

	wg.Wait()
	return nil
}

// ═══════════════════════════════════════════════════════════════
// CRON JOB ADAPTERS FOR ScanDrix internal/cron/scheduler.go
// ═══════════════════════════════════════════════════════════════

type ReaperCronJob struct {
	reaper *SandboxLeaseReaper
}

func NewReaperCronJob(reaper *SandboxLeaseReaper) *ReaperCronJob {
	return &ReaperCronJob{reaper: reaper}
}

func (j *ReaperCronJob) Name() string {
	return "SandboxLeaseReaper"
}

func (j *ReaperCronJob) Interval() time.Duration {
	return ReaperInterval
}

func (j *ReaperCronJob) Run(ctx context.Context) error {
	return j.reaper.ReapExpiredLeases(ctx)
}

type IdleKillCronJob struct {
	reaper *SandboxLeaseReaper
}

func NewIdleKillCronJob(reaper *SandboxLeaseReaper) *IdleKillCronJob {
	return &IdleKillCronJob{reaper: reaper}
}

func (j *IdleKillCronJob) Name() string {
	return "SandboxIdleKill"
}

func (j *IdleKillCronJob) Interval() time.Duration {
	return IdleKillInterval
}

func (j *IdleKillCronJob) Run(ctx context.Context) error {
	return j.reaper.KillIdleSandboxes(ctx)
}
