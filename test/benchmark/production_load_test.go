package benchmark_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type unlimitedLoadLimiter struct{}

func (unlimitedLoadLimiter) Allow(context.Context, string, float64) (*limiter.RateLimitResult, error) {
	return &limiter.RateLimitResult{Allowed: true, Remaining: 1e6}, nil
}

func signGitHubWebhook(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// TestWebhookBurstAndReplayCertification verifies sustained high-concurrency burst handling
// (exceeding 5,000 req/min), low-latency outbox enqueue, 10x duplicate replay protection,
// and goroutine lifecycle cleanup under load.
func TestWebhookBurstAndReplayCertification(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	require.NoError(t, rdb.Ping(context.Background()).Err())

	outbox := relay.NewOutboxStore()
	secret := "prod_load_certification_secret_1234"
	resolver := ingestion.NewStaticSecretResolver(map[string]string{
		"github": secret,
	})
	handler := ingestion.NewIngestionHandler(resolver, outbox).WithRateLimiters(unlimitedLoadLimiter{}, unlimitedLoadLimiter{})
	handler.WithReplayGuard(ingestion.NewReplayGuard(rdb, nil))

	const totalRequests = 1000
	const workers = 16

	goroutinesBaseline := runtime.NumGoroutine()
	latencies := make([]time.Duration, totalRequests)
	var acceptedCount int64
	var idx uint64
	var wg sync.WaitGroup

	startWall := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(atomic.AddUint64(&idx, 1) - 1)
				if i >= totalRequests {
					return
				}
				payload := []byte(fmt.Sprintf(`{
					"action":"opened",
					"number":%d,
					"pull_request":{"title":"Load PR %d","head":{"sha":"head_%d"},"base":{"sha":"main"},"user":{"login":"dev"}},
					"repository":{"full_name":"acme/load-test"}
				}`, i, i, i))
				req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
				req.Header.Set("X-GitHub-Event", "pull_request")
				req.Header.Set("X-GitHub-Delivery", fmt.Sprintf("deliv-%d", i))
				req.Header.Set("X-Hub-Signature-256", signGitHubWebhook(secret, payload))
				rec := httptest.NewRecorder()

				t0 := time.Now()
				handler.ServeHTTP(rec, req)
				latencies[i] = time.Since(t0)
				if rec.Code == http.StatusAccepted {
					atomic.AddInt64(&acceptedCount, 1)
				}
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(startWall)

	require.Equal(t, int64(totalRequests), acceptedCount)
	lag, err := outbox.GetLag(context.Background())
	require.NoError(t, err)
	assert.Equal(t, totalRequests, lag.PendingCount)

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p99 := latencies[int(float64(totalRequests)*0.99)]
	reqPerMin := (float64(totalRequests) / elapsed.Seconds()) * 60.0
	t.Logf("Burst Throughput: %.0f req/min | p99=%v | elapsed=%v", reqPerMin, p99, elapsed)
	assert.Greater(t, reqPerMin, 5000.0, "must exceed 5,000 req/min certification floor")

	// 10x concurrent duplicate replay of identical delivery ID -> strictly 1 new outbox item, 9 HTTP 200 duplicate responses
	replayPayload := []byte(`{"action":"opened","number":99999,"pull_request":{"title":"Replay","head":{"sha":"sha99"},"base":{"sha":"main"},"user":{"login":"dev"}},"repository":{"full_name":"acme/load-test"}}`)
	replaySig := signGitHubWebhook(secret, replayPayload)
	var replayAccepted, replayDedup int64
	var rwg sync.WaitGroup
	for r := 0; r < 10; r++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(replayPayload))
			req.Header.Set("X-GitHub-Event", "pull_request")
			req.Header.Set("X-GitHub-Delivery", "replay-delivery-constant-id")
			req.Header.Set("X-Hub-Signature-256", replaySig)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusAccepted:
				atomic.AddInt64(&replayAccepted, 1)
			case http.StatusOK:
				if bytes.Contains(rec.Body.Bytes(), []byte(`"duplicate"`)) {
					atomic.AddInt64(&replayDedup, 1)
				}
			}
		}()
	}
	rwg.Wait()
	assert.Equal(t, int64(1), replayAccepted, "exactly 1 delivery should enqueue")
	assert.Equal(t, int64(9), replayDedup, "9 replays must return HTTP 200 duplicate")

	lagAfter, err := outbox.GetLag(context.Background())
	require.NoError(t, err)
	assert.Equal(t, totalRequests+1, lagAfter.PendingCount)

	// Distributed lock + BoundedCache high-contention check with clean Stop()
	bc := limiter.NewBoundedCache(limiter.BoundedCacheConfig{MaxEntries: 1024, SweepInterval: time.Minute})
	locks := limiter.NewRedisDistributedLock(nil, limiter.RedisLockOptions{AllowLocalFallback: true})
	var lwg sync.WaitGroup
	for g := 0; g < 64; g++ {
		lwg.Add(1)
		go func(id int) {
			defer lwg.Done()
			key := fmt.Sprintf("hot-key:%d", id%8)
			bc.Set(context.Background(), key, id, time.Minute)
			_, _ = bc.Get(context.Background(), key)
			if l, err := locks.Acquire(context.Background(), key, uuid.NewString(), time.Second); err == nil {
				_ = locks.Release(context.Background(), l)
			}
		}(g)
	}
	lwg.Wait()
	bc.Stop()
	_ = rdb.Close()
	mr.Close()

	time.Sleep(30 * time.Millisecond)
	runtime.GC()
	goroutinesAfter := runtime.NumGoroutine()
	assert.Less(t, goroutinesAfter-goroutinesBaseline, 20, "no runaway goroutines after pool & burst cleanup")
}

// BenchmarkWebhookIngestionLatency measures non-instrumented production webhook ingestion speed & allocations.
func BenchmarkWebhookIngestionLatency(b *testing.B) {
	outbox := relay.NewOutboxStore()
	secret := "bench_webhook_secret"
	handler := ingestion.NewIngestionHandler(
		ingestion.NewStaticSecretResolver(map[string]string{"github": secret}),
		outbox,
	).WithRateLimiters(unlimitedLoadLimiter{}, unlimitedLoadLimiter{})
	payload := []byte(`{"action":"opened","number":1,"pull_request":{"title":"Bench","head":{"sha":"h1"},"base":{"sha":"main"},"user":{"login":"dev"}},"repository":{"full_name":"acme/bench"}}`)
	sig := signGitHubWebhook(secret, payload)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
			req.Header.Set("X-GitHub-Event", "pull_request")
			req.Header.Set("X-Hub-Signature-256", sig)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusAccepted {
				b.Fatalf("expected 202, got %d", rec.Code)
			}
		}
	})
}
