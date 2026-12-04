package supplier_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Uki7991/price-aggregator/internal/offer"
	"github.com/Uki7991/price-aggregator/internal/supplier"
)

func newClient(t *testing.T, h http.HandlerFunc) *supplier.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cfg := supplier.Config{Name: "alpha", BaseURL: srv.URL + "/", Currency: "USD"}
	return supplier.NewClient(cfg, supplier.NewHTTPClient(time.Second, 4))
}

func isStatus(code int) func(error) bool {
	return func(err error) bool {
		var se *supplier.StatusError
		return errors.As(err, &se) && se.Code == code
	}
}

func TestOfferOK(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/offers/sku%2F1" {
			t.Errorf("path = %q, want /offers/sku%%2F1", r.URL.EscapedPath())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"price": 1299, "currency": "USD", "stock": 4}`))
	})

	got, err := c.Offer(t.Context(), "sku/1")
	if err != nil {
		t.Fatalf("Offer() error = %v", err)
	}
	want := offer.Offer{Supplier: "alpha", SKU: "sku/1", Price: 1299, Currency: "USD", Stock: 4}
	if got != want {
		t.Fatalf("Offer() = %+v, want %+v", got, want)
	}
}

func TestOfferErrors(t *testing.T) {
	jsonNotFound := func(contentType string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error": "no offer"}`))
		}
	}
	tests := []struct {
		name    string
		handler http.HandlerFunc
		check   func(error) bool
	}{
		{
			name:    "JSON 404 means no offer",
			handler: jsonNotFound("application/json"),
			check:   func(err error) bool { return errors.Is(err, offer.ErrNoOffer) },
		},
		{
			name:    "JSON 404 with charset means no offer",
			handler: jsonNotFound("application/json; charset=utf-8"),
			check:   func(err error) bool { return errors.Is(err, offer.ErrNoOffer) },
		},
		{
			// A wrong base URL or a proxy page: the supplier is broken, not
			// out of stock.
			name:    "plain-text 404 is a status error",
			handler: func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
			check:   isStatus(http.StatusNotFound),
		},
		{
			name: "500 is a status error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "boom", http.StatusInternalServerError)
			},
			check: isStatus(http.StatusInternalServerError),
		},
		{
			name: "redirect is not followed",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/elsewhere" {
					t.Error("client followed a redirect")
				}
				http.Redirect(w, r, "/elsewhere", http.StatusFound)
			},
			check: isStatus(http.StatusFound),
		},
		{
			name: "wrong currency is rejected",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"price": 1299, "currency": "EUR", "stock": 4}`))
			},
			check: func(err error) bool { return errors.Is(err, offer.ErrInvalid) },
		},
		{
			name: "broken JSON",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"price": `))
			},
			check: func(err error) bool { return err != nil && !errors.Is(err, offer.ErrNoOffer) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newClient(t, tt.handler)
			_, err := c.Offer(t.Context(), "sku-1")
			if !tt.check(err) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// "." and ".." survive url.PathEscape and would be resolved as path segments
// on the way to the supplier, so the client refuses them outright.
func TestOfferRejectsDotSegments(t *testing.T) {
	var calls atomic.Int32
	c := newClient(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) })

	for _, sku := range []string{"", ".", ".."} {
		if _, err := c.Offer(t.Context(), sku); err == nil || errors.Is(err, offer.ErrNoOffer) {
			t.Errorf("Offer(%q) error = %v, want a request error", sku, err)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("supplier was called %d times for invalid SKUs", n)
	}
}

// A slow supplier must not hold us past our deadline.
func TestOfferRespectsContext(t *testing.T) {
	c := newClient(t, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // never answers; returns when the client gives up
	})

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Offer(ctx, "sku-1")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Offer() error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Offer() took %v, want about 50ms", elapsed)
	}
}

// slowTransport answers every request after delay and records how many
// requests were in flight at once. It needs no network, so it runs inside a
// synctest bubble with a fake clock.
type slowTransport struct {
	delay             time.Duration
	inFlight, peak, n atomic.Int32
}

func (s *slowTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s.n.Add(1)
	now := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for {
		p := s.peak.Load()
		if now <= p || s.peak.CompareAndSwap(p, now) {
			break
		}
	}
	select {
	case <-time.After(s.delay):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"price": 100, "currency": "USD", "stock": 1}`)),
		Request:    r,
	}, nil
}

func TestMaxInFlightQueuesExtraRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &slowTransport{delay: 100 * time.Millisecond}
		c := supplier.NewClient(
			supplier.Config{Name: "alpha", BaseURL: "http://alpha.test", Currency: "USD", MaxInFlight: 2},
			&http.Client{Transport: tr},
		)

		start := time.Now()
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if _, err := c.Offer(t.Context(), "sku-1"); err != nil {
					t.Errorf("Offer() error = %v", err)
				}
			})
		}
		wg.Wait()

		if p := tr.peak.Load(); p != 2 {
			t.Fatalf("peak in-flight requests = %d, want 2", p)
		}
		// 5 requests, 2 at a time, 100ms each: three rounds.
		if elapsed := time.Since(start); elapsed != 300*time.Millisecond {
			t.Fatalf("5 requests took %v, want 300ms", elapsed)
		}
	})
}

func TestMaxInFlightWaitEndsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &slowTransport{delay: time.Second}
		c := supplier.NewClient(
			supplier.Config{Name: "alpha", BaseURL: "http://alpha.test", Currency: "USD", MaxInFlight: 1},
			&http.Client{Transport: tr},
		)

		var wg sync.WaitGroup
		wg.Go(func() { _, _ = c.Offer(t.Context(), "sku-1") }) // holds the only slot for 1s
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := c.Offer(ctx, "sku-2")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 50*time.Millisecond {
			t.Fatalf("Offer() = %v after %v, want DeadlineExceeded after 50ms", err, time.Since(start))
		}
		if n := tr.n.Load(); n != 1 {
			t.Fatalf("transport saw %d requests, want 1: the queued one must not be sent", n)
		}
		wg.Wait()
	})
}
