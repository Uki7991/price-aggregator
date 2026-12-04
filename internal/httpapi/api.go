// Package httpapi is the service's HTTP layer: routes, request validation,
// JSON responses and mapping domain errors to status codes. Business rules
// live in the aggregator and offer packages, not here.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"sync/atomic"

	"github.com/Uki7991/price-aggregator/internal/aggregator"
	"github.com/Uki7991/price-aggregator/internal/offer"
)

// Finder finds the best offer for a SKU. *aggregator.Aggregator implements it.
type Finder interface {
	Best(ctx context.Context, sku string) (aggregator.Result, error)
}

// API serves the HTTP endpoints.
type API struct {
	finder Finder
	log    *slog.Logger
	ready  atomic.Bool
}

// New returns an API that is ready to serve.
func New(f Finder, log *slog.Logger) *API {
	a := &API{finder: f, log: log}
	a.ready.Store(true)
	return a
}

// SetReady switches /readyz. On shutdown it goes false first, so the load
// balancer stops sending new requests before the server stops.
func (a *API) SetReady(ready bool) { a.ready.Store(ready) }

// Handler returns the routes wrapped in middleware.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/offers/{sku}/best", a.best)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", a.readyz)
	return requestID(accessLog(a.log, recoverer(a.log, mux)))
}

// The first character must be a letter or digit, so "." and ".." (which a
// client can send as %2E%2E) never reach a supplier's URL as a path segment.
var skuPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type failureJSON struct {
	Supplier string `json:"supplier"`
	Reason   string `json:"reason"`
}

type bestResponse struct {
	SKU     string        `json:"sku"`
	Best    offer.Offer   `json:"best"`
	Offers  []offer.Offer `json:"offers"`
	Failed  []failureJSON `json:"failed,omitempty"`
	Partial bool          `json:"partial"`
	Cached  bool          `json:"cached"`
}

// errorResponse is the body of every error. Code is stable and meant for
// programs; Error is for people and may change.
type errorResponse struct {
	Code   string        `json:"code"`
	Error  string        `json:"error"`
	Failed []failureJSON `json:"failed,omitempty"`
}

func (a *API) best(w http.ResponseWriter, r *http.Request) {
	sku := r.PathValue("sku")
	if !skuPattern.MatchString(sku) {
		writeError(w, http.StatusBadRequest, "invalid_sku",
			"sku must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit", nil)
		return
	}

	res, err := a.finder.Best(r.Context(), sku)
	failed := failures(res)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, bestResponse{
			SKU:     res.SKU,
			Best:    res.Best,
			Offers:  res.Offers,
			Failed:  failed,
			Partial: res.Partial(),
			Cached:  res.Cached,
		})
	case errors.Is(err, context.Canceled):
		// The client hung up. Usually nobody reads this, but a client that
		// only half-closed the connection does, and without an explicit status
		// net/http would send it an empty 200.
		writeError(w, statusClientClosed, "client_closed", "request canceled by the client", nil)
	case errors.Is(err, aggregator.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "no supplier has this SKU in stock", nil)
	case errors.Is(err, aggregator.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "upstream_timeout",
			"no offer in stock among the suppliers that answered in time", failed)
	case errors.Is(err, aggregator.ErrUnavailable):
		writeError(w, http.StatusBadGateway, "upstream_unavailable",
			"no offer in stock among the suppliers that answered; some failed", failed)
	default:
		a.log.ErrorContext(r.Context(), "find best offer", "sku", sku, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error", nil)
	}
}

// failures turns supplier errors into coarse reasons for the client. Raw
// errors contain internal URLs, so they only go to the logs, which the
// aggregator writes once per fan-out.
func failures(res aggregator.Result) []failureJSON {
	if len(res.Failures) == 0 {
		return nil
	}
	out := make([]failureJSON, 0, len(res.Failures))
	for _, f := range res.Failures {
		out = append(out, failureJSON{Supplier: f.Supplier, Reason: aggregator.Reason(f.Err)})
	}
	return out
}

func (a *API) readyz(w http.ResponseWriter, _ *http.Request) {
	if !a.ready.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func writeError(w http.ResponseWriter, status int, code, msg string, failed []failureJSON) {
	writeJSON(w, status, errorResponse{Code: code, Error: msg, Failed: failed})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status is already sent; if encoding fails there is nothing to fix.
	_ = json.NewEncoder(w).Encode(v)
}
