# price-aggregator

A small Go service that finds the best price for a SKU across several supplier APIs within a fixed time budget.

`GET /v1/offers/{sku}/best` asks every supplier in parallel and waits at most `REQUEST_BUDGET` (300 ms by default). It returns the cheapest in-stock offer among the suppliers that answered in time. A slow or failing supplier does not fail the request: it is listed in `failed`.

The problem mirrors a "buybox" service on a marketplace: show the buyer the best offer from many sellers, fast, even when some sellers' systems are slow. It is a portfolio project for practising Go concurrency and production-style HTTP services. It was developed with Claude Code as a pair programmer.

## What it shows

- **Fan-out with one deadline.** All suppliers are called at once under a single `context.WithTimeout`. Late suppliers are cancelled, and a buffered channel lets them exit, so no goroutines leak.
- **Partial results.** You get the answers that arrived in time, and failures are reported with a coarse reason. Raw errors stay in the logs, one line per failed supplier per fan-out.
- **Request coalescing.** `singleflight` turns N concurrent requests for the same SKU into one call per supplier. The shared call is detached from any single client's cancellation.
- **Bounded cache.** A generic `cache.TTL[K, V]` with a size cap. Complete results live for `CACHE_TTL`, results with failed suppliers for the much shorter `PARTIAL_CACHE_TTL`, so a supplier that is down does not turn every request into a new fan-out.
- **Protecting suppliers.** Coalescing, the cache and a cap on concurrent requests per supplier (`SUPPLIER_MAX_IN_FLIGHT`) bound our outgoing load. The cap counts requests, not connections, so it also holds for HTTP/2.
- **Production HTTP basics:**
  - server and client timeouts; the client does not follow redirects;
  - bounded body reads and connection reuse;
  - graceful shutdown on SIGTERM that flips readiness first;
  - request IDs (UUIDv7) and structured JSON logs (`log/slog`); a log handler adds `request_id` to every line;
  - JSON errors with stable codes;
  - panic recovery;
  - pprof on a separate debug port.
- **Standard library first.** The only dependency is `golang.org/x/sync`.
- **Tests.** Table-driven tests, `httptest`, an end-to-end test, and `testing/synctest` for timing. Under the fake clock a 5-second supplier delay costs no real time, and the test fails if a goroutine leaks.
- **CI.** `go vet`, `go test -race`, golangci-lint, govulncheck and the Docker build.

## API

```
GET /v1/offers/sku-3/best
```

```json
{
  "sku": "sku-3",
  "best": {"supplier": "alpha", "sku": "sku-3", "price": 3297, "currency": "USD", "stock": 10},
  "offers": [
    {"supplier": "alpha", "sku": "sku-3", "price": 3297, "currency": "USD", "stock": 10},
    {"supplier": "beta", "sku": "sku-3", "price": 6181, "currency": "USD", "stock": 1}
  ],
  "failed": [{"supplier": "gamma", "reason": "timeout"}],
  "partial": true,
  "cached": false
}
```

Prices are in minor units (cents). `offers` is sorted best first: in stock, then cheaper, then more stock, then supplier name. A failed supplier's `reason` is `timeout`, `invalid_offer` or `unavailable`.

Errors have a stable `code` for programs and a message for people:

```json
{
  "code": "upstream_timeout",
  "error": "no offer in stock among the suppliers that answered in time",
  "failed": [{"supplier": "gamma", "reason": "timeout"}]
}
```

| Status | `code` | When |
|---|---|---|
| 200 | | At least one offer in stock. `partial` is true if some suppliers failed. |
| 400 | `invalid_sku` | The SKU is not 1–64 letters, digits, `.`, `_` or `-` starting with a letter or digit. |
| 404 | `not_found` | Every supplier answered and none has the SKU in stock. |
| 502 | `upstream_unavailable` | No offer, and suppliers failed with errors. |
| 504 | `upstream_timeout` | No offer, and at least one supplier did not answer within the budget. |
| 499 | `client_closed` | The client cancelled the request. Logged as 499, as nginx does. |
| 500 | `internal` | A bug. Details are in the logs. |

The service returns 404 only when every supplier answered. If some of them failed, they might have had the item, so the answer is 502 or 504. Unknown paths and wrong methods get the standard library's plain-text 404 and 405.

Other endpoints:
- `GET /healthz` is liveness.
- `GET /readyz` is readiness. It returns 503 once shutdown starts.
- `DEBUG_ADDR` serves pprof under `/debug/pprof/`.

### Supplier contract

`GET {url}/offers/{sku}` returns 200 with `{"price": 1299, "currency": "USD", "stock": 3}`, or 404 with a JSON body (`Content-Type: application/json`) when the supplier has no offer. A 404 without JSON counts as a failure, not as "no offer": it usually means a wrong URL or a proxy error page. A gateway that answers unknown paths with a JSON 404 still looks like "no offer"; the contract cannot tell the two apart. Redirects are not followed.

## Run

With Docker: three fake suppliers, one of them often slower than the budget.

```sh
docker compose up --build
curl localhost:8080/v1/offers/sku-1/best
```

Without Docker (bash):

```sh
NAME=alpha ADDR=:9001 go run ./cmd/fakesupplier &
NAME=beta ADDR=:9002 MAX_LATENCY=250ms go run ./cmd/fakesupplier &
SUPPLIERS=alpha=http://localhost:9001,beta=http://localhost:9002 go run ./cmd/aggregator
```

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `SUPPLIERS` | (required) | `name=url` pairs, comma-separated |
| `ADDR` | `:8080` | API listen address |
| `CURRENCY` | `USD` | Offers in other currencies are rejected |
| `REQUEST_BUDGET` | `300ms` | Total time for one fan-out |
| `SUPPLIER_TIMEOUT` | `250ms` | HTTP client timeout per supplier call |
| `SUPPLIER_MAX_IN_FLIGHT` | `64` | Concurrent requests per supplier; extra requests wait for a free slot until the budget runs out. `0` means no cap |
| `CACHE_TTL` | `2s` | How long complete results are cached; `0s` disables all caching |
| `PARTIAL_CACHE_TTL` | `500ms` | How long results with failed suppliers are cached; never longer than `CACHE_TTL` |
| `CACHE_MAX_ENTRIES` | `10000` | Cache size cap |
| `DRAIN_DELAY` | `0s` | Pause between "not ready" and shutdown, so the load balancer can stop routing. Behind Kubernetes set it to about `5s` |
| `SHUTDOWN_TIMEOUT` | `10s` | How long to wait for in-flight requests |
| `DEBUG_ADDR` | (empty) | pprof listener, for example `localhost:6060` |
| `LOG_LEVEL` | `INFO` | `DEBUG`, `INFO`, `WARN` or `ERROR` |

The fake supplier reads `NAME`, `ADDR`, `MIN_LATENCY`, `MAX_LATENCY` and `ERROR_RATE`.

## Layout

```
cmd/aggregator       wiring: config, logger, HTTP server, graceful shutdown
cmd/fakesupplier     demo supplier API
internal/offer       domain: Offer, validation, ranking (the only place these rules live)
internal/supplier    HTTP client for a supplier API
internal/aggregator  fan-out, budget, singleflight, cache, error classification
internal/cache       generic TTL cache with a size cap
internal/httpapi     routes, JSON, status codes, middleware
internal/reqid       request ID in the context and in every log line
internal/config      configuration from environment variables
```

Design decisions and trade-offs are in [docs/DESIGN.md](docs/DESIGN.md).

## Tests

```sh
go test ./...
go test -race ./...   # needs cgo (a C compiler)
```

## Not done yet

- Prometheus metrics: latency per supplier, outcomes, cache hit rate.
- Retries with jitter for failed supplier calls, within the remaining budget.
- A circuit breaker per supplier.
- A shared cache (Redis) when running more than one replica.

## License

MIT
