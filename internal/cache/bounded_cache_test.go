package cache_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/cache"
)

func TestBoundedTTLCache_EvictionAndConcurrency(t *testing.T) {
	c := cache.NewBoundedTTLCache[string](3)

	c.Set("k1", "v1", time.Minute)
	time.Sleep(2 * time.Millisecond)
	c.Set("k2", "v2", time.Minute)
	time.Sleep(2 * time.Millisecond)
	c.Set("k3", "v3", time.Minute)
	time.Sleep(2 * time.Millisecond)
	c.Set("k4", "v4", time.Minute)

	if c.Len() > 3 {
		t.Fatalf("expected BoundedTTLCache capacity <= 3, got %d", c.Len())
	}
	if _, ok := c.Get("k1"); ok {
		t.Fatal("expected oldest entry k1 to be evicted when capacity reached")
	}
	if got, ok := c.Get("k4"); !ok || got != "v4" {
		t.Fatalf("expected newest entry v4, got %q (ok=%v)", got, ok)
	}

	c.Set("short", "expiring", 15*time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	if _, ok := c.Get("short"); ok {
		t.Fatal("expected expired entry to miss")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				key := fmt.Sprintf("w%d-%d", id, j)
				c.Set(key, "val", time.Second)
				_, _ = c.Get(key)
			}
		}(i)
	}
	wg.Wait()
	if c.Len() > 3 {
		t.Fatalf("expected BoundedTTLCache invariant <= 3 under concurrency, got %d", c.Len())
	}
}
