package lease_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/lease"
)

type countingSandboxInstance struct {
	id         uuid.UUID
	externalID string
}

func (s *countingSandboxInstance) GetID() uuid.UUID               { return s.id }
func (s *countingSandboxInstance) GetTier() contracts.SandboxTier { return contracts.TierMicroVM }
func (s *countingSandboxInstance) GetRepoDir() string             { return "/home/user/repo" }
func (s *countingSandboxInstance) GetBaseBranch() string          { return "main" }
func (s *countingSandboxInstance) ProviderName() string           { return "e2b" }
func (s *countingSandboxInstance) ExternalSandboxID() string      { return s.externalID }
func (s *countingSandboxInstance) RemoteCommands() contracts.RemoteCommands {
	return nil
}
func (s *countingSandboxInstance) Run(context.Context, string, map[string]string, time.Duration) (*contracts.SandboxRunResult, error) {
	return &contracts.SandboxRunResult{}, nil
}
func (s *countingSandboxInstance) ReadFile(string) ([]byte, error) { return nil, nil }
func (s *countingSandboxInstance) WriteFile(string, []byte) error  { return nil }
func (s *countingSandboxInstance) Cleanup(context.Context) error   { return nil }
func (s *countingSandboxInstance) Destroy(context.Context) error   { return nil }
func (s *countingSandboxInstance) RunCommand(context.Context, contracts.CommandRequest) (*contracts.CommandResult, error) {
	return &contracts.CommandResult{}, nil
}

type countingRemoteProvider struct {
	created atomic.Int32
	mu      sync.Mutex
	leases  []string
}

func (p *countingRemoteProvider) IsAvailable() bool    { return true }
func (p *countingRemoteProvider) ProviderName() string { return "e2b" }
func (p *countingRemoteProvider) CreateSandboxWithRepo(_ context.Context, params contracts.CreateSandboxParams) (contracts.SandboxInstance, error) {
	n := p.created.Add(1)
	if lid := params.SandboxMetadata["lease_id"]; lid != "" {
		p.mu.Lock()
		p.leases = append(p.leases, lid)
		p.mu.Unlock()
	}
	return &countingSandboxInstance{
		id:         uuid.New(),
		externalID: fmt.Sprintf("sbx-created-%d-%s", n, uuid.NewString()[:8]),
	}, nil
}

func TestSemaphorePlanDefaults_Hobby8AndPro80(t *testing.T) {
	hobbySem := lease.NewRedisSandboxSemaphore(nil, lease.SemaphoreConfigFromConfig(&config.Config{
		Environment: config.EnvDevelopment,
		E2BPlan:     "hobby",
	}))
	if hobbySem.MaxGlobalSlots() != 8 || hobbySem.MaxWorkspaceSlots() != 5 {
		t.Fatalf("expected hobby=8 / ws=5, got %d / %d", hobbySem.MaxGlobalSlots(), hobbySem.MaxWorkspaceSlots())
	}

	proSem := lease.NewRedisSandboxSemaphore(nil, lease.SemaphoreConfigFromConfig(&config.Config{
		Environment: config.EnvProduction,
		E2BPlan:     "pro",
	}))
	if proSem.MaxGlobalSlots() != 80 || proSem.MaxWorkspaceSlots() != 5 {
		t.Fatalf("expected pro=80 / ws=5, got %d / %d", proSem.MaxGlobalSlots(), proSem.MaxWorkspaceSlots())
	}

	defaultSem := lease.NewRedisSandboxSemaphore(nil, lease.SemaphoreConfigFromConfig(nil))
	if defaultSem.MaxGlobalSlots() != 8 {
		t.Fatalf("expected nil config to fail-safe to Hobby cap 8, got %d", defaultSem.MaxGlobalSlots())
	}
}

func TestLeaseManager_RedisOutageSpawnsZeroVMs(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	// Simulate total Redis outage
	mr.Close()

	provider := &countingRemoteProvider{}
	repo := lease.NewMemorySandboxLeaseRepository()
	mgr := lease.NewSandboxLeaseManager(provider, repo, nil)
	mgr.SetSemaphore(lease.NewRedisSandboxSemaphore(rdb, lease.SemaphoreConfigFromConfig(&config.Config{
		E2BPlan:     "hobby",
		Environment: config.EnvProduction,
	})))

	orgID := uuid.New().String()
	prKey, _ := contracts.BuildPrKey(orgID, "repo-outage", 11)
	_, err := mgr.Acquire(ctx, prKey, "review", 10*time.Minute, &contracts.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "main",
	})
	if !errors.Is(err, lease.ErrSemaphoreUnavailable) {
		t.Fatalf("expected ErrSemaphoreUnavailable on Redis outage, got %v", err)
	}
	if provider.created.Load() != 0 {
		t.Fatalf("expected 0 VMs created during Redis outage, got %d", provider.created.Load())
	}

	// Production-like env without a semaphore configured must also spawn 0 VMs.
	t.Setenv("APP_ENV", "production")
	noSemMgr := lease.NewSandboxLeaseManager(provider, repo, &config.Config{Environment: config.EnvProduction})
	_, err = noSemMgr.Acquire(ctx, prKey, "review", 10*time.Minute, &contracts.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "main",
	})
	if !errors.Is(err, lease.ErrSemaphoreUnavailable) {
		t.Fatalf("expected ErrSemaphoreUnavailable in prod without Redis semaphore, got %v", err)
	}
	if provider.created.Load() != 0 {
		t.Fatalf("expected 0 VMs created in prod without Redis semaphore, got %d", provider.created.Load())
	}

	// Nil Redis client attached directly must also fail closed cleanly.
	nilRdbMgr := lease.NewSandboxLeaseManager(provider, repo, nil)
	nilRdbMgr.SetSemaphore(lease.NewRedisSandboxSemaphore(nil, lease.SemaphoreConfig{Plan: "hobby"}))
	if _, err := nilRdbMgr.Acquire(ctx, prKey, "review", 0, &contracts.CreateSandboxParams{}); !errors.Is(err, lease.ErrSemaphoreUnavailable) {
		t.Fatalf("expected ErrSemaphoreUnavailable on nil Redis client, got %v", err)
	}
	if provider.created.Load() != 0 {
		t.Fatalf("expected 0 VMs created with nil Redis client, got %d", provider.created.Load())
	}
}

func TestLeaseManager_10ParallelJobsPerWorkspaceCapAt5AndHobby8AndPrKeyNeverShared(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	provider := &countingRemoteProvider{}
	repo := lease.NewMemorySandboxLeaseRepository()
	mgr := lease.NewSandboxLeaseManager(provider, repo, nil)
	mgr.SetSemaphore(lease.NewRedisSandboxSemaphore(rdb, lease.SemaphoreConfig{
		Plan:              "hobby", // 8 global slots, 5 per workspace
		MaxWorkspaceSlots: 5,
		SlotTTL:           5 * time.Minute,
		Environment:       "staging",
	}))

	sameWS := uuid.New().String()
	sharedPrKey, _ := contracts.BuildPrKey(sameWS, "hot-repo", 77)

	const totalJobs = 10
	var wg sync.WaitGroup
	var mu sync.Mutex
	var succeeded []*contracts.AcquireResult
	var wsExhausted atomic.Int32
	var otherErrs []error

	for i := 0; i < totalJobs; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := mgr.Acquire(ctx, sharedPrKey, fmt.Sprintf("review-%d", idx), 5*time.Minute, &contracts.CreateSandboxParams{
				CloneURL: "https://github.com/acme/repo.git",
				Branch:   "main",
			})
			if err != nil {
				if errors.Is(err, lease.ErrWorkspaceSlotsExhausted) {
					wsExhausted.Add(1)
				} else {
					mu.Lock()
					otherErrs = append(otherErrs, err)
					mu.Unlock()
				}
				return
			}
			mu.Lock()
			succeeded = append(succeeded, res)
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	if len(otherErrs) > 0 {
		t.Fatalf("unexpected non-cap errors: %v", otherErrs)
	}
	if len(succeeded) != 5 {
		t.Fatalf("expected 5 parallel jobs for 1 workspace to succeed, got %d (wsExhausted=%d)", len(succeeded), wsExhausted.Load())
	}
	if wsExhausted.Load() != 5 {
		t.Fatalf("expected 5 workspace-capped rejections, got %d", wsExhausted.Load())
	}
	if provider.created.Load() != 5 {
		t.Fatalf("expected 5 isolated VMs created (1 per admitted slot), got %d", provider.created.Load())
	}

	// Prove prKey was never shared: all 5 SandboxIDs & LeaseIDs must be unique and WasCreated=true
	seenSbx := make(map[string]struct{}, 5)
	seenLeases := make(map[string]struct{}, 5)
	for _, res := range succeeded {
		if !res.WasCreated {
			t.Fatalf("expected every isolated Acquire to report WasCreated=true, got false on %s", res.SandboxID)
		}
		if _, dup := seenSbx[res.SandboxID]; dup {
			t.Fatalf("duplicate SandboxID %s: prKey shared across parallel jobs", res.SandboxID)
		}
		if _, dup := seenLeases[res.LeaseID]; dup {
			t.Fatalf("duplicate LeaseID %s", res.LeaseID)
		}
		seenSbx[res.SandboxID] = struct{}{}
		seenLeases[res.LeaseID] = struct{}{}
	}

	// Release 2 slots on sameWS -> 2 more from sameWS can acquire while total held remains 5
	_ = mgr.Release(ctx, succeeded[0].LeaseID, nil)
	_ = mgr.Release(ctx, succeeded[1].LeaseID, nil)
	r6, err := mgr.Acquire(ctx, sharedPrKey, "review-6", 5*time.Minute, &contracts.CreateSandboxParams{CloneURL: "https://github.com/acme/repo.git", Branch: "main"})
	if err != nil {
		t.Fatalf("expected freed slot re-acquire to succeed, got %v", err)
	}
	r7, err := mgr.Acquire(ctx, sharedPrKey, "review-7", 5*time.Minute, &contracts.CreateSandboxParams{CloneURL: "https://github.com/acme/repo.git", Branch: "main"})
	if err != nil {
		t.Fatalf("expected second freed slot re-acquire to succeed, got %v", err)
	}

	// Across distinct workspaces, Hobby ceiling stops at 8 global slots (already holding 5 on sameWS)
	otherWS := uuid.New().String()
	var globalHeld []*contracts.AcquireResult
	for i := 0; i < 4; i++ {
		k, _ := contracts.BuildPrKey(otherWS, "repo", i+1)
		res, gErr := mgr.Acquire(ctx, k, "review", 5*time.Minute, &contracts.CreateSandboxParams{CloneURL: "https://github.com/acme/repo.git", Branch: "main"})
		if i < 3 {
			if gErr != nil {
				t.Fatalf("expected global slot %d/8 to succeed, got %v", 5+i+1, gErr)
			}
			globalHeld = append(globalHeld, res)
		} else if !errors.Is(gErr, lease.ErrGlobalSlotsExhausted) {
			t.Fatalf("expected ErrGlobalSlotsExhausted on 9th Hobby slot, got %v", gErr)
		}
	}

	// Clean up held slots
	for _, r := range append(succeeded[2:], append([]*contracts.AcquireResult{r6, r7}, globalHeld...)...) {
		_ = mgr.Release(ctx, r.LeaseID, nil)
	}
}

func TestLeaseManager_SIGKILLSlotExpiresCleanly(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	provider := &countingRemoteProvider{}
	repo := lease.NewMemorySandboxLeaseRepository()
	mgr := lease.NewSandboxLeaseManager(provider, repo, nil)
	mgr.SetSemaphore(lease.NewRedisSandboxSemaphore(rdb, lease.SemaphoreConfig{
		Plan:              "hobby",
		MaxGlobalSlots:    2,
		MaxWorkspaceSlots: 2,
		SlotTTL:           2 * time.Second,
		Environment:       "staging",
	}))

	orgID := uuid.New().String()
	// Worker acquires 2 slots and simulates SIGKILL (never calls Release).
	for i := 0; i < 2; i++ {
		k, _ := contracts.BuildPrKey(orgID, "sigkill-repo", i+1)
		if _, err := mgr.Acquire(ctx, k, "review", 1*time.Second, &contracts.CreateSandboxParams{CloneURL: "https://github.com/acme/repo.git", Branch: "main"}); err != nil {
			t.Fatalf("acquire %d failed: %v", i, err)
		}
	}

	// Third acquire immediately blocks at global cap
	k3, _ := contracts.BuildPrKey(orgID, "sigkill-repo", 3)
	if _, err := mgr.Acquire(ctx, k3, "review", 0, &contracts.CreateSandboxParams{CloneURL: "https://github.com/acme/repo.git", Branch: "main"}); err == nil {
		t.Fatal("expected capacity rejection before SIGKILL slot expiry")
	}

	// Simulate worker outage exceeding slot TTL (FastForward expires Redis PX token keys cleanly)
	mr.FastForward(95 * time.Second)

	res, err := mgr.Acquire(ctx, k3, "review", 0, &contracts.CreateSandboxParams{CloneURL: "https://github.com/acme/repo.git", Branch: "main"})
	if err != nil {
		t.Fatalf("expected SIGKILL-orphaned slots to expire cleanly and allow re-acquire, got %v", err)
	}
	_ = mgr.Release(ctx, res.LeaseID, nil)
}

func TestSandboxLeaseReaper_V2PollsRunningAndPausedScopedByEnv(t *testing.T) {
	ctx := context.Background()
	repo := lease.NewMemorySandboxLeaseRepository()

	// Active tracked lease on production (must NOT be reaped while running & unexpired)
	orgID := uuid.New().String()
	activePrKey, _ := contracts.BuildJobPrKey(orgID, "active-repo", 1, uuid.NewString())
	_, _ = repo.UpsertAcquire(ctx, activePrKey, 30*time.Minute, "review")
	_ = repo.UpdateReadyWithProvider(ctx, activePrKey, "sbx-prod-active", "e2b", "sbx-prod-active")

	var mu sync.Mutex
	var listQueries []string
	var deletedIDs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes":
			mu.Lock()
			listQueries = append(listQueries, r.URL.RawQuery)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("nextToken") == "" {
				w.Header().Set("X-Next-Token", "page-2")
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"sandboxID": "sbx-prod-active",
						"state":     "running",
						"startedAt": time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339),
						"metadata":  map[string]string{"env": "production", "lease_id": "l-active"},
					},
					{
						"sandboxID": "sbx-prod-orphan-running",
						"state":     "running",
						"startedAt": time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339),
						"metadata":  map[string]string{"env": "production", "lease_id": "l-orphan"},
					},
					{
						"sandboxID": "sbx-prod-too-fresh",
						"state":     "running",
						"startedAt": time.Now().UTC().Add(-10 * time.Second).Format(time.RFC3339),
						"metadata":  map[string]string{"env": "production", "lease_id": "l-booting"},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"sandboxID": "sbx-prod-paused",
					"state":     "paused",
					"startedAt": time.Now().UTC().Add(-1 * time.Minute).Format(time.RFC3339),
					"metadata":  map[string]string{"env": "production", "lease_id": "l-paused"},
				},
				{
					"sandboxID": "sbx-staging-orphan",
					"state":     "paused",
					"startedAt": time.Now().UTC().Add(-30 * time.Minute).Format(time.RFC3339),
					"metadata":  map[string]string{"env": "staging", "lease_id": "l-stg"},
				},
				{
					"sandboxID": "sbx-untagged-external",
					"state":     "running",
					"startedAt": time.Now().UTC().Add(-30 * time.Minute).Format(time.RFC3339),
					"metadata":  map[string]string{},
				},
			})

		case r.Method == http.MethodDelete && len(r.URL.Path) > len("/sandboxes/"):
			id := r.URL.Path[len("/sandboxes/"):]
			mu.Lock()
			deletedIDs = append(deletedIDs, id)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		Environment: config.EnvProduction,
		E2BAPIKey:   "e2b-prod-test-key",
		E2BEndpoint: srv.URL,
	}
	reaper := lease.NewSandboxLeaseReaper(repo, cfg)
	reaper.SetHTTPClient(srv.Client())

	if err := reaper.ReapExpiredLeases(ctx); err != nil {
		t.Fatalf("ReapExpiredLeases failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(listQueries) != 2 || listQueries[0] != "state=running,paused&limit=100" {
		t.Fatalf("expected non-exploded paginated GET /v2/sandboxes?state=running,paused, got %v", listQueries)
	}

	deletedSet := make(map[string]bool, len(deletedIDs))
	for _, id := range deletedIDs {
		deletedSet[id] = true
	}
	if !deletedSet["sbx-prod-orphan-running"] {
		t.Fatalf("expected sbx-prod-orphan-running to be deleted, got deleted=%v", deletedIDs)
	}
	if !deletedSet["sbx-prod-paused"] {
		t.Fatalf("expected sbx-prod-paused to be deleted, got deleted=%v", deletedIDs)
	}
	for _, keepID := range []string{"sbx-prod-active", "sbx-prod-too-fresh", "sbx-staging-orphan", "sbx-untagged-external"} {
		if deletedSet[keepID] {
			t.Fatalf("expected %s NOT to be deleted, got deleted=%v", keepID, deletedIDs)
		}
	}
}
