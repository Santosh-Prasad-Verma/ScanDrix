package limiter

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestRedisDistributedLock_FailClosedWhenNoRedis(t *testing.T) {
	ctx := context.Background()
	coord := NewRedisDistributedLock(nil)

	if _, err := coord.Acquire(ctx, "fix-commit:repo1:pr2", "pod-a", 5*time.Second); !errors.Is(err, ErrRedisLockUnavailable) {
		t.Fatalf("expected ErrRedisLockUnavailable when Redis nil, got %v", err)
	}
}

func TestRedisDistributedLock_MutualExclusionFencingAndCASRelease(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	ctx := context.Background()
	coord := NewRedisDistributedLock(rdb)

	// Worker A acquires lock -> fence token 1
	lockA, err := coord.Acquire(ctx, "release:repo1:v1.0", "pod-a", 5*time.Second)
	if err != nil {
		t.Fatalf("pod-a acquire failed: %v", err)
	}
	if lockA.FencingToken != 1 {
		t.Fatalf("expected first fencing token = 1, got %d", lockA.FencingToken)
	}

	// Worker B cannot acquire while Worker A holds lease
	if _, err := coord.Acquire(ctx, "release:repo1:v1.0", "pod-b", 5*time.Second); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("expected ErrLockHeld for pod-b, got %v", err)
	}

	// Worker B trying to release Worker A's lock fails safely
	forged := &DistributedLock{
		ResourceKey:  lockA.ResourceKey,
		OwnerID:      "pod-b",
		FencingToken: lockA.FencingToken,
	}
	if err := coord.Release(ctx, forged); !errors.Is(err, ErrLockLeaseLost) {
		t.Fatalf("expected ErrLockLeaseLost on mismatched owner release, got %v", err)
	}

	// Worker A extends lease safely
	if err := coord.Extend(ctx, lockA, 10*time.Second); err != nil {
		t.Fatalf("pod-a extend failed: %v", err)
	}

	// Worker A releases cleanly
	if err := coord.Release(ctx, lockA); err != nil {
		t.Fatalf("pod-a release failed: %v", err)
	}

	// Worker B now acquires -> monotonic fencing token increments to 2
	lockB, err := coord.Acquire(ctx, "release:repo1:v1.0", "pod-b", 5*time.Second)
	if err != nil {
		t.Fatalf("pod-b acquire after release failed: %v", err)
	}
	if lockB.FencingToken != 2 {
		t.Fatalf("expected second fencing token = 2, got %d", lockB.FencingToken)
	}

	// Simulate lease expiry: old token cannot release new owner's lock
	mr.FastForward(10 * time.Second)
	lockC, err := coord.Acquire(ctx, "release:repo1:v1.0", "pod-c", 5*time.Second)
	if err != nil {
		t.Fatalf("pod-c acquire after ttl expiry failed: %v", err)
	}
	if lockC.FencingToken != 3 {
		t.Fatalf("expected third fencing token = 3, got %d", lockC.FencingToken)
	}
	if err := coord.Release(ctx, lockB); !errors.Is(err, ErrLockLeaseLost) {
		t.Fatalf("expired pod-b must not delete pod-c lock, got %v", err)
	}
}

func TestRedisDistributedLock_HighConcurrencyContention(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	coord := NewRedisDistributedLock(rdb)
	ctx := context.Background()

	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			lock, err := coord.Acquire(ctx, "hot-pr-lock", NewOwnerID("w"), 5*time.Second)
			if err == nil && lock != nil {
				winners.Add(1)
			}
		}(i)
	}
	wg.Wait()

	if winners.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent winner, got %d", winners.Load())
	}
}

func TestRedisDistributedLock_IgnoresLocalFallbackWhenDistributedRequired(t *testing.T) {
	t.Setenv("APP_ENV", "production")

	coord := NewRedisDistributedLock(nil, RedisLockOptions{AllowLocalFallback: true})
	_, err := coord.Acquire(context.Background(), "release:repo:tag", "pod-1", 5*time.Second)
	if !errors.Is(err, ErrRedisLockUnavailable) {
		t.Fatalf("expected fail-closed ErrRedisLockUnavailable when APP_ENV=production and rdb is nil, got %v", err)
	}
}
