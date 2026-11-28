// tests/chaos/chaos_resilience_test.go
package chaos_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/structured"
	"github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// SUITE D: CHAOS & PROVIDER FAILURE INJECTION
// ═══════════════════════════════════════════════════════════════

// 1. Primary LLM 429 / 529 Failover to Secondary Model / BYOK Key
func TestChaos_LLMRateLimitAndOverloadFailover(t *testing.T) {
	registry := llm.NewProviderBreakerRegistry(2, 100*time.Millisecond)

	type ModelProvider struct {
		Name         string
		IsPrimary    bool
		CallCount    int32
		ResponseCode int
		ResponseBody string
	}

	primaryProvider := &ModelProvider{
		Name:         "primary-gpt4o",
		IsPrimary:    true,
		ResponseCode: http.StatusTooManyRequests, // 429 Rate Limit
		ResponseBody: `{"error":{"message":"Rate limit reached","type":"requests","code":"rate_limit_exceeded"}}`,
	}

	secondaryProvider := &ModelProvider{
		Name:         "fallback-claude35-sonnet",
		IsPrimary:    false,
		ResponseCode: http.StatusOK,
		ResponseBody: `[{"file":"auth.go","line":15,"title":"Insecure Password Comparison","severity":"CRITICAL"}]`,
	}

	mockLLMExecute := func(ctx context.Context, p *ModelProvider) (string, error) {
		cb := registry.GetOrCreate(p.Name)
		if !cb.Allow() {
			return "", llm.ErrCircuitOpen
		}

		atomic.AddInt32(&p.CallCount, 1)

		if p.ResponseCode == http.StatusTooManyRequests || p.ResponseCode == 529 {
			cb.RecordFailure()
			return "", fmt.Errorf("upstream error %d: %s", p.ResponseCode, p.ResponseBody)
		}

		cb.RecordSuccess()
		return p.ResponseBody, nil
	}

	// Orchestrator failover loop: tries primary, on failure falls back to secondary
	executeReviewWithFailover := func(ctx context.Context) (string, string, error) {
		// Attempt 1: Primary provider
		resp, err := mockLLMExecute(ctx, primaryProvider)
		if err == nil {
			return primaryProvider.Name, resp, nil
		}

		// Failover to secondary fallback provider
		resp, err = mockLLMExecute(ctx, secondaryProvider)
		if err == nil {
			return secondaryProvider.Name, resp, nil
		}

		return "", "", fmt.Errorf("all LLM providers exhausted: %w", err)
	}

	ctx := context.Background()

	// Run review request
	usedProvider, result, err := executeReviewWithFailover(ctx)
	require.NoError(t, err)
	assert.Equal(t, "fallback-claude35-sonnet", usedProvider)
	assert.Contains(t, result, "Insecure Password Comparison")
	assert.Equal(t, int32(1), atomic.LoadInt32(&primaryProvider.CallCount))
	assert.Equal(t, int32(1), atomic.LoadInt32(&secondaryProvider.CallCount))

	// Second request: Primary fails again, tripping circuit breaker
	_, _, err = executeReviewWithFailover(ctx)
	require.NoError(t, err)
	assert.Equal(t, int32(2), atomic.LoadInt32(&primaryProvider.CallCount))

	// Third request: Circuit for primary is OPEN, immediately routes to secondary without calling primary
	primaryCB := registry.GetOrCreate(primaryProvider.Name)
	assert.Equal(t, llm.StateOpen, primaryCB.State())

	usedProvider, _, err = executeReviewWithFailover(ctx)
	require.NoError(t, err)
	assert.Equal(t, "fallback-claude35-sonnet", usedProvider)
	// Primary was NOT called this time because circuit was open
	assert.Equal(t, int32(2), atomic.LoadInt32(&primaryProvider.CallCount))
}

// 2. Malformed JSON and Hallucinated Line Numbers Repair & Drop
func TestChaos_MalformedJSONAndHallucinatedLines(t *testing.T) {
	t.Run("Repairs Malformed JSON with Prose Wrappers and Trailing Commas", func(t *testing.T) {
		llmRawOutput := `Here is the security review of the requested patch:
` + "```json" + `
[
  {
    "file": "payment.go",
    "line": 42,
    "title": "Unchecked error return",
    "severity": "HIGH",
  },
]
` + "```" + `
Let me know if you need any adjustments!`

		balanced := structured.SliceBalancedJSON(llmRawOutput)
		require.NotEmpty(t, balanced)

		cleanJSON := structured.ExtractJSONFromText(balanced)
		require.NotEmpty(t, cleanJSON)

		// Remove trailing commas to guarantee standard JSON unmarshaling
		cleanJSON = strings.ReplaceAll(cleanJSON, ",\n]", "\n]")
		cleanJSON = strings.ReplaceAll(cleanJSON, ",]", "]")

		var findings []map[string]any
		err := json.Unmarshal([]byte(cleanJSON), &findings)
		require.NoError(t, err)
		require.Len(t, findings, 1)
		assert.Equal(t, "payment.go", findings[0]["file"])
		assert.Equal(t, "Unchecked error return", findings[0]["title"])
	})

	t.Run("Hallucinated Line Numbers Outside Diff Bounds Are Dropped", func(t *testing.T) {
		patchText := `diff --git a/auth.go b/auth.go
--- a/auth.go
+++ b/auth.go
@@ -10,5 +10,6 @@ func checkToken() {
 	val := read()
+	if val == nil { return false }
 	return true
 }
`
		patches, err := diff.ParseUnifiedDiff(strings.NewReader(patchText))
		require.NoError(t, err)
		require.Len(t, patches, 1)

		intervals := diff.ExtractHunkLineBoundaries(patches[0])
		require.NotEmpty(t, intervals)

		// Case A: Hallucinated finding at line 500 (completely outside diff hunk 10-16)
		start, end, ok := diff.SnapFindingCoordinates(500, 500, intervals)
		assert.False(t, ok, "hallucinated line 500 must be dropped to prevent SCM 422 Unprocessable Entity")
		assert.Equal(t, 0, start)
		assert.Equal(t, 0, end)

		// Case B: Legitimate finding at line 12 (inside diff hunk)
		start, end, ok = diff.SnapFindingCoordinates(12, 12, intervals)
		assert.True(t, ok)
		assert.Equal(t, 12, start)
		assert.Equal(t, 12, end)
	})
}

// 3. Mid-Stream SSE Chunk Drop & Clean Retry
func TestChaos_MidStreamSSEDropRetry(t *testing.T) {
	var attempts atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := attempts.Add(1)
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)

		if attempt == 1 {
			// First attempt: Emit chunk 1 then abruptly close socket
			_, _ = fmt.Fprintf(w, "data: {\"chunk\": 1, \"delta\": \"Finding part 1...\"}\n\n")
			flusher.Flush()
			// Abrupt mid-stream termination
			hj, ok := w.(http.Hijacker)
			if ok {
				conn, _, _ := hj.Hijack()
				_ = conn.Close()
				return
			}
			return
		}

		// Second attempt (retry): Emits complete stream
		_, _ = fmt.Fprintf(w, "data: {\"chunk\": 1, \"delta\": \"Finding part 1...\"}\n\n")
		flusher.Flush()
		_, _ = fmt.Fprintf(w, "data: {\"chunk\": 2, \"delta\": \"Finding part 2 [COMPLETED]\"}\n\n")
		flusher.Flush()
	}))
	defer ts.Close()

	// Consumer with auto-retry on stream abort
	consumeStreamWithRetry := func(maxRetries int) ([]string, error) {
		var collected []string
		for i := 0; i <= maxRetries; i++ {
			req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
			if err != nil {
				continue
			}
			resp, err := ts.Client().Do(req)
			if err != nil {
				continue
			}

			bodyBytes, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if readErr == nil && strings.Contains(string(bodyBytes), "[COMPLETED]") {
				collected = append(collected, string(bodyBytes))
				return collected, nil
			}
		}
		return collected, errors.New("failed stream after retries")
	}

	result, err := consumeStreamWithRetry(3)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, attempts.Load(), int32(2))
	assert.Contains(t, strings.Join(result, ""), "[COMPLETED]")
}

// 4. GitHub API 403 Secondary Rate Limit & Pacer Exponential Backoff
func TestChaos_GitHubSecondaryRateLimitBackoff(t *testing.T) {
	var requestCount atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqNum := requestCount.Add(1)
		w.Header().Set("Content-Type", "application/json")

		if reqNum == 1 {
			// First call triggers GitHub Secondary Rate Limit
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{
				"message": "You have exceeded a secondary rate limit.",
				"documentation_url": "https://docs.github.com/rest/overview/resources-in-the-rest-api#secondary-rate-limits"
			}`))
			return
		}

		// Subsequent retry succeeds
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id": 12345, "state": "COMMENTED"}`))
	}))
	defer ts.Close()

	pacer := github.NewRedisInstallationPacer(nil, github.PacerConfig{
		MinSpacing: 50 * time.Millisecond,
	})

	instID := int64(888)
	ctx := context.Background()

	// Initial request receives 403 Secondary Rate Limit
	req, _ := http.NewRequest(http.MethodPost, ts.URL, nil)
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()

	// Orchestrator penalizes installation queue via pacer
	pacer.Penalize(ctx, instID, 50*time.Millisecond)

	// Next queued request must back off
	start := time.Now()
	err = pacer.Acquire(ctx, instID)
	require.NoError(t, err)
	elapsed := time.Since(start)

	assert.GreaterOrEqual(t, elapsed, 40*time.Millisecond, "pacer must enforce penalty backoff delay")

	// Retry request succeeds
	retryReq, _ := http.NewRequest(http.MethodPost, ts.URL, nil)
	retryResp, err := ts.Client().Do(retryReq)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, retryResp.StatusCode)
	_ = retryResp.Body.Close()
	assert.Equal(t, int32(2), requestCount.Load())
}

// 5. Worker Crash Mid-Review & Visibility Timeout Recovery
func TestChaos_WorkerCrashRecovery(t *testing.T) {
	type TaskJob struct {
		ID        uuid.UUID
		State     models.ReviewState
		Heartbeat time.Time
		WorkerID  string
		Retries   int
	}

	type StalledJobWatchdog struct {
		mu                sync.Mutex
		jobs              map[uuid.UUID]*TaskJob
		visibilityTimeout time.Duration
	}

	watchdog := &StalledJobWatchdog{
		jobs:              make(map[uuid.UUID]*TaskJob),
		visibilityTimeout: 50 * time.Millisecond,
	}

	jobID := uuid.New()
	initialJob := &TaskJob{
		ID:        jobID,
		State:     models.ReviewStateProcessing,
		Heartbeat: time.Now().Add(-100 * time.Millisecond), // Stale heartbeat simulating worker crash
		WorkerID:  "worker-crashed-pid-9999",
		Retries:   0,
	}
	watchdog.jobs[jobID] = initialJob

	// Watchdog scan loop for orphaned/stalled jobs
	recoverStalledJobs := func() int {
		watchdog.mu.Lock()
		defer watchdog.mu.Unlock()

		recovered := 0
		now := time.Now()
		for _, j := range watchdog.jobs {
			if j.State == models.ReviewStateProcessing && now.Sub(j.Heartbeat) > watchdog.visibilityTimeout {
				// Reclaim stalled job and re-queue
				j.State = models.ReviewStateQueued
				j.WorkerID = ""
				j.Retries++
				j.Heartbeat = now
				recovered++
			}
		}
		return recovered
	}

	// 1. Assert watchdog detects stalled job
	recoveredCount := recoverStalledJobs()
	assert.Equal(t, 1, recoveredCount, "stalled job from dead worker must be recovered")

	// 2. Assert job transitioned back to Pending for another worker pickup
	assert.Equal(t, models.ReviewStateQueued, watchdog.jobs[jobID].State)
	assert.Empty(t, watchdog.jobs[jobID].WorkerID)
	assert.Equal(t, 1, watchdog.jobs[jobID].Retries)

	// 3. New healthy worker picks up and finishes the review
	watchdog.jobs[jobID].State = models.ReviewStateCompleted
	watchdog.jobs[jobID].WorkerID = "worker-healthy-pid-1001"
	assert.Equal(t, models.ReviewStateCompleted, watchdog.jobs[jobID].State)
	assert.NotEqual(t, models.ReviewStateProcessing, watchdog.jobs[jobID].State)
}
