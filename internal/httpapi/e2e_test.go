package httpapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Uki7991/price-aggregator/internal/aggregator"
	"github.com/Uki7991/price-aggregator/internal/httpapi"
	"github.com/Uki7991/price-aggregator/internal/supplier"
)

// TestEndToEnd wires the real pieces together: HTTP API, aggregator, supplier
// clients and real HTTP suppliers (httptest servers), one of them too slow.
func TestEndToEnd(t *testing.T) {
	supplierServer := func(price int, delay time.Duration) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"price": %d, "currency": "USD", "stock": 3}`, price)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}

	hc := supplier.NewHTTPClient(time.Second, 4)
	agg, err := aggregator.New([]aggregator.Supplier{
		supplier.NewClient(supplier.Config{Name: "alpha", BaseURL: supplierServer(1500, 0), Currency: "USD"}, hc),
		supplier.NewClient(supplier.Config{Name: "beta", BaseURL: supplierServer(1200, 10*time.Millisecond), Currency: "USD"}, hc),
		supplier.NewClient(supplier.Config{Name: "slow", BaseURL: supplierServer(100, 5*time.Second), Currency: "USD"}, hc),
	}, aggregator.Options{Budget: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	api := httptest.NewServer(httpapi.New(agg, discardLogger()).Handler())
	t.Cleanup(api.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.URL+"/v1/offers/sku-1/best", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	var body struct {
		Best struct {
			Supplier string `json:"supplier"`
			Price    int    `json:"price"`
		} `json:"best"`
		Partial bool `json:"partial"`
		Failed  []struct {
			Supplier string `json:"supplier"`
			Reason   string `json:"reason"`
		} `json:"failed"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || body.Best.Supplier != "beta" || body.Best.Price != 1200 {
		t.Fatalf("status %d, best %+v; want 200 and beta at 1200", resp.StatusCode, body.Best)
	}
	if !body.Partial || len(body.Failed) != 1 || body.Failed[0].Supplier != "slow" || body.Failed[0].Reason != "timeout" {
		t.Fatalf("failed = %+v, want the slow supplier timed out", body.Failed)
	}
}
