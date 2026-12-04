// Package cache provides a small in-process cache with expiring entries and a
// size cap.
package cache

import (
	"sync"
	"time"
)

type entry[V any] struct {
	value   V
	expires time.Time
}

// TTL is a map with expiring entries, safe for concurrent use. Each Set says
// how long its value lives. It never grows past maxEntries: an unbounded
// cache keyed by user input is a memory leak.
type TTL[K comparable, V any] struct {
	mu         sync.Mutex
	items      map[K]entry[V]
	maxEntries int
}

// NewTTL returns a cache that holds at most maxEntries values. Zero disables
// caching.
func NewTTL[K comparable, V any](maxEntries int) *TTL[K, V] {
	return &TTL[K, V]{
		items:      make(map[K]entry[V]),
		maxEntries: maxEntries,
	}
}

// Get returns the value for key if it is present and not expired.
func (c *TTL[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.items[key]
	if !ok {
		var zero V
		return zero, false
	}
	if !time.Now().Before(e.expires) {
		delete(c.items, key)
		var zero V
		return zero, false
	}
	return e.value, true
}

// Set stores value under key for ttl. A ttl of zero or less stores nothing.
// When the cache is full, Set first removes expired entries; if it is still
// full, the value is not stored.
func (c *TTL[K, V]) Set(key K, value V, ttl time.Duration) {
	if ttl <= 0 || c.maxEntries <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if _, exists := c.items[key]; !exists && len(c.items) >= c.maxEntries {
		for k, e := range c.items {
			if !now.Before(e.expires) {
				delete(c.items, k)
			}
		}
		if len(c.items) >= c.maxEntries {
			return
		}
	}
	c.items[key] = entry[V]{value: value, expires: now.Add(ttl)}
}

// Len returns the number of stored entries, expired ones included.
func (c *TTL[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}
