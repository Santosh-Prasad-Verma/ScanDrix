package try_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/try"
)

type stubTransport func(*http.Request) (*http.Response, error)

func (f stubTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestRateLimiter_SharedRedisAndFailClosed(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb1 := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	rdb2 := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		_ = rdb1.Close()
		_ = rdb2.Close()
	})

	lim1 := try.NewRedisRateLimiter(rdb1, 2, time.Hour)
	lim2 := try.NewRedisRateLimiter(rdb2, 2, time.Hour)

	if r1 := lim1.CheckAndRecordWithContext(context.Background(), "ip:198.51.100.10"); !r1.Allowed || r1.Remaining != 1 {
		t.Fatalf("expected 1st request allowed on replica 1, got %+v", r1)
	}
	if r2 := lim2.CheckAndRecordWithContext(context.Background(), "ip:198.51.100.10"); !r2.Allowed || r2.Remaining != 0 {
		t.Fatalf("expected 2nd request allowed on replica 2, got %+v", r2)
	}
	if r3 := lim1.CheckAndRecordWithContext(context.Background(), "ip:198.51.100.10"); r3.Allowed {
		t.Fatalf("expected 3rd cross-replica request blocked by shared Redis, got %+v", r3)
	}

	t.Run("missing_redis_in_prod_fails_closed", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		prodLim := try.NewRateLimiter(2, time.Hour)
		res := prodLim.CheckAndRecordWithContext(context.Background(), "ip:198.51.100.20")
		if res.Allowed || !res.Unavailable || !res.Degraded {
			t.Fatalf("expected missing Redis in production to fail closed, got %+v", res)
		}
	})

	t.Run("unreachable_redis_with_failClosed_denies", func(t *testing.T) {
		downRdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 25 * time.Millisecond, MaxRetries: 0})
		defer func() { _ = downRdb.Close() }()
		lim := try.NewRedisRateLimiter(downRdb, 5, time.Hour)
		lim.SetFailClosed(true)
		res := lim.CheckAndRecordWithContext(context.Background(), "ip:198.51.100.30")
		if res.Allowed || !res.Unavailable || !res.Degraded {
			t.Fatalf("expected Redis outage with failClosed=true to fail closed, got %+v", res)
		}
	})
}

func TestPublicReviewService_PerPRQuotaBlocksRotatingIPs(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	if err != nil {
		t.Fatalf("NewEvaluator failed: %v", err)
	}

	// Base limit=1 -> per-PR cap is max(limit*3, 6) = 6 per hour.
	svc := try.NewPublicReviewService(try.NewRateLimiter(1, time.Hour), try.NewFeaturedRegistry(), evaluator)
	svc.SetCacheClient(rdb)
	defer svc.Stop()

	// Make PR fetch fail after passing rate limiter or return fast minimal diff.
	const sampleDiff = "diff --git a/a.go b/a.go\nindex 0000000..1111111 100644\n--- a/a.go\n+++ b/a.go\n@@ -1 +1,2 @@\n package a\n+var x = 1\n"
	svc.SetHTTPClient(&http.Client{
		Transport: stubTransport(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(sampleDiff)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	for i := 0; i < 6; i++ {
		_, enqErr := svc.EnqueueReview(context.Background(), try.EnqueueRequest{
			PRURL:       "https://github.com/acme/widget/pull/99",
			Fingerprint: fmt.Sprintf("203.0.113.%d", 10+i),
		})
		if enqErr != nil {
			t.Fatalf("expected submission %d to succeed before PR cap, got %v", i+1, enqErr)
		}
	}

	_, blockedErr := svc.EnqueueReview(context.Background(), try.EnqueueRequest{
		PRURL:       "https://github.com/acme/widget/pull/99",
		Fingerprint: "203.0.113.99",
	})
	if blockedErr == nil || !strings.HasPrefix(blockedErr.Error(), "rate_limited") {
		t.Fatalf("expected 7th rotating-IP submission to same PR to be rate_limited, got %v", blockedErr)
	}
}
