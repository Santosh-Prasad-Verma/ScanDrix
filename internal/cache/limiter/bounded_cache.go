package limiter

import (
	"container/list"
	"context"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultBoundedCacheShards     = 16
	defaultBoundedCacheMaxEntries = 4096
)

// BoundedCacheConfig configures a sharded size-bounded LRU cache.
type BoundedCacheConfig struct {
	MaxEntries    int
	MaxWeightByte int64
	SweepInterval time.Duration
	OnEvict       func(key string, val any)
}

type boundedEntry struct {
	key       string
	val       any
	weight    int64
	expiresAt time.Time // zero means no expiry
}

type cacheShard struct {
	mu       sync.Mutex
	maxItems int
	maxBytes int64
	curBytes int64
	ll       *list.List
	items    map[string]*list.Element
	onEvict  func(key string, val any)
}

// BoundedCache is a thread-safe 16-shard O(1) LRU cache with hard entry/byte caps and optional TTL expiry.
// Designed for hot multi-tenant caches (rules, compiled matchers, DEKs) so burst traffic cannot OOM workers.
type BoundedCache struct {
	shards    [defaultBoundedCacheShards]cacheShard
	hits      atomic.Int64
	misses    atomic.Int64
	evictions atomic.Int64
	stopOnce  sync.Once
	stopCh    chan struct{}
}

// NewBoundedCache initializes a sharded LRU cache and optional background expiration reaper.
func NewBoundedCache(cfg BoundedCacheConfig) *BoundedCache {
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultBoundedCacheMaxEntries
	}
	perShardEntries := maxEntries / defaultBoundedCacheShards
	if perShardEntries < 1 {
		perShardEntries = 1
	}

	var perShardBytes int64
	if cfg.MaxWeightByte > 0 {
		perShardBytes = cfg.MaxWeightByte / defaultBoundedCacheShards
		if perShardBytes < 1 {
			perShardBytes = 1
		}
	}

	c := &BoundedCache{
		stopCh: make(chan struct{}),
	}
	for i := range c.shards {
		c.shards[i] = cacheShard{
			maxItems: perShardEntries,
			maxBytes: perShardBytes,
			ll:       list.New(),
			items:    make(map[string]*list.Element, minInt(perShardEntries, 64)),
			onEvict:  cfg.OnEvict,
		}
	}

	if cfg.SweepInterval > 0 {
		go c.sweepLoop(cfg.SweepInterval)
	}
	return c
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (c *BoundedCache) shardFor(key string) *cacheShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	idx := h.Sum32() & (defaultBoundedCacheShards - 1)
	return &c.shards[idx]
}

// Get fetches an item if present and unexpired, promoting it to MRU.
func (c *BoundedCache) Get(_ context.Context, key string) (any, bool) {
	sh := c.shardFor(key)
	now := time.Now()

	sh.mu.Lock()
	el, ok := sh.items[key]
	if !ok {
		sh.mu.Unlock()
		c.misses.Add(1)
		return nil, false
	}

	ent := el.Value.(*boundedEntry)
	if !ent.expiresAt.IsZero() && now.After(ent.expiresAt) {
		c.removeElementLocked(sh, el)
		sh.mu.Unlock()
		c.misses.Add(1)
		return nil, false
	}

	sh.ll.MoveToFront(el)
	val := ent.val
	sh.mu.Unlock()

	c.hits.Add(1)
	return val, true
}

// Set inserts or replaces a key with an optional TTL and byte weight.
func (c *BoundedCache) Set(ctx context.Context, key string, val any, ttl time.Duration) {
	c.SetWithWeight(ctx, key, val, ttl, 1)
}

// SetWithWeight inserts or replaces a key with an explicit weight and optional TTL, evicting LRU entries as needed.
func (c *BoundedCache) SetWithWeight(_ context.Context, key string, val any, ttl time.Duration, weight int64) {
	if weight <= 0 {
		weight = 1
	}
	sh := c.shardFor(key)
	var exp time.Time
	if ttl > 0 {
		exp = time.Now().Add(ttl)
	}

	sh.mu.Lock()
	defer sh.mu.Unlock()

	if sh.maxBytes > 0 && weight > sh.maxBytes {
		return
	}

	if el, ok := sh.items[key]; ok {
		ent := el.Value.(*boundedEntry)
		sh.curBytes += weight - ent.weight
		ent.val = val
		ent.weight = weight
		ent.expiresAt = exp
		sh.ll.MoveToFront(el)
	} else {
		ent := &boundedEntry{
			key:       key,
			val:       val,
			weight:    weight,
			expiresAt: exp,
		}
		el := sh.ll.PushFront(ent)
		sh.items[key] = el
		sh.curBytes += weight
	}

	for len(sh.items) > sh.maxItems || (sh.maxBytes > 0 && sh.curBytes > sh.maxBytes) {
		tail := sh.ll.Back()
		if tail == nil {
			break
		}
		c.removeElementLocked(sh, tail)
	}
}

// Delete removes a key cleanly and invokes OnEvict if configured.
func (c *BoundedCache) Delete(key string) {
	sh := c.shardFor(key)
	sh.mu.Lock()
	if el, ok := sh.items[key]; ok {
		c.removeElementLocked(sh, el)
	}
	sh.mu.Unlock()
}

// Len returns total active items across all shards.
func (c *BoundedCache) Len() int {
	total := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		total += len(sh.items)
		sh.mu.Unlock()
	}
	return total
}

// Stats returns cache hit, miss, eviction, and active item counts.
func (c *BoundedCache) Stats() (hits, misses, evictions int64, items int) {
	return c.hits.Load(), c.misses.Load(), c.evictions.Load(), c.Len()
}

// PurgeExpired removes expired entries across all shards.
func (c *BoundedCache) PurgeExpired() int {
	now := time.Now()
	removed := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		for el := sh.ll.Back(); el != nil; {
			prev := el.Prev()
			ent := el.Value.(*boundedEntry)
			if !ent.expiresAt.IsZero() && now.After(ent.expiresAt) {
				c.removeElementLocked(sh, el)
				removed++
			}
			el = prev
		}
		sh.mu.Unlock()
	}
	return removed
}

// Stop terminates any background sweep goroutine and purges remaining items via OnEvict.
func (c *BoundedCache) Stop() {
	c.stopOnce.Do(func() {
		close(c.stopCh)
		for i := range c.shards {
			sh := &c.shards[i]
			sh.mu.Lock()
			for el := sh.ll.Back(); el != nil; {
				prev := el.Prev()
				c.removeElementLocked(sh, el)
				el = prev
			}
			sh.mu.Unlock()
		}
	})
}

func (c *BoundedCache) sweepLoop(interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-t.C:
			c.PurgeExpired()
		}
	}
}

func (c *BoundedCache) removeElementLocked(sh *cacheShard, el *list.Element) {
	ent := el.Value.(*boundedEntry)
	sh.ll.Remove(el)
	delete(sh.items, ent.key)
	sh.curBytes -= ent.weight
	if sh.curBytes < 0 {
		sh.curBytes = 0
	}
	c.evictions.Add(1)
	if sh.onEvict != nil {
		sh.onEvict(ent.key, ent.val)
	}
}
