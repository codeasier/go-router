# internal/observability

Operator-facing signals for one node: a dependency-free Prometheus text
exposition, request and attempt identifiers for structured logs, a published
readiness and a drain gate.

Nothing in this package may influence dispatch, retry, fallback or settlement.
Every signal is derived from evidence that already exists — an HTTP response, a
durable dispatch intent, a published configuration snapshot — and every label
value comes from a bounded enumeration or from operator-configured route
metadata. No request or response body, header, query value, URL or credential is
ever recorded. See [ADR 0006](../../docs/adr/0006-observability.md).

## Metrics

`NewMetrics()` builds the fixed metric set and publishes `go_router_build_info`.
`Handler()` serves `GET /metrics` as `text/plain; version=0.0.4; charset=utf-8`
with `Cache-Control: no-store` and refuses every other method.

| Metric | Type | Labels |
|---|---|---|
| `go_router_requests_total` | counter | `listener`, `method`, `route`, `status` |
| `go_router_request_duration_seconds` | histogram | `listener`, `route` |
| `go_router_request_bytes_total` | counter | `listener`, `route` |
| `go_router_response_bytes_total` | counter | `listener`, `route` |
| `go_router_sse_streams_total` | counter | `listener`, `route` |
| `go_router_inflight_requests` | gauge | `listener` |
| `go_router_attempts_started_total` | counter | `provider` |
| `go_router_attempts_total` | counter | `provider`, `execution` |
| `go_router_attempt_duration_seconds` | histogram | `provider` |
| `go_router_upstream_responses_total` | counter | `provider`, `class` |
| `go_router_provider_health` | gauge | `provider` |
| `go_router_provider_last_attempt_timestamp_seconds` | gauge | `provider` |
| `go_router_attempt_outcomes_unattributed_total` | counter | `execution` |
| `go_router_attempt_tracking_dropped_total` | counter | — |
| `go_router_config_reloads_total` | counter | `result` |
| `go_router_ready` | gauge | — |
| `go_router_draining` | gauge | — |
| `go_router_drain_duration_seconds` | gauge | — |
| `go_router_drain_forced_total` | counter | — |
| `go_router_metrics_series_dropped_total` | counter | — |
| `go_router_metrics_misuse_total` | counter | — |
| `go_router_build_info` | gauge | `version`, `commit`, `date` |

Invariants:

- `status` is bounded (`1xx`…`5xx`, `other`, `aborted`); `class` on
  `go_router_upstream_responses_total` is bounded to `1xx`…`5xx` and `other`,
  because it is only recorded for a response that carries a status.
- `route` is an allowlisted template (`RouteLabel`); an identifier in a path
  collapses to `{id}`, `{model}` or `other`.
- `execution` is one of the four evidence classes.
- `provider` is an operator-configured namespace. There is deliberately no
  per-model, per-connection or per-request label.
- Each metric keeps at most 512 series. A new label set beyond that is dropped
  and counted in `go_router_metrics_series_dropped_total`; an inconsistent label
  arity is dropped and counted in `go_router_metrics_misuse_total`. Neither ever
  panics or blocks a request.

## Identifiers and logs

`NewRequestID` allocates a 128-bit hex identifier. The middleware never reads an
inbound `X-Request-ID` — it deletes the header from the request it forwards —
returns its own in the response header and binds it to the request context
(`RequestID`, `WithRequestID`, `Logger`, `WithLogger`). The wired inference paths
prefer that identifier for `Intent.RequestID` while every attempt keeps its own
unique `AttemptID`, so an access log line, its attempt lines and the durable
intents correlate without ever reusing an attempt ID.

Two middleware-owned refusals (the drain gate and a failed identifier
allocation) answer without a request ID and therefore log without one. A panic
after a partial response, and a hijacked connection, are recorded as `aborted`
rather than as the status that was already written. An unread body on a `413` is
closed by the middleware, because net/http's early-close signal cannot pass
through the response wrapper.

One access log line per request:

```
{"msg":"http request","request_id":"…","listener":"inference","method":"POST",
 "route":"/v1/chat/completions","status":200,"request_bytes":57,
 "response_bytes":128,"duration_ms":31,"stream":true}
```

One line per finished attempt, from `AttemptObserver`:

```
{"msg":"dispatch attempt","request_id":"…","attempt_id":"…","provider":"custom",
 "model":"demo/chat","connection_id":"conn-7","operation":"chat",
 "execution":"EXECUTED","complete":true,"http_status":200,"duration_ms":28}
```

Both carry only bounded enumerations, locally allocated identifiers and
counters. A path, query, header, body, URL or credential is never a field.

## Readiness and drain

`Readiness` starts unready; a caller must publish positive evidence. The reason
is sanitized to printable ASCII and bounded, because it is returned in the
`X-Go-Router-Readiness-Reason` header. A nil `Readiness` is unready.

`Drain.Start` marks the drain once. The middleware then refuses requests that
*start* afterwards with `503` and `Connection: close`, except `/healthz`,
`/readyz` and `/admin/v1/status`, which stay observable. In-flight responses are
never cancelled or truncated.

## Attempt observer

`NewAttemptObserver(metrics, logger)` implements `attemptlog.Observer`. It
remembers in-flight intents (bounded by `maxTrackedAttempts`) so a final
observation can be attributed to its provider, and it measures the time from the
durable intent to the final observation. An outcome whose intent this process
did not track is counted as unattributed instead of inventing a provider.

Provider health follows evidence only: `EXECUTED` sets `1`, `UNKNOWN` sets `0`,
and both `NOT_SENT` and `REJECTED_WITHOUT_EXECUTION` leave the gauge untouched —
neither carries an upstream response, so neither proves reachability.

## Tests

`go test ./internal/observability/` covers exposition well-formedness, ordering,
escaping, histograms, the series bound, label misuse, provider-health semantics,
request identifiers (including stripping an inbound one), log hygiene (no body,
header or query marker), the drain gate and its refusal bytes, streaming and
flushing through `http.ResponseController`, hijack, an unread oversized body,
aborted requests, readiness sanitization and the attempt observer.
