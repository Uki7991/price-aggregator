package cache_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/Uki7991/price-aggregator/internal/cache"
)

// Inside synctest.Test the clock is fake: time.Sleep returns at once and
// moves time forward, so TTL tests are instant and deterministic.

func TestTTLExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := cache.NewTTL[string, int](10)
		c.Set("a", 1, time.Second)

		time.Sleep(999 * time.Millisecond)
		if v, ok := c.Get("a"); !ok || v != 1 {
			t.Fatalf("Get before expiry = %v, %v; want 1, true", v, ok)
		}

		time.Sleep(time.Millisecond)
		if _, ok := c.Get("a"); ok {
			t.Fatal("Get after expiry returned a value")
		}
		if c.Len() != 0 {
			t.Fatalf("expired entry was not removed, Len() = %d", c.Len())
		}
	})
}

func TestTTLEachSetHasItsOwnTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := cache.NewTTL[string, int](10)
		c.Set("short", 1, 100*time.Millisecond)
		c.Set("long", 2, time.Second)

		time.Sleep(100 * time.Millisecond)
		if _, ok := c.Get("short"); ok {
			t.Fatal("short-lived entry outlived its TTL")
		}
		if _, ok := c.Get("long"); !ok {
			t.Fatal("long-lived entry expired with the short one")
		}
	})
}

func TestTTLFullCacheEvictsExpiredFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := cache.NewTTL[string, int](2)
		c.Set("a", 1, time.Second)
		c.Set("b", 2, time.Second)

		c.Set("c", 3, time.Second) // full, nothing expired: not stored
		if _, ok := c.Get("c"); ok {
			t.Fatal("value stored past maxEntries")
		}

		time.Sleep(time.Second)
		c.Set("c", 3, time.Second) // full, but a and b expired: they go, c is stored
		if v, ok := c.Get("c"); !ok || v != 3 {
			t.Fatalf("Get(c) = %v, %v; want 3, true", v, ok)
		}
		if c.Len() != 1 {
			t.Fatalf("Len() = %d, want 1", c.Len())
		}
	})
}

func TestTTLUpdateExistingKeyWhenFull(t *testing.T) {
	c := cache.NewTTL[string, int](1)
	c.Set("a", 1, time.Minute)
	c.Set("a", 2, time.Minute)
	if v, _ := c.Get("a"); v != 2 {
		t.Fatalf("Get(a) = %d, want 2", v)
	}
}

func TestTTLDisabled(t *testing.T) {
	for _, tt := range []struct {
		name       string
		maxEntries int
		ttl        time.Duration
	}{
		{"zero ttl", 10, 0},
		{"zero size", 0, time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := cache.NewTTL[string, int](tt.maxEntries)
			c.Set("a", 1, tt.ttl)
			if _, ok := c.Get("a"); ok {
				t.Fatal("disabled cache stored a value")
			}
		})
	}
}
