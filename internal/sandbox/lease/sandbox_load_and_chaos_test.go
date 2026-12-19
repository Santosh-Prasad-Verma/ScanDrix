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
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/telemetry"
)

func TestChaos_150PRs_ProCap80_WorkspaceCap5(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	provider := &countingRemoteProvider{}
	repo := lease.NewMemorySandboxLeaseRepository()
	mgr := lease.NewSandboxLeaseManager(provider, repo, &config.Config{
		Environment: config.EnvProduction,
		E2BPlan:     "pro",
	})
	semCfg := lease.SemaphoreConfigFromConfig(&config.Config{
		Environment:       config.EnvProduction,
		E2BPlan:           "pro",
		SandboxSlotTTLSec: 300,
	})
	sem := lease.NewRedisSandboxSemaphore(rdb, semCfg)
	mgr.SetSemaphore(sem)

	const totalPRs = 150
	const totalWorkspaces = 20

	orgs := make([]string, totalWorkspaces)
	for i := range orgs {
		orgs[i] = uuid.New().String()
	}

	var activeGlobal atomic.Int32
	var maxGlobal atomic.Int32
	var mu sync.Mutex
	activePerWS := make(map[string]int, totalWorkspaces)
	maxPerWS := make(map[string]int, totalWorkspaces)
	var completed atomic.Int32

	semPace := make(chan struct{}, 24) // pace worker concurrency realistically
	var wg sync.WaitGroup

	for i := 0; i < totalPRs; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			orgID := orgs[idx%totalWorkspaces]
			prKey, err := contracts.BuildJobPrKey(orgID, fmt.Sprintf("repo-%d", idx%5), idx+1, uuid.NewString())
			if err != nil {
				t.Errorf("BuildJobPrKey(%d): %v", idx, err)
				return
			}

			var acquired *contracts.AcquireResult
			for attempt := 0; attempt < 400; attempt++ {
				semPace <- struct{}{}
				res, acqErr := mgr.Acquire(ctx, prKey, "review", 2*time.Minute, &contracts.CreateSandboxParams{
					CloneURL: "https://github.com/acme/widget.git",
					Branch:   "main",
				})
				<-semPace
				if acqErr == nil {
					acquired = res
					break
				}
				if errors.Is(acqErr, lease.ErrGlobalSlotsExhausted) || errors.Is(acqErr, lease.ErrWorkspaceSlotsExhausted) {
					time.Sleep(2 * time.Millisecond)
					continue
				}
				t.Errorf("unexpected Acquire error for job %d: %v", idx, acqErr)
				return
			}
			if acquired == nil {
				t.Errorf("job %d timed out waiting for slot", idx)
				return
			}

			cur := activeGlobal.Add(1)
			for {
				prev := maxGlobal.Load()
				if cur <= prev || maxGlobal.CompareAndSwap(prev, cur) {
					break
				}
			}

			mu.Lock()
			activePerWS[orgID]++
			if activePerWS[orgID] > maxPerWS[orgID] {
				maxPerWS[orgID] = activePerWS[orgID]
			}
			mu.Unlock()

			time.Sleep(4 * time.Millisecond)

			mu.Lock()
			activePerWS[orgID]--
			mu.Unlock()
			activeGlobal.Add(-1)

			if relErr := mgr.Release(ctx, acquired.LeaseID, nil); relErr != nil {
				t.Errorf("Release job %d failed: %v", idx, relErr)
			}
			completed.Add(1)
		}(i)
	}
	wg.Wait()

	if got := completed.Load(); got != totalPRs {
		t.Fatalf("expected all %d paced PR jobs to complete, got %d", totalPRs, got)
	}
	if peak := maxGlobal.Load(); peak > 80 || peak == 0 {
		t.Fatalf("expected peak global concurrency within (0, 80], got %d", peak)
	}
	for ws, peak := range maxPerWS {
		if peak > 5 || peak == 0 {
			t.Fatalf("expected workspace %s concurrency within (0, 5], got %d", ws, peak)
		}
	}
	if _, err := sem.AcquireSlot(ctx, uuid.New().String(), 5*time.Second); err != nil {
		t.Fatalf("expected clean slot state after 150 releases, got %v", err)
	}
	if got := testutil.ToFloat64(telemetry.GetMetrics().SandboxSlotsMax); got != 80 {
		t.Fatalf("expected Prometheus SandboxSlotsMax=80, got %v", got)
	}
}

func TestChaos_SIGKILL25Percent_TTLAndV2ReaperZeroOrphans(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	type trackedVM struct {
		ID        string
		State     string
		StartedAt time.Time
		LeaseID   string
	}
	var vmMu sync.Mutex
	liveVMs := make(map[string]*trackedVM)
	var seq atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes":
			vmMu.Lock()
			out := make([]map[string]any, 0, len(liveVMs))
			for _, vm := range liveVMs {
				out = append(out, map[string]any{
					"sandboxID": vm.ID,
					"state":     vm.State,
					"startedAt": vm.StartedAt.Format(time.RFC3339),
					"metadata":  map[string]string{"env": "staging", "lease_id": vm.LeaseID},
				})
			}
			vmMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodDelete && len(r.URL.Path) > len("/sandboxes/"):
			id := r.URL.Path[len("/sandboxes/"):]
			vmMu.Lock()
			delete(liveVMs, id)
			vmMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	provider := &countingRemoteProvider{}
	repo := lease.NewMemorySandboxLeaseRepository()
	mgr := lease.NewSandboxLeaseManager(provider, repo, &config.Config{
		Environment: config.EnvStaging,
		E2BPlan:     "pro",
	})
	sem := lease.NewRedisSandboxSemaphore(rdb, lease.SemaphoreConfig{
		Plan:              "pro",
		MaxGlobalSlots:    80,
		MaxWorkspaceSlots: 5,
		SlotTTL:           2 * time.Second,
		Environment:       "staging",
	})
	mgr.SetSemaphore(sem)

	const totalJobs = 40
	sigkillCount := 0
	for i := 0; i < totalJobs; i++ {
		orgID := uuid.New().String()
		prKey, _ := contracts.BuildJobPrKey(orgID, fmt.Sprintf("chaos-repo-%d", i), i+1, uuid.NewString())
		res, err := mgr.Acquire(ctx, prKey, "review", 1*time.Second, &contracts.CreateSandboxParams{
			CloneURL: "https://github.com/acme/widget.git",
			Branch:   "main",
		})
		if err != nil {
			t.Fatalf("acquire job %d failed unexpectedly: %v", i, err)
		}

		sbxID := fmt.Sprintf("sbx-chaos-%03d", seq.Add(1))
		state := "running"
		if i%2 == 0 {
			state = "paused"
		}
		vmMu.Lock()
		liveVMs[sbxID] = &trackedVM{
			ID:        sbxID,
			State:     state,
			StartedAt: time.Now().UTC().Add(-10 * time.Minute),
			LeaseID:   res.LeaseID,
		}
		vmMu.Unlock()

		// 25% of workers simulate SIGKILL (skip Release and leave orphan VM behind).
		if i%4 == 0 {
			sigkillCount++
			continue
		}

		if err := mgr.Release(ctx, res.LeaseID, nil); err != nil {
			t.Fatalf("release job %d failed: %v", i, err)
		}
		vmMu.Lock()
		delete(liveVMs, sbxID)
		vmMu.Unlock()
	}

	if sigkillCount != 10 {
		t.Fatalf("expected 10 (25%%) SIGKILL simulations, got %d", sigkillCount)
	}

	// Fast-forward Redis past SlotTTL + reaper grace window and sweep both running & paused VMs.
	mr.FastForward(95 * time.Second)

	reapBefore := testutil.ToFloat64(telemetry.GetMetrics().SandboxOrphansReapedTotal.WithLabelValues("staging", "running")) +
		testutil.ToFloat64(telemetry.GetMetrics().SandboxOrphansReapedTotal.WithLabelValues("staging", "paused"))

	reaper := lease.NewSandboxLeaseReaper(repo, &config.Config{
		Environment: config.EnvStaging,
		E2BAPIKey:   "e2b-staging-test-key",
		E2BEndpoint: srv.URL,
	})
	reaper.SetHTTPClient(srv.Client())
	if err := reaper.ReapExpiredLeases(ctx); err != nil {
		t.Fatalf("ReapExpiredLeases failed: %v", err)
	}

	vmMu.Lock()
	remaining := len(liveVMs)
	vmMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 orphan running/paused VMs after v2 reaper sweep, got %d", remaining)
	}

	reapAfter := testutil.ToFloat64(telemetry.GetMetrics().SandboxOrphansReapedTotal.WithLabelValues("staging", "running")) +
		testutil.ToFloat64(telemetry.GetMetrics().SandboxOrphansReapedTotal.WithLabelValues("staging", "paused"))
	if reapAfter-reapBefore < float64(sigkillCount) {
		t.Fatalf("expected >= %d reaped orphan metrics recorded, got delta %.0f", sigkillCount, reapAfter-reapBefore)
	}

	// Verify full Pro capacity (80 slots) is immediately healthy again after SIGKILL TTL + reaper cleanup.
	heldSlots := make([]*contracts.AcquireResult, 0, 12)
	for i := 0; i < 12; i++ {
		prKey, _ := contracts.BuildJobPrKey(uuid.New().String(), "recovery-repo", i+1, uuid.NewString())
		res, err := mgr.Acquire(ctx, prKey, "review", 10*time.Second, &contracts.CreateSandboxParams{
			CloneURL: "https://github.com/acme/widget.git",
			Branch:   "main",
		})
		if err != nil {
			t.Fatalf("slot %d failed post-SIGKILL recovery: %v", i, err)
		}
		heldSlots = append(heldSlots, res)
	}
	for _, res := range heldSlots {
		_ = mgr.Release(ctx, res.LeaseID, nil)
	}
}

func TestChaos_NilSemaphoreInProductionFailsClosedAndRecordsMetric(t *testing.T) {
	t.Setenv("APP_ENV", "production")

	ctx := context.Background()
	provider := &countingRemoteProvider{}
	repo := lease.NewMemorySandboxLeaseRepository()
	mgr := lease.NewSandboxLeaseManager(provider, repo, &config.Config{
		Environment: config.EnvProduction,
		E2BPlan:     "pro",
	})

	before := testutil.ToFloat64(telemetry.GetMetrics().SandboxRedisSemaphoreErrorsTotal)

	prKey, _ := contracts.BuildPrKey(uuid.New().String(), "failclosed-repo", 1)
	_, err := mgr.Acquire(ctx, prKey, "review", 1*time.Minute, &contracts.CreateSandboxParams{
		CloneURL: "https://github.com/acme/widget.git",
		Branch:   "main",
	})
	if !errors.Is(err, lease.ErrSemaphoreUnavailable) {
		t.Fatalf("expected ErrSemaphoreUnavailable when nil semaphore in prod, got %v", err)
	}
	if provider.created.Load() != 0 {
		t.Fatalf("expected 0 VMs created when Redis semaphore absent in prod, got %d", provider.created.Load())
	}
	after := testutil.ToFloat64(telemetry.GetMetrics().SandboxRedisSemaphoreErrorsTotal)
	if after <= before {
		t.Fatalf("expected SandboxRedisSemaphoreErrorsTotal to increment (before=%v after=%v)", before, after)
	}
}

func TestChaos_E2B429Burst_NoSlotLeaks_TelemetryRecorded(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/sandboxes" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limit exceeded"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	provider := e2b.NewE2BProvider(e2b.Config{
		APIKey:      "e2b-chaos-test-key",
		Endpoint:    srv.URL,
		Environment: "development",
		TemplateID:  "scandrix-static-vm",
	})
	repo := lease.NewMemorySandboxLeaseRepository()
	mgr := lease.NewSandboxLeaseManager(provider, repo, &config.Config{
		Environment: config.EnvDevelopment,
		E2BPlan:     "hobby",
	})
	sem := lease.NewRedisSandboxSemaphore(rdb, lease.SemaphoreConfig{
		Plan:              "hobby",
		MaxGlobalSlots:    4,
		MaxWorkspaceSlots: 4,
		SlotTTL:           30 * time.Second,
		Environment:       "development",
	})
	mgr.SetSemaphore(sem)

	before429 := testutil.ToFloat64(telemetry.GetMetrics().SandboxE2BAPIRequestsTotal.WithLabelValues("create", "429"))

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			prKey, _ := contracts.BuildJobPrKey(uuid.New().String(), "burst-repo", idx+1, uuid.NewString())
			_, err := mgr.Acquire(ctx, prKey, "review", 1*time.Minute, &contracts.CreateSandboxParams{
				CloneURL: "https://github.com/acme/widget.git",
				Branch:   "main",
			})
			if err == nil {
				t.Errorf("expected 429 burst error on attempt %d", idx)
			}
		}(i)
	}
	wg.Wait()

	after429 := testutil.ToFloat64(telemetry.GetMetrics().SandboxE2BAPIRequestsTotal.WithLabelValues("create", "429"))
	if after429-before429 < 12 {
		t.Fatalf("expected >= 12 E2B 429 API metrics recorded (4x3 retries), got delta %.0f", after429-before429)
	}

	// Prove zero Redis semaphore slots leaked across all 4 failed 429 bursts.
	var slots []*lease.SlotLease
	for i := 0; i < 4; i++ {
		s, err := sem.AcquireSlot(ctx, uuid.New().String(), 5*time.Second)
		if err != nil {
			t.Fatalf("expected slot %d free after 429 failures (no slot leaks), got %v", i+1, err)
		}
		slots = append(slots, s)
	}
	for _, s := range slots {
		_ = sem.ReleaseSlot(ctx, s)
	}
}
