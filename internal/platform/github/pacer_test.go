package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
)

func setupPacerRedis(t *testing.T) *redis.Client {
	_ = godotenv.Load("../../../.env")
	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		redisURL = "redis://localhost:6379/0"
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Skipf("cannot parse redis url %s: %v", redisURL, err)
		return nil
	}
	if opt.Password == "" && os.Getenv("REDIS_PASSWORD") != "" {
		opt.Password = os.Getenv("REDIS_PASSWORD")
	}

	rdb := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("redis not reachable at %s: %v", redisURL, err)
		return nil
	}
	return rdb
}

func TestRedisInstallationPacer_FallbackMode(t *testing.T) {
	// Pacer with nil redis operates with local sleep + jitter fallback
	pacer := NewRedisInstallationPacer(nil, PacerConfig{
		MinSpacing: 15 * time.Millisecond,
	})

	ctx := context.Background()
	start := time.Now()
	err := pacer.Acquire(ctx, 999)
	if err != nil {
		t.Fatalf("expected nil error in fallback mode, got %v", err)
	}

	duration := time.Since(start)
	if duration < 14*time.Millisecond {
		t.Errorf("expected at least 15ms wait in fallback, got %v", duration)
	}
}

func TestRedisInstallationPacer_SpacingEnforcement(t *testing.T) {
	rdb := setupPacerRedis(t)
	if rdb == nil {
		return
	}
	defer rdb.Close()

	ctx := context.Background()
	instID := int64(1000000 + time.Now().UnixNano()%100000)
	key := fmt.Sprintf("sdx:gh:pacer:%d", instID)
	defer func() {
		_ = rdb.Del(ctx, key).Err()
	}()

	spacing := 50 * time.Millisecond
	pacer := NewRedisInstallationPacer(rdb, PacerConfig{
		MinSpacing:     spacing,
		MaxBurstTokens: 1, // Strict spacing
		MaxWaitTimeout: 5 * time.Second,
	})

	// First acquire: should succeed immediately (0 wait)
	start1 := time.Now()
	if err := pacer.Acquire(ctx, instID); err != nil {
		t.Fatalf("first acquire failed: %v", err)
	}
	dur1 := time.Since(start1)
	if dur1 > 25*time.Millisecond {
		t.Errorf("first acquire took unexpectedly long: %v", dur1)
	}

	// Second acquire immediately after: MUST wait approximately 50ms!
	start2 := time.Now()
	if err := pacer.Acquire(ctx, instID); err != nil {
		t.Fatalf("second acquire failed: %v", err)
	}
	dur2 := time.Since(start2)
	if dur2 < 40*time.Millisecond {
		t.Errorf("second acquire did not enforce minimum spacing! elapsed: %v, expected ~50ms", dur2)
	}
}

func TestRedisInstallationPacer_PenaltyBroadcast(t *testing.T) {
	rdb := setupPacerRedis(t)
	if rdb == nil {
		return
	}
	defer rdb.Close()

	ctx := context.Background()
	instID := int64(2000000 + time.Now().UnixNano()%100000)
	key := fmt.Sprintf("sdx:gh:pacer:%d", instID)
	defer func() {
		_ = rdb.Del(ctx, key).Err()
	}()

	pacer := NewRedisInstallationPacer(rdb, PacerConfig{
		MinSpacing:     10 * time.Millisecond,
		MaxBurstTokens: 1,
		MaxWaitTimeout: 5 * time.Second,
	})

	// Penalize installation with 120ms penalty (e.g. from GitHub Retry-After)
	pacer.Penalize(ctx, instID, 120*time.Millisecond)

	// Acquire should now wait at least ~100ms
	start := time.Now()
	if err := pacer.Acquire(ctx, instID); err != nil {
		t.Fatalf("acquire after penalty failed: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 90*time.Millisecond {
		t.Errorf("acquire did not respect penalty! elapsed: %v, expected ~120ms", elapsed)
	}
}

func TestReviewPublisher_PublishChunkedReviews(t *testing.T) {
	var reviewCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callIdx := reviewCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(fmt.Sprintf(`{"id": %d, "html_url": "https://github.com/scandrix/test/pull/1#review-%d", "state": "COMMENTED"}`, 1000+callIdx, 1000+callIdx)))
	}))
	defer server.Close()

	pacer := NewRedisInstallationPacer(nil, PacerConfig{
		MinSpacing: 5 * time.Millisecond,
	})
	tokenProvider := NewStaticTokenProvider("test-token")
	publisher := NewReviewPublisher(server.Client(), tokenProvider, pacer, nil)
	publisher.baseURL = server.URL

	// 55 findings with maxPerBatch=25 should produce 3 chunks (25 + 25 + 5)
	var findings []InlineFinding
	for i := 1; i <= 55; i++ {
		findings = append(findings, InlineFinding{
			Path: "main.go",
			Line: i,
			Body: fmt.Sprintf("Issue %d", i),
		})
	}

	responses, err := publisher.PublishChunkedReviews(context.Background(), BatchedReviewRequest{
		InstallationID: 777,
		Owner:          "scandrix",
		Repo:           "core",
		PullNumber:     1,
		CommitSHA:      "sha999",
		Event:          ReviewEventRequestChanges,
		SummaryBody:    "Major security review",
		Findings:       findings,
	}, 25)

	if err != nil {
		t.Fatalf("expected successful chunked reviews, got: %v", err)
	}

	if len(responses) != 3 {
		t.Errorf("expected 3 review responses, got %d", len(responses))
	}

	if reviewCalls.Load() != 3 {
		t.Errorf("expected 3 HTTP POST review calls, got %d", reviewCalls.Load())
	}
}
