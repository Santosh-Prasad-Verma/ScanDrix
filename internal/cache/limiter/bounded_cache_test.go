package limiter

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundedCache_LRUEvictionAndZeroCallback(t *testing.T) {
	var zeroed atomic.Int32
	cache := NewBoundedCache(BoundedCacheConfig{
		MaxEntries: 32, // 2 per shard across 16 shards
		OnEvict: func(_ string, val any) {
			if b, ok := val.([]byte); ok {
				for i := range b {
					b[i] = 0
				}
				zeroed.Add(1)
			}
		},
	})
	defer cache.Stop()

	ctx := context.Background()
	for i := 0; i < 200; i++ {
		secret := []byte{1, 2, 3, 4}
		cache.Set(ctx, fmt.Sprintf("dek-%d", i), secret, time.Minute)
	}

	if got := cache.Len(); got > 32 {
		t.Fatalf("bounded cache exceeded MaxEntries=32: got %d", got)
	}
	if zeroed.Load() == 0 {
		t.Fatal("expected OnEvict callback to wipe evicted secret buffers")
	}

	cache.Stop()
	if got := cache.Len(); got != 0 {
		t.Fatalf("expected Stop() to clear cache entries, got %d", got)
	}
}

func TestBoundedCache_ConcurrentSafetyAndExpiry(t *testing.T) {
	cache := NewBoundedCache(BoundedCacheConfig{
		MaxEntries:    128,
		MaxWeightByte: 1024,
		SweepInterval: 20 * time.Millisecond,
	})
	defer cache.Stop()

	ctx := context.Background()
	cache.Set(ctx, "short", "v", 25*time.Millisecond)
	time.Sleep(60 * time.Millisecond)

	if _, ok := cache.Get(ctx, "short"); ok {
		t.Fatal("expected expired entry to be purged")
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				k := fmt.Sprintf("k-%d-%d", id, i%15)
				cache.SetWithWeight(ctx, k, i, time.Second, 8)
				_, _ = cache.Get(ctx, k)
			}
		}(g)
	}
	wg.Wait()
}
