package cache

import (
	"sync"
	"time"
)

type boundedCacheEntry[V any] struct {
	value     V
	expiresAt time.Time
	inserted  time.Time
}

// BoundedTTLCache is a concurrency-safe generic in-memory TTL cache with a hard capacity cap
// to prevent unbounded memory growth under arbitrary keys (PERF-002).
type BoundedTTLCache[V any] struct {
	mu         sync.RWMutex
	maxEntries int
	entries    map[string]boundedCacheEntry[V]
}

// NewBoundedTTLCache constructs a BoundedTTLCache capped at maxEntries (defaults to 4096 if <= 0).
func NewBoundedTTLCache[V any](maxEntries int) *BoundedTTLCache[V] {
	if maxEntries <= 0 {
		maxEntries = 4096
	}
	return &BoundedTTLCache[V]{
		maxEntries: maxEntries,
		entries:    make(map[string]boundedCacheEntry[V]),
	}
}

// Get retrieves a non-expired cached item, returning zero value and false if missing or expired.
func (c *BoundedTTLCache[V]) Get(key string) (V, bool) {
	var zero V
	if c == nil {
		return zero, false
	}
	now := time.Now()
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return zero, false
	}
	return entry.value, true
}

// Set stores key with value and ttl, pruning expired entries and evicting the oldest entry if full.
func (c *BoundedTTLCache[V]) Set(key string, value V, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		for k, e := range c.entries {
			if now.After(e.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxEntries {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, e := range c.entries {
				if first || e.inserted.Before(oldestTime) {
					oldestKey = k
					oldestTime = e.inserted
					first = false
				}
			}
			if !first {
				delete(c.entries, oldestKey)
			}
		}
	}

	c.entries[key] = boundedCacheEntry[V]{
		value:     value,
		expiresAt: now.Add(ttl),
		inserted:  now,
	}
}

// Len returns the current number of stored entries (primarily for tests/metrics).
func (c *BoundedTTLCache[V]) Len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}
