// Package supplier is the HTTP client for a supplier's offers API.
//
// The API contract: GET {base}/offers/{sku} returns
//   - 200 with {"price": 1299, "currency": "USD", "stock": 3}, or
//   - 404 with a JSON body (Content-Type: application/json) when the supplier
//     has no offer for the SKU.
//
// A 404 without JSON is treated as an error, not as "no offer": it usually
// means a wrong base URL or a proxy's error page, and reading it as "no
// offer" would hide a broken supplier behind honest-looking 404s.
package supplier

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Uki7991/price-aggregator/internal/offer"
)

// maxBody caps how much of a response we read, so a broken or hostile
// supplier cannot exhaust our memory.
const maxBody = 1 << 20

// StatusError is returned when a supplier answers with an unexpected status.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("unexpected status %d", e.Code)
}

// Config describes one supplier.
type Config struct {
	Name     string
	BaseURL  string
	Currency string // offers in any other currency are rejected
	// MaxInFlight caps concurrent requests to this supplier, so a traffic
	// spike on our side queues here instead of landing on the supplier. It
	// counts requests, not connections, so it holds for HTTP/2 too, where
	// many requests share one connection. Zero means no cap.
	MaxInFlight int
}

// Client asks one supplier for offers.
type Client struct {
	name     string
	baseURL  string
	currency string
	slots    chan struct{} // nil when there is no cap
	http     *http.Client
}

// NewClient returns a client for one supplier. hc can be shared between
// clients; see NewHTTPClient.
func NewClient(cfg Config, hc *http.Client) *Client {
	c := &Client{
		name:     cfg.Name,
		baseURL:  strings.TrimRight(cfg.BaseURL, "/"),
		currency: cfg.Currency,
		http:     hc,
	}
	if cfg.MaxInFlight > 0 {
		c.slots = make(chan struct{}, cfg.MaxInFlight)
	}
	return c
}

// NewHTTPClient returns an http.Client for many short calls to a few hosts.
// Share one client between suppliers: its Transport holds the connection pool.
// idlePerHost is how many idle connections to keep per supplier; set it to at
// least the usual number of concurrent requests to one supplier, or the pool
// keeps closing and reopening connections.
func NewHTTPClient(timeout time.Duration, idlePerHost int) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// The default is 2 idle connections per host and 100 in total. Both make a
	// busy service reopen connections to its suppliers all the time.
	t.MaxIdleConnsPerHost = idlePerHost
	t.MaxIdleConns = 0 // no total limit; the per-host limit bounds it
	return &http.Client{
		Timeout:   timeout,
		Transport: t,
		// The API has no redirects. Following one would hide a misconfigured
		// base URL and could send our requests somewhere unexpected.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Name returns the supplier's name.
func (c *Client) Name() string { return c.name }

type payload struct {
	Price    int64  `json:"price"`
	Currency string `json:"currency"`
	Stock    int    `json:"stock"`
}

// Offer returns the supplier's offer for sku, offer.ErrNoOffer if there is
// none, or an error. It stops as soon as ctx is done.
func (c *Client) Offer(ctx context.Context, sku string) (offer.Offer, error) {
	// PathEscape leaves "." and ".." as they are, and servers or proxies on the
	// way would resolve them as path segments: /offers/.. is /.
	if sku == "" || sku == "." || sku == ".." {
		return offer.Offer{}, fmt.Errorf("invalid sku %q", sku)
	}

	if c.slots != nil {
		select {
		case c.slots <- struct{}{}:
			defer func() { <-c.slots }()
		case <-ctx.Done():
			// The budget ran out while we queued: report it as the timeout it is.
			return offer.Offer{}, fmt.Errorf("wait for a free slot: %w", context.Cause(ctx))
		}
	}

	u := c.baseURL + "/offers/" + url.PathEscape(sku)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return offer.Offer{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return offer.Offer{}, fmt.Errorf("request: %w", err)
	}
	defer func() {
		// Read what is left (bounded) so the connection can return to the pool.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
		_ = resp.Body.Close()
	}()

	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound && isJSON(resp.Header):
		return offer.Offer{}, offer.ErrNoOffer
	default:
		return offer.Offer{}, &StatusError{Code: resp.StatusCode}
	}

	var p payload
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&p); err != nil {
		return offer.Offer{}, fmt.Errorf("decode: %w", err)
	}
	o := offer.Offer{
		Supplier: c.name,
		SKU:      sku,
		Price:    p.Price,
		Currency: p.Currency,
		Stock:    p.Stock,
	}
	if err := o.Validate(c.currency); err != nil {
		return offer.Offer{}, err
	}
	return o, nil
}

// isJSON reports whether the response says its body is JSON. It accepts
// parameters such as "; charset=utf-8".
func isJSON(h http.Header) bool {
	mt, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	return err == nil && mt == "application/json"
}
