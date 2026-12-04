// Package aggregator asks every supplier for a SKU in parallel, within a fixed
// time budget, and picks the best offer among the suppliers that answered in
// time.
package aggregator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Uki7991/price-aggregator/internal/cache"
	"github.com/Uki7991/price-aggregator/internal/offer"
)

// Supplier is anything that can quote a price for a SKU.
type Supplier interface {
	Name() string
	Offer(ctx context.Context, sku string) (offer.Offer, error)
}

// Errors returned by Best when there is no offer to show.
var (
	ErrNotFound    = errors.New("no offer in stock")
	ErrTimeout     = errors.New("suppliers did not answer within the budget")
	ErrUnavailable = errors.New("suppliers failed")
)

// Failure is a supplier that did not give a usable answer.
type Failure struct {
	Supplier string
	Err      error
}

// Result is the outcome of one fan-out. Concurrent callers share the same
// Result (through singleflight and the cache), so treat it as read-only.
type Result struct {
	SKU      string
	Best     offer.Offer
	Found    bool
	Offers   []offer.Offer // every valid offer, best first
	Failures []Failure     // sorted by supplier name
	Cached   bool
}

// Partial reports whether some suppliers did not give a usable answer.
func (r Result) Partial() bool { return len(r.Failures) > 0 }

// Err explains why a result has no offer. We only claim "not found" when every
// supplier answered: if some of them failed, they might have had stock.
func (r Result) Err() error {
	switch {
	case r.Found:
		return nil
	case !r.Partial():
		return ErrNotFound
	case slices.ContainsFunc(r.Failures, func(f Failure) bool { return IsTimeout(f.Err) }):
		return ErrTimeout
	default:
		return ErrUnavailable
	}
}

// IsTimeout reports whether err is a deadline or network timeout.
func IsTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

// Reason is a short, stable name for why a supplier failed: "timeout",
// "invalid_offer" or "unavailable". It is safe to show to clients, unlike the
// error itself, which may contain internal URLs.
func Reason(err error) string {
	switch {
	case IsTimeout(err):
		return "timeout"
	case errors.Is(err, offer.ErrInvalid):
		return "invalid_offer"
	default:
		return "unavailable"
	}
}

// Options configure an Aggregator.
type Options struct {
	// Budget is the total time for one fan-out. Required.
	Budget time.Duration
	// CacheTTL is how long a complete result (every supplier answered) is
	// cached. Zero disables the cache entirely.
	CacheTTL time.Duration
	// PartialCacheTTL is how long a result with failed suppliers is cached.
	// Keep it short: a supplier that recovers should be seen soon. It still
	// matters, because without it a supplier that is down makes every request
	// fan out again. Capped at CacheTTL.
	PartialCacheTTL time.Duration
	CacheMaxEntries int
	// Logger receives one warning per failed supplier per fan-out. Nil
	// discards them.
	Logger *slog.Logger
}

// Aggregator finds the best offer across suppliers.
type Aggregator struct {
	suppliers  []Supplier
	budget     time.Duration
	ttl        time.Duration
	partialTTL time.Duration
	cache      *cache.TTL[string, Result]
	group      singleflight.Group
	log        *slog.Logger
}

// New returns an Aggregator. It needs at least one supplier, unique non-empty
// supplier names and a positive budget.
func New(suppliers []Supplier, opts Options) (*Aggregator, error) {
	if len(suppliers) == 0 {
		return nil, errors.New("aggregator: no suppliers")
	}
	if opts.Budget <= 0 {
		return nil, fmt.Errorf("aggregator: budget must be positive, got %s", opts.Budget)
	}
	seen := make(map[string]bool, len(suppliers))
	for _, s := range suppliers {
		name := s.Name()
		if name == "" {
			return nil, errors.New("aggregator: supplier with an empty name")
		}
		if seen[name] {
			// collect tracks replies by name; a duplicate would be lost.
			return nil, fmt.Errorf("aggregator: duplicate supplier %q", name)
		}
		seen[name] = true
	}

	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Aggregator{
		suppliers:  slices.Clone(suppliers),
		budget:     opts.Budget,
		ttl:        opts.CacheTTL,
		partialTTL: min(opts.PartialCacheTTL, opts.CacheTTL),
		cache:      cache.NewTTL[string, Result](opts.CacheMaxEntries),
		log:        log,
	}, nil
}

// Best returns the best offer for sku. When it returns an error from this
// package, the Result is still filled in and says which suppliers failed.
// When ctx ends first, it returns ctx's error and an empty Result.
func (a *Aggregator) Best(ctx context.Context, sku string) (Result, error) {
	if r, ok := a.cache.Get(sku); ok {
		r.Cached = true
		return r, r.Err()
	}

	// Concurrent requests for the same SKU share one fan-out instead of
	// multiplying the load on suppliers. The fan-out is detached from the
	// first caller's cancellation: otherwise one client hanging up would fail
	// every request waiting on the same SKU. The budget still bounds it.
	// WithoutCancel keeps the context's values, so log lines carry the first
	// caller's request ID.
	ch := a.group.DoChan(sku, func() (any, error) {
		fctx := context.WithoutCancel(ctx)
		r := a.collect(fctx, sku)
		a.logFailures(fctx, r)
		if r.Partial() {
			a.cache.Set(sku, r, a.partialTTL)
		} else {
			a.cache.Set(sku, r, a.ttl)
		}
		return r, nil
	})

	select {
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case res := <-ch:
		r := res.Val.(Result)
		return r, r.Err()
	}
}

// logFailures writes one line per failed supplier. It runs once per fan-out,
// not once per caller, so a popular SKU does not multiply the log volume.
func (a *Aggregator) logFailures(ctx context.Context, r Result) {
	for _, f := range r.Failures {
		a.log.LogAttrs(ctx, slog.LevelWarn, "supplier failed",
			slog.String("sku", r.SKU),
			slog.String("supplier", f.Supplier),
			slog.String("reason", Reason(f.Err)),
			slog.Any("err", f.Err),
		)
	}
}

type reply struct {
	supplier string
	offer    offer.Offer
	err      error
}

// collect asks all suppliers at once and waits at most for the budget.
func (a *Aggregator) collect(ctx context.Context, sku string) Result {
	ctx, cancel := context.WithTimeout(ctx, a.budget)
	defer cancel() // tells suppliers that are still working to stop

	// The channel has room for every supplier, so a late supplier can always
	// send its reply and exit, even after we stopped reading. With an
	// unbuffered channel every late supplier would leak a goroutine.
	replies := make(chan reply, len(a.suppliers))
	pending := make(map[string]bool, len(a.suppliers))
	for _, s := range a.suppliers {
		pending[s.Name()] = true
		go func() {
			o, err := s.Offer(ctx, sku)
			replies <- reply{supplier: s.Name(), offer: o, err: err}
		}()
	}

	res := Result{SKU: sku}
	for len(pending) > 0 {
		select {
		case r := <-replies:
			delete(pending, r.supplier)
			switch {
			case r.err == nil:
				res.Offers = append(res.Offers, r.offer)
			case errors.Is(r.err, offer.ErrNoOffer):
				// A valid answer: this supplier has nothing to sell.
			default:
				res.Failures = append(res.Failures, Failure{Supplier: r.supplier, Err: r.err})
			}
		case <-ctx.Done():
			// Whoever has not answered yet failed for the context's reason:
			// normally the budget ran out (DeadlineExceeded).
			for name := range pending {
				res.Failures = append(res.Failures, Failure{Supplier: name, Err: context.Cause(ctx)})
			}
			clear(pending)
		}
	}

	slices.SortFunc(res.Offers, offer.Compare)
	slices.SortFunc(res.Failures, func(x, y Failure) int { return cmp.Compare(x.Supplier, y.Supplier) })
	res.Best, res.Found = offer.Best(res.Offers)
	return res
}
