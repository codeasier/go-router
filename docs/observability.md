# Observability and operations

A go-router node exposes three kinds of operator signal: Prometheus metrics,
structured JSON logs and health endpoints. All of them are derived from evidence
the node already holds — an HTTP response, a durable dispatch intent, a
published configuration snapshot — and none of them carries a request body,
header, query value, URL or credential. See
[ADR 0006](adr/0006-observability.md) for the decisions and
[`internal/observability`](../internal/observability/README.md) for the exact
metric set.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-metrics-addr` | unset | Numeric loopback `address:port` for `GET /metrics`. Unset means no metrics route and no profiling route. |
| `-pprof` | `false` | Mount `/debug/pprof` on `-metrics-addr`. Requires `-metrics-addr`. |
| `-drain-timeout` | `10s` | Graceful drain deadline for in-flight responses, bounded to `1s`–`10m`. |

The metrics listener must be a numeric loopback address with a nonzero port and
must not reuse the inference or management port; a bad configuration is refused
before anything else is opened. It serves the exposition and, only with
`-pprof`, profiles. It never serves inference or management routes, and it is
not authenticated: it is loopback-only and its metric labels contain no secret,
no identifier and no path. Do not bind it beyond loopback; put a scrape proxy in
front of it for a fleet. The listener counts its own requests in metrics but
keeps no access log, no readiness gate and no drain gate, so a scrape stays
available while the node drains.

`-pprof` is a debugging tool with a real cost: `/debug/pprof/heap` and
`/debug/pprof/goroutine?debug=2` can surface process memory, which may include
configured bearer keys and buffered request bodies, and `/debug/pprof/cmdline`
echoes the command line. Enable it only where every local user is trusted, and
note that a CPU profile window is bounded to 120 seconds.

## Health endpoints

| Endpoint | Meaning |
|---|---|
| `GET /healthz` | Liveness: the process is serving. Independent of readiness. |
| `GET /readyz` | Readiness: the node can serve inference now. `503` with `{"ready":false}` and an `X-Go-Router-Readiness-Reason` header when it cannot. |
| `GET /admin/v1/status` | Node status; `ready` is identity readiness *and* published readiness, so it also reports a drain. |

Readiness is evidence, not optimism:

- A configuration-driven mode (`-config`, synthetic or managed VolceAPI) is ready
  only when the accepted snapshot has routable provider routes. A snapshot with
  no routable model is `503`.
- A flag-configured provider mode is ready because startup validation already
  refused anything else; an invalid configuration exits non-zero instead of
  serving.
- A rejected reload keeps the previously accepted snapshot serving, so readiness
  does not flap. The rejection appears in `go_router_config_reloads_total` and
  in the log.
- The bare listener with no provider configuration is never ready.
- During a drain readiness is withdrawn with reason `draining`.

## Drain

On `SIGINT` or `SIGTERM` the node:

1. stops configuration reloads and fences the managed writer;
2. marks the drain, withdraws readiness and sets `go_router_draining` to `1`;
3. refuses requests that start afterwards with `503` and `Connection: close`,
   while `/healthz`, `/readyz` and `/admin/v1/status` keep answering;
4. calls `http.Server.Shutdown` on the inference and management listeners
   concurrently with one shared `-drain-timeout`, so an in-flight response —
   including a stream — finishes instead of being truncated, and a slow
   inference stream cannot consume the budget a management reply needs;
5. records `go_router_drain_duration_seconds` and, if the deadline was reached,
   `go_router_drain_forced_total`, and logs one `drained` line with
   `duration_ms` and `forced`;
6. closes the metrics listener last, so a scrape can observe the drain.

## Logs

Logs are JSON on stdout. One line per request — including `/healthz` and
`/readyz` — carries `request_id`, `listener`, `method`, `route` (an allowlisted
template), `status`, `request_bytes`, `response_bytes`, `duration_ms` and
`stream`. One line per finished dispatch attempt carries `request_id`,
`attempt_id`, `provider`, `model`, `connection_id`, `operation`, `execution`,
`complete`, `http_status` and `duration_ms`. Request IDs are locally allocated
and returned in `X-Request-ID`; an inbound `X-Request-ID` is deleted, never
trusted and never forwarded. The two middleware-owned refusals (drain gate,
failed identifier allocation) answer before an identifier exists and therefore
log without one. A panic after a partial response is logged and counted as
`aborted`, never as the status that was already written.

## Error envelopes

Every JSON error envelope written by a gateway handler carries the request
identifier as `request_id`, last inside the `error` object, and it is the same
value as the `X-Request-ID` response header:

```json
{"error":{"message":"invalid upstream response","request_id":"5f0c…"}}
```

A stream that fails after the first chunk cannot change its HTTP status, so its
terminal error frame carries the identifier too. An envelope written by a
handler that runs without instrumentation has no identifier and gains no
member — an empty correlation key would be worse than none.

Text/plain refusals are not envelopes and keep their bodies: the management
API, the metrics listener, the local Host/Origin check, and the two
middleware-owned refusals that answer before an identifier exists (the drain
gate and a failed identifier allocation).

## Scraping

```
curl -s http://127.0.0.1:20133/metrics
```

The exposition is `text/plain; version=0.0.4; charset=utf-8`. Metric names and series are
emitted in a stable order, and each metric keeps at most 512 series: an
unexpected label set is dropped and counted in
`go_router_metrics_series_dropped_total` rather than growing memory.

Metrics are not settlement. They must never be used for billing, quota or
exactly-once accounting; the durable journal and the store own those facts. A
provider health gauge is derived from attempt evidence: `EXECUTED` marks the
upstream reachable, `UNKNOWN` marks it ambiguous, and `NOT_SENT` or
`REJECTED_WITHOUT_EXECUTION` — neither of which carries an upstream response —
leave the gauge untouched.
