package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/Uki7991/price-aggregator/internal/aggregator"
	"github.com/Uki7991/price-aggregator/internal/httpapi"
	"github.com/Uki7991/price-aggregator/internal/offer"
	"github.com/Uki7991/price-aggregator/internal/reqid"
)

type finderFunc func(ctx context.Context, sku string) (aggregator.Result, error)

func (f finderFunc) Best(ctx context.Context, sku string) (aggregator.Result, error) {
	return f(ctx, sku)
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func serve(t *testing.T, f httpapi.Finder, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	httpapi.New(f, discardLogger()).Handler().ServeHTTP(rec, req)
	return rec
}

func get(t *testing.T, path string) *http.Request {
	t.Helper()
	return httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
}

func TestBestOK(t *testing.T) {
	best := offer.Offer{Supplier: "beta", SKU: "sku-1", Price: 1100, Currency: "USD", Stock: 2}
	f := finderFunc(func(_ context.Context, sku string) (aggregator.Result, error) {
		return aggregator.Result{
			SKU:      sku,
			Best:     best,
			Found:    true,
			Offers:   []offer.Offer{best},
			Failures: []aggregator.Failure{{Supplier: "gamma", Err: context.DeadlineExceeded}},
		}, nil
	})

	rec := serve(t, f, get(t, "/v1/offers/sku-1/best"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body)
	}
	var body struct {
		Best    offer.Offer `json:"best"`
		Partial bool        `json:"partial"`
		Failed  []struct {
			Supplier, Reason string
		} `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if body.Best != best || !body.Partial || len(body.Failed) != 1 || body.Failed[0].Reason != "timeout" {
		t.Fatalf("unexpected body: %s", rec.Body)
	}
}

func TestBestErrors(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		path     string
		err      error
		want     int
		wantCode string // "" for responses that are not ours (the mux's 405)
	}{
		{"not found", "GET", "/v1/offers/sku-1/best", aggregator.ErrNotFound, http.StatusNotFound, "not_found"},
		{"suppliers timed out", "GET", "/v1/offers/sku-1/best", aggregator.ErrTimeout, http.StatusGatewayTimeout, "upstream_timeout"},
		{"caller's deadline", "GET", "/v1/offers/sku-1/best", context.DeadlineExceeded, http.StatusGatewayTimeout, "upstream_timeout"},
		{"suppliers failed", "GET", "/v1/offers/sku-1/best", aggregator.ErrUnavailable, http.StatusBadGateway, "upstream_unavailable"},
		{"unexpected error", "GET", "/v1/offers/sku-1/best", errors.New("bug"), http.StatusInternalServerError, "internal"},
		{"space in sku", "GET", "/v1/offers/bad%20sku/best", nil, http.StatusBadRequest, "invalid_sku"},
		{"dot-dot sku", "GET", "/v1/offers/%2E%2E/best", nil, http.StatusBadRequest, "invalid_sku"},
		{"leading dot", "GET", "/v1/offers/.hidden/best", nil, http.StatusBadRequest, "invalid_sku"},
		{"sku too long", "GET", "/v1/offers/" + strings.Repeat("a", 65) + "/best", nil, http.StatusBadRequest, "invalid_sku"},
		{"wrong method", "POST", "/v1/offers/sku-1/best", nil, http.StatusMethodNotAllowed, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := finderFunc(func(context.Context, string) (aggregator.Result, error) {
				return aggregator.Result{}, tt.err
			})
			rec := serve(t, f, httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, nil))
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tt.want, rec.Body)
			}
			if tt.wantCode == "" {
				return
			}
			var body struct{ Code, Error string }
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != tt.wantCode || body.Error == "" {
				t.Fatalf("body = %s, want code %q and a message", rec.Body, tt.wantCode)
			}
		})
	}
}

func TestRequestID(t *testing.T) {
	ok := finderFunc(func(context.Context, string) (aggregator.Result, error) {
		return aggregator.Result{}, aggregator.ErrNotFound
	})

	req := get(t, "/v1/offers/sku-1/best")
	req.Header.Set("X-Request-ID", "abc-123")
	if got := serve(t, ok, req).Header().Get("X-Request-ID"); got != "abc-123" {
		t.Fatalf("X-Request-ID = %q, want the caller's ID echoed", got)
	}

	req = get(t, "/v1/offers/sku-1/best")
	req.Header.Set("X-Request-ID", "not allowed\nin logs")
	got := serve(t, ok, req).Header().Get("X-Request-ID")
	if _, err := uuid.Parse(got); err != nil {
		t.Fatalf("X-Request-ID = %q, want a generated UUID: %v", got, err)
	}
}

// When the client hangs up, the answer is an explicit 499 and the access log
// says the same. Without the explicit status, net/http would send an empty 200
// to a client that only half-closed the connection.
func TestAccessLogClientClosed(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(reqid.Handler{Handler: slog.NewJSONHandler(&buf, nil)})
	f := finderFunc(func(ctx context.Context, _ string) (aggregator.Result, error) {
		return aggregator.Result{}, ctx.Err()
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // the client is already gone
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/offers/sku-1/best", nil)
	req.Header.Set("X-Request-ID", "gone-1")
	rec := httptest.NewRecorder()
	httpapi.New(f, logger).Handler().ServeHTTP(rec, req)
	if rec.Code != 499 || !strings.Contains(rec.Body.String(), `"code":"client_closed"`) {
		t.Fatalf("response = %d %s, want 499 with code client_closed", rec.Code, rec.Body)
	}

	var entry struct {
		Msg       string `json:"msg"`
		Status    int    `json:"status"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("want one JSON log line, got %q: %v", buf.String(), err)
	}
	if entry.Msg != "request" || entry.Status != 499 || entry.RequestID != "gone-1" {
		t.Fatalf("access log = %+v, want status 499 and request_id gone-1", entry)
	}
}

func TestPanicBecomes500(t *testing.T) {
	f := finderFunc(func(context.Context, string) (aggregator.Result, error) { panic("bug") })
	rec := serve(t, f, get(t, "/v1/offers/sku-1/best"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"code":"internal"`) {
		t.Fatalf("body = %s, want the internal error code", rec.Body)
	}
}

func TestReadyz(t *testing.T) {
	api := httpapi.New(finderFunc(nil), discardLogger())
	h := api.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, get(t, "/readyz"))
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz = %d, want 200", rec.Code)
	}

	api.SetReady(false)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, get(t, "/readyz"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz after SetReady(false) = %d, want 503", rec.Code)
	}
}
