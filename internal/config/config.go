// Package config reads the service configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Supplier is one supplier API the service calls.
type Supplier struct {
	Name string
	URL  string
}

// Config is the service configuration. See README for the variables.
type Config struct {
	Addr                string
	DebugAddr           string // pprof listener; empty disables it
	Suppliers           []Supplier
	Currency            string
	RequestBudget       time.Duration
	SupplierTimeout     time.Duration
	SupplierMaxInFlight int // concurrent requests per supplier; 0 means no cap
	CacheTTL            time.Duration
	PartialCacheTTL     time.Duration
	CacheMaxEntries     int
	DrainDelay          time.Duration
	ShutdownTimeout     time.Duration
	LogLevel            slog.Level
}

// Load reads the configuration with getenv (os.Getenv in main, a map in
// tests) and reports every invalid variable at once.
func Load(getenv func(string) string) (Config, error) {
	c := Config{
		Addr:                ":8080",
		Currency:            "USD",
		RequestBudget:       300 * time.Millisecond,
		SupplierTimeout:     250 * time.Millisecond,
		SupplierMaxInFlight: 64,
		CacheTTL:            2 * time.Second,
		PartialCacheTTL:     500 * time.Millisecond,
		CacheMaxEntries:     10_000,
		ShutdownTimeout:     10 * time.Second,
		LogLevel:            slog.LevelInfo,
	}
	var errs []error

	str := func(key string, dst *string) {
		if v := getenv(key); v != "" {
			*dst = v
		}
	}
	dur := func(key string, dst *time.Duration) {
		v := getenv(key)
		if v == "" {
			return
		}
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			errs = append(errs, fmt.Errorf("%s: invalid duration %q", key, v))
			return
		}
		*dst = d
	}
	num := func(key string, dst *int) {
		v := getenv(key)
		if v == "" {
			return
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			errs = append(errs, fmt.Errorf("%s: invalid number %q", key, v))
			return
		}
		*dst = n
	}

	str("ADDR", &c.Addr)
	str("DEBUG_ADDR", &c.DebugAddr)
	str("CURRENCY", &c.Currency)
	dur("REQUEST_BUDGET", &c.RequestBudget)
	dur("SUPPLIER_TIMEOUT", &c.SupplierTimeout)
	num("SUPPLIER_MAX_IN_FLIGHT", &c.SupplierMaxInFlight)
	dur("CACHE_TTL", &c.CacheTTL)
	dur("PARTIAL_CACHE_TTL", &c.PartialCacheTTL)
	num("CACHE_MAX_ENTRIES", &c.CacheMaxEntries)
	dur("DRAIN_DELAY", &c.DrainDelay)
	dur("SHUTDOWN_TIMEOUT", &c.ShutdownTimeout)
	if v := getenv("LOG_LEVEL"); v != "" {
		if err := c.LogLevel.UnmarshalText([]byte(v)); err != nil {
			errs = append(errs, fmt.Errorf("LOG_LEVEL: %w", err))
		}
	}

	suppliers, err := parseSuppliers(getenv("SUPPLIERS"))
	if err != nil {
		errs = append(errs, fmt.Errorf("SUPPLIERS: %w", err))
	}
	c.Suppliers = suppliers

	if c.RequestBudget == 0 {
		errs = append(errs, errors.New("REQUEST_BUDGET must be greater than zero"))
	}
	if c.SupplierTimeout == 0 {
		errs = append(errs, errors.New("SUPPLIER_TIMEOUT must be greater than zero"))
	}
	return c, errors.Join(errs...)
}

// parseSuppliers parses "alpha=http://host:9001,beta=http://host:9002".
func parseSuppliers(s string) ([]Supplier, error) {
	if strings.TrimSpace(s) == "" {
		return nil, errors.New("at least one supplier is required, e.g. alpha=http://localhost:9001")
	}
	var out []Supplier
	seen := make(map[string]bool)
	for part := range strings.SplitSeq(s, ",") {
		name, raw, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("%q: want name=url", part)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate supplier %q", name)
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("supplier %q: invalid URL %q", name, raw)
		}
		seen[name] = true
		out = append(out, Supplier{Name: name, URL: raw})
	}
	return out, nil
}
