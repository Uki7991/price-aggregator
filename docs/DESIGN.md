# Design notes

## Requirements

- Answer within a fixed budget, even when suppliers are slow. A late answer is worth less than a fast answer that covers most suppliers.
- Never report "not found" when we simply didn't hear from everyone.
- Protect suppliers from our traffic spikes. Do not protect them from our users.
- Stay simple enough to read in one sitting.

## Fan-out with one budget

`aggregator.collect` starts one goroutine per supplier under a single `context.WithTimeout(budget)` and waits for replies or the deadline, whichever comes first.

- **Buffered channel, one slot per supplier.** When the budget runs out, we stop reading. A supplier that answers later can still send into its slot and exit. An unbuffered channel here would leak one goroutine per late supplier on every request.
- **`defer cancel()`.** Returning from `collect` cancels the context, so suppliers that are still working stop and their HTTP requests are aborted.
- **We stop waiting at the deadline even if a supplier ignores its context.** The `select` on `ctx.Done()` does not depend on suppliers behaving well. Suppliers that have not answered are recorded with the context's cause, normally `DeadlineExceeded`.
- **Two timeouts.** `REQUEST_BUDGET` bounds the whole fan-out. `SUPPLIER_TIMEOUT` bounds a single HTTP call and also protects any other code that uses the client. With the defaults (300 ms and 250 ms), a hung supplier is cut by the client timeout first.

## Error classification

| Outcome | Status | `code` | Why |
|---|---|---|---|
| At least one in-stock offer | 200 (`partial` if some failed) | | Some answer beats no answer |
| Everyone answered, nothing in stock | 404 | `not_found` | Only now is "not found" true |
| No offer, a supplier timed out | 504 | `upstream_timeout` | The supplier might have had stock |
| No offer, suppliers returned errors | 502 | `upstream_unavailable` | Same, but the cause is upstream errors |

The caller's own deadline (if something in front of the handler sets one) also maps to 504. A client that hangs up gets 499 with code `client_closed`. Usually nobody reads it, but a client that only half-closed the connection does, and without an explicit status net/http would send it an empty 200.

Clients get a coarse reason per failed supplier (`timeout`, `invalid_offer`, `unavailable`). `aggregator.Reason` is the one place that decides it, for both the response and the logs. The raw error goes only to the logs, because it contains internal URLs.

Every error body has a stable `code` and a human message. Programs should branch on `code`; the message may change. The mux's own 404 (unknown path) and 405 (wrong method) stay plain text. A catch-all `/` route could make them JSON, but it would also turn every 405 into a 404, which is worse.

## singleflight and cancellation

Popular SKUs get many concurrent requests. `singleflight.Group.DoChan` makes them share one fan-out.

The subtle part is cancellation. If the shared fan-out used the first caller's context, that client hanging up would fail every request waiting on the same SKU. So the fan-out runs under `context.WithoutCancel(ctx)`: it keeps the request's values and drops its cancellation, and the budget still bounds it. Each caller waits on its own context, so a client that hangs up returns at once without affecting the others.

`TestCallerCancellationDoesNotCancelSharedFanOut` covers this. It calls `synctest.Wait()` after starting the impatient caller, so that caller is guaranteed to be the one that starts the fan-out. Without that, the other caller almost always got there first, and the test passed with the bug present in 50 of 50 runs.

The shared `Result` is read by several goroutines, so it is treated as immutable. `Cached` is set on a copy.

## Cache

| Result | Cached for | Default |
|---|---|---|
| Complete: every supplier answered | `CACHE_TTL` | 2 s |
| Partial: some suppliers failed or timed out | `PARTIAL_CACHE_TTL`, never longer than `CACHE_TTL` | 500 ms |

A partial result is cached only briefly, so a supplier that recovers is seen again soon. It is still cached: otherwise one supplier that is down would make every request for every SKU a new fan-out to all suppliers, which is exactly when they can least afford it. `CACHE_TTL=0` disables both.

The TTL is given on each `Set`, so one cache holds both kinds. It is per process and bounded by `CACHE_MAX_ENTRIES`. When it is full, `Set` sweeps expired entries, which is O(n) under the lock. If nothing has expired, the new value is simply not cached. With many replicas, each one has its own cache. A shared Redis cache is the next step if hit rate matters.

## Protecting suppliers

Three things bound how hard we hit a supplier:

1. **singleflight**: at most one fan-out per SKU at a time per replica.
2. **The cache**, including short-lived partial results.
3. **`SUPPLIER_MAX_IN_FLIGHT`** (default 64): a semaphore per supplier client. Above it, requests wait for a free slot, and the budget cuts them off if they wait too long; they are reported as timeouts. By Little's law, 64 requests in flight with 100 ms answers carry about 640 requests per second per supplier per replica.

The cap counts requests, not connections. An earlier version used `Transport.MaxConnsPerHost`, which limits connections and so does nothing against HTTP/2, where many requests share one connection. A review caught it.

## HTTP details

- **Server.** `ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout` and `IdleTimeout` are all set. `http.ListenAndServe` has none of them.
- **Client.** One `http.Client` is shared by all suppliers, because its `Transport` holds the connection pool. The idle pool is sized for the in-flight cap: `MaxIdleConnsPerHost` is raised from the default of 2, and the total limit `MaxIdleConns` (100 by default, shared by all suppliers) is removed, so a busy service reuses connections instead of reopening them. Redirects are not followed (`http.ErrUseLastResponse`): the supplier API has none, and following one would hide a wrong base URL.
- **Supplier 404.** Only a 404 with a JSON `Content-Type` means "no offer". A plain-text 404 is usually a wrong URL or a proxy page; treating it as "no offer" would make a broken supplier look healthy and turn a 502 into a false 404.
- **SKU in the URL.** The API accepts SKUs that start with a letter or digit, so `.` and `..` (which arrive as `%2E%2E`) are rejected with 400. The supplier client refuses them too: `url.PathEscape` leaves dots as they are, and a proxy on the way would resolve `/offers/..` to `/`.
- **Responses.**
  - The body is read through `io.LimitReader` (1 MiB), so a broken or hostile supplier cannot exhaust memory.
  - The rest of the body is drained before `Close`, so the connection goes back to the pool.
  - A non-2xx status is an error, because `http.Client.Do` does not treat it as one.

## Logging

- `reqid.Handler` wraps the JSON handler and adds `request_id` from the context to every record, so no call site has to pass it.
- Supplier failures are logged by the aggregator once per fan-out, not once per waiting caller. Those lines carry the request ID of the caller that started the fan-out.
- The access log records the status that was actually sent. For a cancelled request that is 499 (see above); before that fix, abandoned requests showed up as 200.

## Shutdown

On SIGTERM:
1. `/readyz` starts returning 503.
2. The service waits `DRAIN_DELAY`, so the load balancer or Kubernetes endpoints stop sending traffic.
3. `Server.Shutdown` stops accepting connections and waits up to `SHUTDOWN_TIMEOUT` for in-flight requests.

`DRAIN_DELAY` defaults to 0 so local runs stop at once. Behind Kubernetes set it to about 5 s: endpoints are updated asynchronously after the pod gets SIGTERM, and without the pause new requests still arrive at a server that has stopped accepting them.

After the signal arrives, `signal.NotifyContext`'s `stop()` is called, so a second Ctrl+C kills the process immediately.

## Testing approach

- **Domain rules** (`offer`): table-driven, including a check that the ranking does not depend on reply order.
- **Timing** (`aggregator`, `cache`): `testing/synctest`. The clock is fake and only moves when every goroutine in the bubble is blocked, so a 5-second supplier delay costs no real time and the elapsed time can be asserted exactly. `synctest.Test` also fails if a goroutine is still blocked at the end, so a leak in the fan-out fails the test.
- **HTTP client** (`supplier`): `httptest.Server` with real responses, errors, redirects, plain-text and JSON 404s, and a server that never answers. The in-flight cap is tested with a fake transport inside `synctest`, so the peak concurrency and the elapsed time are exact.
- **HTTP layer** (`httpapi`): status codes and error codes, request IDs, 499 for cancelled requests, panics.
- **End to end** (`httpapi`): real API, aggregator, clients and HTTP suppliers, one of them too slow.

The fixes from the code review have tests that fail when the fix is reverted; this was checked by reverting each one. One has no automated test: the fake supplier's graceful shutdown.
