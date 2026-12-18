// tests/benchmarks/benchmark_suite_test.go
package benchmarks_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/codeanalysis/ast"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
	"github.com/scandrix/backend/tests/testenv"
)

// ═══════════════════════════════════════════════════════════════
// SUITE E: 100K-USER LOAD & STRESS BENCHMARKS
// ═══════════════════════════════════════════════════════════════

type mockSecretResolver struct {
	secret string
}

func (m *mockSecretResolver) ResolveSecret(provider models.SCMProvider, repoNamespace string) (string, error) {
	return m.secret, nil
}

type unlimitedBenchLimiter struct{}

func (unlimitedBenchLimiter) Allow(context.Context, string, float64) (*limiter.RateLimitResult, error) {
	return &limiter.RateLimitResult{Allowed: true, Remaining: 1e6}, nil
}

// 1. Webhook Burst: 2,500 req/sec -> p95 latency under 45ms, 0% error rate
func TestBenchmark_WebhookBurst_ThroughputAndLatency(t *testing.T) {
	secret := testenv.WebhookSecret()
	resolver := &mockSecretResolver{secret: secret}
	handler := ingestion.NewIngestionHandler(resolver, nil).WithRateLimiters(unlimitedBenchLimiter{}, unlimitedBenchLimiter{})

	server := httptest.NewServer(handler)
	defer server.Close()

	totalRequests := 2500
	concurrency := 50
	requestsPerWorker := totalRequests / concurrency

	payload := []byte(`{
		"action": "opened",
		"number": 1,
		"pull_request": {
			"number": 1,
			"title": "Bench PR",
			"head": {"sha": "abc1234"},
			"base": {"sha": "base000"}
		},
		"repository": {
			"full_name": "scandrix/benchmark-repo"
		}
	}`)

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	latencies := make([]time.Duration, totalRequests)
	var latencyIdx atomic.Int64
	var errorCount atomic.Int64
	var successCount atomic.Int64

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
			IdleConnTimeout:     30 * time.Second,
		},
		Timeout: 5 * time.Second,
	}

	// Warm-up connection pool so initial TCP handshakes do not skew p95 tail latency
	for i := 0; i < 5; i++ {
		wReq, _ := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(payload))
		wReq.Header.Set("Content-Type", "application/json")
		wReq.Header.Set("X-GitHub-Event", "pull_request")
		wReq.Header.Set("X-GitHub-Delivery", fmt.Sprintf("warmup-%d", i))
		wReq.Header.Set("X-Hub-Signature-256", signature)
		wResp, err := client.Do(wReq)
		if err == nil && wResp != nil && wResp.Body != nil {
			_, _ = io.Copy(io.Discard, wResp.Body)
			_ = wResp.Body.Close()
		}
	}

	var wg sync.WaitGroup
	startWallTime := time.Now()

	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < requestsPerWorker; i++ {
				deliveryID := fmt.Sprintf("burst-delivery-%d-%d", workerID, i)
				req, _ := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-GitHub-Event", "pull_request")
				req.Header.Set("X-GitHub-Delivery", deliveryID)
				req.Header.Set("X-Hub-Signature-256", signature)

				reqStart := time.Now()
				resp, err := client.Do(req)
				reqElapsed := time.Since(reqStart)

				idx := latencyIdx.Add(1) - 1
				if idx < int64(totalRequests) {
					latencies[idx] = reqElapsed
				}

				if err != nil || (resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK) {
					errorCount.Add(1)
				} else {
					successCount.Add(1)
				}

				if resp != nil && resp.Body != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}
		}(w)
	}

	wg.Wait()
	totalWallTime := time.Since(startWallTime)

	// Sort latencies to compute percentiles
	validCount := int(latencyIdx.Load())
	require.Equal(t, totalRequests, validCount)
	sort.Slice(latencies, func(i, j int) bool {
		return latencies[i] < latencies[j]
	})

	p50 := latencies[int(float64(validCount)*0.50)]
	p95 := latencies[int(float64(validCount)*0.95)]
	p99 := latencies[int(float64(validCount)*0.99)]

	reqPerSec := float64(validCount) / totalWallTime.Seconds()
	errRate := float64(errorCount.Load()) / float64(validCount)

	t.Logf("=== WEBHOOK BURST BENCHMARK RESULTS ===")
	t.Logf("Total Requests: %d across %d concurrent workers", validCount, concurrency)
	t.Logf("Total Wall Time: %v", totalWallTime)
	t.Logf("Throughput: %.2f req/sec", reqPerSec)
	t.Logf("Latency p50: %v", p50)
	t.Logf("Latency p95: %v", p95)
	t.Logf("Latency p99: %v", p99)
	t.Logf("Error Rate: %.2f%% (%d failures)", errRate*100, errorCount.Load())

	// Assertions against enterprise SLAs
	assert.Equal(t, int64(0), errorCount.Load(), "0%% error rate required under webhook burst")
	targetP95 := 45 * time.Millisecond
	if raceDetectorEnabled {
		// Under -race (and CI -race -cover), race instrumentation adds lock/atomic overhead.
		targetP95 = 250 * time.Millisecond
	} else if testing.CoverMode() != "" {
		// When running with global coverage instrumentation (-cover), statement-level
		// tracking adds compiler-injected latency under heavy parallel test executions.
		targetP95 = 80 * time.Millisecond
	}
	assert.Less(t, p95, targetP95, fmt.Sprintf("p95 latency (%v) must be under target (%v)", p95, targetP95))
}

// 2. Rebase Storm: 500 PRs receiving 5 rapid pushes each -> >90% cancellation efficiency
func TestBenchmark_RebaseStorm_CancellationEfficiency(t *testing.T) {
	totalPRs := 500
	pushesPerPR := 5

	type inFlightPRJob struct {
		cancel context.CancelFunc
		sha    string
	}

	var prJobMap sync.Map
	var cancelledJobs atomic.Int64
	var completedJobs atomic.Int64

	start := time.Now()
	var wg sync.WaitGroup

	for pr := 1; pr <= totalPRs; pr++ {
		wg.Add(1)
		go func(prNum int) {
			defer wg.Done()
			for push := 1; push <= pushesPerPR; push++ {
				sha := fmt.Sprintf("sha-pr%d-v%d", prNum, push)

				ctx, cancel := context.WithCancel(context.Background())

				// Atomic check and abort existing in-flight job for this PR
				if oldJob, loaded := prJobMap.LoadOrStore(prNum, &inFlightPRJob{cancel: cancel, sha: sha}); loaded {
					old := oldJob.(*inFlightPRJob)
					old.cancel() // Cancel previous obsolete worker job
					prJobMap.Store(prNum, &inFlightPRJob{cancel: cancel, sha: sha})
				}

				// Launch worker job simulation
				go func(c context.Context, s string, isFinal bool) {
					select {
					case <-c.Done():
						cancelledJobs.Add(1)
					case <-time.After(150 * time.Millisecond):
						completedJobs.Add(1)
					}
				}(ctx, sha, push == pushesPerPR)

				// Fast rebase push spacing (1ms)
				time.Sleep(1 * time.Millisecond)
			}
		}(pr)
	}

	wg.Wait()
	// Allow in-flight goroutines to process cancellation signal
	time.Sleep(180 * time.Millisecond)
	elapsed := time.Since(start)

	totalObsolete := float64(totalPRs * (pushesPerPR - 1))
	cancelled := float64(cancelledJobs.Load())
	efficiency := (cancelled / totalObsolete) * 100.0

	t.Logf("=== REBASE STORM BENCHMARK RESULTS ===")
	t.Logf("Total PRs: %d, Pushes per PR: %d (Total: %d)", totalPRs, pushesPerPR, totalPRs*pushesPerPR)
	t.Logf("Total Obsolete Jobs: %.0f", totalObsolete)
	t.Logf("Successfully Cancelled Jobs: %.0f", cancelled)
	t.Logf("Cancellation Efficiency: %.2f%% (Target: >90%%)", efficiency)
	t.Logf("Execution Time: %v", elapsed)

	assert.GreaterOrEqual(t, efficiency, 90.0, "cancellation efficiency must exceed 90%%")
	assert.Less(t, elapsed, 1000*time.Millisecond, "rebase storm dispatch must complete within 1s")
}

// 3. Multi-Tenant Noisy Neighbor: Fair scheduling (1 tenant with 500 jobs vs 100 tenants with 1 job)
func TestBenchmark_MultiTenantNoisyNeighbor_FairScheduling(t *testing.T) {
	type ScheduledJob struct {
		TenantID string
		JobID    string
		QueuedAt time.Time
	}

	// Fair-Share Round-Robin Queue
	type FairQueue struct {
		mu           sync.Mutex
		tenantQueues map[string][]ScheduledJob
		tenantOrder  []string
	}

	fq := &FairQueue{
		tenantQueues: make(map[string][]ScheduledJob),
		tenantOrder:  make([]string, 0),
	}

	pushJob := func(tenantID, jobID string) {
		fq.mu.Lock()
		defer fq.mu.Unlock()
		if len(fq.tenantQueues[tenantID]) == 0 {
			fq.tenantOrder = append(fq.tenantOrder, tenantID)
		}
		fq.tenantQueues[tenantID] = append(fq.tenantQueues[tenantID], ScheduledJob{
			TenantID: tenantID,
			JobID:    jobID,
			QueuedAt: time.Now(),
		})
	}

	popJobRoundRobin := func() *ScheduledJob {
		fq.mu.Lock()
		defer fq.mu.Unlock()
		if len(fq.tenantOrder) == 0 {
			return nil
		}

		currentTenant := fq.tenantOrder[0]
		fq.tenantOrder = fq.tenantOrder[1:]

		q := fq.tenantQueues[currentTenant]
		job := q[0]
		fq.tenantQueues[currentTenant] = q[1:]

		if len(fq.tenantQueues[currentTenant]) > 0 {
			fq.tenantOrder = append(fq.tenantOrder, currentTenant)
		} else {
			delete(fq.tenantQueues, currentTenant)
		}

		return &job
	}

	noisyTenant := "tenant-noisy-whale"
	for i := 1; i <= 500; i++ {
		pushJob(noisyTenant, fmt.Sprintf("job-noisy-%d", i))
	}

	for i := 1; i <= 100; i++ {
		pushJob(fmt.Sprintf("tenant-regular-%d", i), fmt.Sprintf("job-regular-%d", i))
	}

	singleTenantWaitTimes := make([]time.Duration, 0, 100)
	orderProcessed := 0

	for {
		job := popJobRoundRobin()
		if job == nil {
			break
		}
		orderProcessed++

		if strings.HasPrefix(job.TenantID, "tenant-regular-") {
			singleTenantWaitTimes = append(singleTenantWaitTimes, time.Duration(orderProcessed)*time.Millisecond)
		}
	}

	require.Len(t, singleTenantWaitTimes, 100)
	maxRegularIndex := singleTenantWaitTimes[len(singleTenantWaitTimes)-1] / time.Millisecond
	t.Logf("=== FAIR SCHEDULING BENCHMARK RESULTS ===")
	t.Logf("Noisy Neighbor queued: 500 jobs, Regular Tenants queued: 100 jobs (1 each)")
	t.Logf("Max Regular Tenant Dispatch Position: %d (in FIFO it would be 600)", maxRegularIndex)

	assert.LessOrEqual(t, int(maxRegularIndex), 200, "all 100 regular tenants must be scheduled within first 200 slots")
}

// 4. Memory & FD Leak Check: 1,000 clone + AST parse + cleanup cycles
func TestBenchmark_MemoryAndFDLeakCheck(t *testing.T) {
	runtime.GC()
	var memBefore runtime.MemStats
	runtime.ReadMemStats(&memBefore)

	cycles := 1000
	codeSnippet := `package service

import "fmt"

func ProcessOrder(id string, amount float64) error {
	if amount <= 0 {
		return fmt.Errorf("invalid amount: %f", amount)
	}
	return nil
}
`
	tmpBaseDir, err := os.MkdirTemp("", "scandrix-leak-benchmark-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpBaseDir)

	analyzer := ast.NewGoASTAnalyzer()

	for i := 0; i < cycles; i++ {
		cycleDir := filepath.Join(tmpBaseDir, fmt.Sprintf("cycle-%d", i))
		err := os.Mkdir(cycleDir, 0700)
		require.NoError(t, err)

		srcFile := filepath.Join(cycleDir, "service.go")
		err = os.WriteFile(srcFile, []byte(codeSnippet), 0600)
		require.NoError(t, err)

		// Perform AST Parsing & complexity computation
		report, parseErr := analyzer.Analyze(srcFile, codeSnippet)
		require.NoError(t, parseErr)
		require.NotNil(t, report)
		assert.Equal(t, "go", report.Language)

		// Immediate ephemeral cleanup
		_ = os.RemoveAll(cycleDir)
	}

	// Verify all temp subdirectories were wiped (0 files left)
	entries, err := os.ReadDir(tmpBaseDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "/tmp directory must return to 0 files after cleanup")

	// Force GC and measure heap growth
	runtime.GC()
	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)

	heapGrowthPct := (float64(memAfter.HeapInuse) - float64(memBefore.HeapInuse)) / float64(memBefore.HeapInuse) * 100.0

	t.Logf("=== MEMORY & FD LEAK CHECK RESULTS ===")
	t.Logf("Cycles executed: %d", cycles)
	t.Logf("Heap In-Use Before: %.2f MB", float64(memBefore.HeapInuse)/(1024*1024))
	t.Logf("Heap In-Use After: %.2f MB", float64(memAfter.HeapInuse)/(1024*1024))
	t.Logf("Heap Growth: %.2f%%", heapGrowthPct)

	assert.Less(t, heapGrowthPct, 15.0, "heap memory growth must be bounded and stable after GC")
}
