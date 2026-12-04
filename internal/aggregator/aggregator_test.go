package aggregator_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Uki7991/price-aggregator/internal/aggregator"
	"github.com/Uki7991/price-aggregator/internal/offer"
	"github.com/Uki7991/price-aggregator/internal/reqid"
)

// The tests run inside synctest.Test: the clock is fake and advances only when
// every goroutine in the test is blocked. Timeouts of seconds take no real
// time, and synctest.Test fails if a goroutine is still stuck at the end,
// which is how these tests catch goroutine leaks.

type fakeSupplier struct {
	name  string
	delay time.Duration
	price int64
	stock int
	err   error
	calls atomic.Int32
}

func (f *fakeSupplier) Name() string { return f.name }

func (f *fakeSupplier) Offer(ctx context.Context, sku string) (offer.Offer, error) {
	f.calls.Add(1)
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return offer.Offer{}, ctx.Err()
	}
	if f.err != nil {
		return offer.Offer{}, f.err
	}
	return offer.Offer{Supplier: f.name, SKU: sku, Price: f.price, Currency: "USD", Stock: f.stock}, nil
}

func newAggregator(t *testing.T, opts aggregator.Options, suppliers ...*fakeSupplier) *aggregator.Aggregator {
	t.Helper()
	list := make([]aggregator.Supplier, len(suppliers))
	for i, s := range suppliers {
		list[i] = s
	}
	if opts.Budget == 0 {
		opts.Budget = 200 * time.Millisecond
	}
	a, err := aggregator.New(list, opts)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return a
}

func TestNewRejectsBadSetup(t *testing.T) {
	ok := &fakeSupplier{name: "alpha"}
	tests := []struct {
		name      string
		suppliers []aggregator.Supplier
		budget    time.Duration
	}{
		{"no suppliers", nil, time.Second},
		{"zero budget", []aggregator.Supplier{ok}, 0},
		{"empty name", []aggregator.Supplier{&fakeSupplier{}}, time.Second},
		{"duplicate name", []aggregator.Supplier{ok, &fakeSupplier{name: "alpha"}}, time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := aggregator.New(tt.suppliers, aggregator.Options{Budget: tt.budget}); err == nil {
				t.Fatal("New() accepted an invalid setup")
			}
		})
	}
}

func TestBestPicksCheapestInStock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAggregator(t, aggregator.Options{},
			&fakeSupplier{name: "alpha", delay: 30 * time.Millisecond, price: 1200, stock: 5},
			&fakeSupplier{name: "beta", delay: 80 * time.Millisecond, price: 1100, stock: 1},
			&fakeSupplier{name: "gamma", delay: 10 * time.Millisecond, price: 900, stock: 0},
		)

		r, err := a.Best(t.Context(), "sku-1")
		if err != nil {
			t.Fatalf("Best() error = %v", err)
		}
		if r.Best.Supplier != "beta" || r.Partial() {
			t.Fatalf("Best() = %+v, want beta and a complete result", r)
		}
		if len(r.Offers) != 3 || r.Offers[0].Supplier != "beta" {
			t.Fatalf("offers not sorted best first: %+v", r.Offers)
		}
	})
}

func TestSlowSupplierIsCutOffAtBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := &fakeSupplier{name: "slow", delay: 5 * time.Second, price: 100, stock: 9}
		a := newAggregator(t, aggregator.Options{Budget: 200 * time.Millisecond},
			&fakeSupplier{name: "alpha", delay: 50 * time.Millisecond, price: 1000, stock: 3},
			slow,
		)

		start := time.Now()
		r, err := a.Best(t.Context(), "sku-1")
		if elapsed := time.Since(start); elapsed != 200*time.Millisecond {
			t.Fatalf("Best() took %v, want exactly the 200ms budget", elapsed)
		}
		if err != nil || r.Best.Supplier != "alpha" {
			t.Fatalf("Best() = %+v, %v; want alpha's offer", r, err)
		}
		if !r.Partial() || r.Failures[0].Supplier != "slow" || !aggregator.IsTimeout(r.Failures[0].Err) {
			t.Fatalf("failures = %+v, want slow supplier timed out", r.Failures)
		}
		// synctest.Test now checks that the slow supplier's goroutine exited:
		// its context was cancelled when the budget ran out.
	})
}

func TestBestErrors(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name      string
		suppliers []*fakeSupplier
		want      error
	}{
		{
			name: "everyone answered, nothing in stock",
			suppliers: []*fakeSupplier{
				{name: "alpha", delay: time.Millisecond, err: offer.ErrNoOffer},
				{name: "beta", delay: time.Millisecond, price: 100, stock: 0},
			},
			want: aggregator.ErrNotFound,
		},
		{
			name: "one has no offer, the other timed out: not a 404",
			suppliers: []*fakeSupplier{
				{name: "alpha", delay: time.Millisecond, err: offer.ErrNoOffer},
				{name: "beta", delay: time.Hour, price: 100, stock: 1},
			},
			want: aggregator.ErrTimeout,
		},
		{
			name: "all failed",
			suppliers: []*fakeSupplier{
				{name: "alpha", delay: time.Millisecond, err: boom},
				{name: "beta", delay: time.Millisecond, err: boom},
			},
			want: aggregator.ErrUnavailable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := newAggregator(t, aggregator.Options{}, tt.suppliers...)
				if _, err := a.Best(t.Context(), "sku-1"); !errors.Is(err, tt.want) {
					t.Fatalf("Best() error = %v, want %v", err, tt.want)
				}
			})
		})
	}
}

func TestReason(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "timeout"},
		{fmt.Errorf("request: %w", context.DeadlineExceeded), "timeout"},
		{fmt.Errorf("%w: price 0", offer.ErrInvalid), "invalid_offer"},
		{errors.New("connection refused"), "unavailable"},
	}
	for _, tt := range tests {
		if got := aggregator.Reason(tt.err); got != tt.want {
			t.Errorf("Reason(%v) = %q, want %q", tt.err, got, tt.want)
		}
	}
}

func TestConcurrentRequestsShareOneFanOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		alpha := &fakeSupplier{name: "alpha", delay: 50 * time.Millisecond, price: 1000, stock: 1}
		a := newAggregator(t, aggregator.Options{}, alpha) // cache off: singleflight alone

		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				if _, err := a.Best(t.Context(), "sku-1"); err != nil {
					t.Errorf("Best() error = %v", err)
				}
			})
		}
		wg.Wait()

		if n := alpha.calls.Load(); n != 1 {
			t.Fatalf("supplier called %d times for 10 concurrent requests, want 1", n)
		}
	})
}

func TestCallerCancellationDoesNotCancelSharedFanOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		alpha := &fakeSupplier{name: "alpha", delay: 100 * time.Millisecond, price: 1000, stock: 1}
		a := newAggregator(t, aggregator.Options{}, alpha)

		impatient, cancel := context.WithCancel(t.Context())
		var errImpatient, errPatient error
		var wg sync.WaitGroup
		wg.Go(func() { _, errImpatient = a.Best(impatient, "sku-1") })
		// Wait until the impatient caller has started the fan-out, so the
		// fan-out is built from its context. Without this the patient caller
		// may get there first and the test proves nothing.
		synctest.Wait()
		wg.Go(func() { _, errPatient = a.Best(t.Context(), "sku-1") })

		time.Sleep(10 * time.Millisecond)
		cancel() // the client that started the fan-out hangs up
		wg.Wait()

		if !errors.Is(errImpatient, context.Canceled) {
			t.Fatalf("impatient caller error = %v, want context.Canceled", errImpatient)
		}
		if errPatient != nil {
			t.Fatalf("patient caller error = %v, want an offer", errPatient)
		}
		if n := alpha.calls.Load(); n != 1 {
			t.Fatalf("supplier called %d times, want 1", n)
		}
	})
}

func TestCompleteResultsAreCached(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		alpha := &fakeSupplier{name: "alpha", delay: 10 * time.Millisecond, price: 1000, stock: 1}
		a := newAggregator(t, aggregator.Options{CacheTTL: time.Second, CacheMaxEntries: 100}, alpha)

		if r, _ := a.Best(t.Context(), "sku-1"); r.Cached {
			t.Fatal("first answer marked as cached")
		}
		if r, _ := a.Best(t.Context(), "sku-1"); !r.Cached {
			t.Fatal("second answer within TTL not served from cache")
		}
		if n := alpha.calls.Load(); n != 1 {
			t.Fatalf("supplier called %d times, want 1", n)
		}

		time.Sleep(time.Second)
		if r, _ := a.Best(t.Context(), "sku-1"); r.Cached {
			t.Fatal("answer served from cache after TTL")
		}
	})
}

func TestPartialResultsAreCachedBriefly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		alpha := &fakeSupplier{name: "alpha", delay: 10 * time.Millisecond, price: 1000, stock: 1}
		broken := &fakeSupplier{name: "broken", delay: 10 * time.Millisecond, err: errors.New("boom")}
		a := newAggregator(t, aggregator.Options{
			CacheTTL:        time.Minute,
			PartialCacheTTL: 500 * time.Millisecond,
			CacheMaxEntries: 100,
		}, alpha, broken)

		_, _ = a.Best(t.Context(), "sku-1")
		r, _ := a.Best(t.Context(), "sku-1")
		if !r.Cached || alpha.calls.Load() != 1 {
			t.Fatalf("partial result not cached for PartialCacheTTL: cached=%v, calls=%d", r.Cached, alpha.calls.Load())
		}

		// Well before CacheTTL, the broken supplier gets another chance.
		time.Sleep(500 * time.Millisecond)
		r, _ = a.Best(t.Context(), "sku-1")
		if r.Cached || alpha.calls.Load() != 2 {
			t.Fatalf("partial result outlived PartialCacheTTL: cached=%v, calls=%d", r.Cached, alpha.calls.Load())
		}
	})
}

func TestZeroCacheTTLDisablesPartialCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broken := &fakeSupplier{name: "broken", delay: 10 * time.Millisecond, err: errors.New("boom")}
		a := newAggregator(t, aggregator.Options{
			PartialCacheTTL: time.Second, // ignored: CacheTTL is zero
			CacheMaxEntries: 100,
		}, broken)

		_, _ = a.Best(t.Context(), "sku-1")
		_, _ = a.Best(t.Context(), "sku-1")
		if n := broken.calls.Load(); n != 2 {
			t.Fatalf("supplier called %d times, want 2: CacheTTL=0 must disable all caching", n)
		}
	})
}

func TestFailuresAreLoggedOncePerFanOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(reqid.Handler{Handler: slog.NewTextHandler(&buf, nil)})
		alpha := &fakeSupplier{name: "alpha", delay: 10 * time.Millisecond, price: 1000, stock: 1}
		broken := &fakeSupplier{name: "broken", delay: 10 * time.Millisecond, err: errors.New("boom")}
		a := newAggregator(t, aggregator.Options{Logger: logger}, alpha, broken)

		var wg sync.WaitGroup
		for i := range 10 {
			ctx := reqid.With(t.Context(), fmt.Sprintf("req-%d", i))
			wg.Go(func() { _, _ = a.Best(ctx, "sku-1") })
		}
		wg.Wait()

		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("got %d log lines for one fan-out, want 1:\n%s", len(lines), buf.String())
		}
		for _, want := range []string{"supplier=broken", "reason=unavailable", "request_id=req-"} {
			if !strings.Contains(lines[0], want) {
				t.Errorf("log line lacks %q: %s", want, lines[0])
			}
		}
	})
}
