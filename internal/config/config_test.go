package config_test

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Uki7991/price-aggregator/internal/config"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	c, err := config.Load(env(map[string]string{
		"SUPPLIERS": "alpha=http://localhost:9001, beta=http://localhost:9002",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if c.Addr != ":8080" || c.RequestBudget != 300*time.Millisecond || c.LogLevel != slog.LevelInfo ||
		c.SupplierMaxInFlight != 64 || c.PartialCacheTTL != 500*time.Millisecond {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	want := []config.Supplier{
		{Name: "alpha", URL: "http://localhost:9001"},
		{Name: "beta", URL: "http://localhost:9002"},
	}
	if len(c.Suppliers) != 2 || c.Suppliers[0] != want[0] || c.Suppliers[1] != want[1] {
		t.Fatalf("Suppliers = %+v, want %+v", c.Suppliers, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := config.Load(env(map[string]string{
		"SUPPLIERS":              "alpha=https://alpha.example",
		"REQUEST_BUDGET":         "1s",
		"CACHE_TTL":              "0s",
		"PARTIAL_CACHE_TTL":      "100ms",
		"SUPPLIER_MAX_IN_FLIGHT": "8",
		"LOG_LEVEL":              "debug",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if c.RequestBudget != time.Second || c.CacheTTL != 0 || c.LogLevel != slog.LevelDebug ||
		c.PartialCacheTTL != 100*time.Millisecond || c.SupplierMaxInFlight != 8 {
		t.Fatalf("overrides not applied: %+v", c)
	}
}

// All problems are reported at once, so a broken deploy needs one fix, not five.
func TestLoadReportsEveryError(t *testing.T) {
	_, err := config.Load(env(map[string]string{
		"SUPPLIERS":         "alpha=ftp://x",
		"REQUEST_BUDGET":    "soon",
		"CACHE_MAX_ENTRIES": "-1",
	}))
	if err == nil {
		t.Fatal("Load() accepted invalid config")
	}
	for _, key := range []string{"SUPPLIERS", "REQUEST_BUDGET", "CACHE_MAX_ENTRIES"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error does not mention %s: %v", key, err)
		}
	}
}

func TestParseSuppliersErrors(t *testing.T) {
	for _, s := range []string{"", "alpha", "=http://x", "alpha=http://a,alpha=http://b", "alpha=not a url"} {
		if _, err := config.Load(env(map[string]string{"SUPPLIERS": s})); err == nil {
			t.Errorf("SUPPLIERS=%q accepted", s)
		}
	}
}
