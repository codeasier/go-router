# ADR 0006: observability surface, readiness and drain

- Status: Accepted
- Date: 2026-12-04

## Context

M3.4 ([#17](https://github.com/codeasier/go-router/issues/17)) makes a
long-running node operable: Prometheus metrics, structured JSON logs with
request and attempt identifiers, optional pprof, a liveness/readiness split and
graceful drain metrics. [GOALS](../GOALS.md) requires structured JSON logs,
Prometheus metrics, opt-in pprof and health endpoints, and forbids request or
response bodies and secrets in default logs. [ARCHITECTURE](../ARCHITECTURE.md)
planned `internal/observability` and left three decisions open: whether to add a
metrics client dependency, how a scrape reaches the node, and what readiness
means for a single-instance proxy.

What already exists:

- No metrics, logging or profiling dependency. `go.mod` requires only
  `modernc.org/sqlite`; [ADR 0004](0004-sqlite-driver.md) records how carefully
  a dependency was chosen.
- Two structured log calls and one JSON handler in `cmd/go-router`; no HTTP
  access log, no request-scoped logger.
- No request identifier middleware. Each flight allocates its own identifier
  inside the handler and uses it as both request and attempt ID.
- `/healthz` exists; `/readyz` is hard-coded per listener (`false` on the bare
  listener, unconditionally `true` on several inner muxes), so liveness and
  readiness are not distinguished.
- `serve` drains with a hard-coded 10 s deadline and no drain state.
- The durable dispatch journal ([attemptlog](../../internal/attemptlog/README.md))
  is the only place that sees every attempt's intent and final observation.

## Decision

1. **A dependency-free Prometheus text exposition.** `internal/observability`
   implements counters, gauges and histograms and renders version 0.0.4 text
   itself: stable metric and series ordering, label and help escaping, and a
   per-metric series bound that drops and counts unknown label sets instead of
   growing without limit. `github.com/prometheus/client_golang` was rejected: it
   would add a dependency tree (client, common, procfs) to a node whose only
   other dependency is the SQLite driver, for a fixed metric set that fits in
   one file. Metric names are validated at construction and covered by tests.
2. **A dedicated loopback metrics listener.** `-metrics-addr` (numeric loopback,
   nonzero port, distinct from the inference and management ports) serves
   `GET /metrics` and nothing else, and counts its own requests in metrics
   without an access log, a readiness gate or a drain gate. `-pprof` mounts
   `/debug/pprof` on that listener, is off by default and requires
   `-metrics-addr`; a CPU profile window is bounded to 120 seconds. Because
   importing `net/http/pprof` registers profiles on `http.DefaultServeMux`, the
   `go-router` binary replaces the default mux at init so no listener can
   inherit profiles by accident; the library does not mutate a process global.
   The listener is unauthenticated but loopback-only and carries no secret,
   identifier or path in any label; a fleet deployment must not bind it beyond
   loopback, and a scrape proxy belongs in front of it. `-pprof` exposes process
   memory — heap and goroutine profiles can surface configured bearer keys and
   buffered request bodies — so it is only for hosts where every local user is
   trusted.
3. **Identifiers are locally allocated and correlated.** The middleware
   allocates a 128-bit request ID, deletes any inbound `X-Request-ID` from the
   request it forwards, and returns its own in `X-Request-ID`. The wired
   inference paths (singlepilot, codexflight, embeddingflight, syntheticchat)
   prefer that request ID for `Intent.RequestID` and keep a fresh per-attempt
   `AttemptID`, so a fallback chain shares one request ID across distinct
   attempts, an access log line correlates with its attempt lines and durable
   intents, and the journal still refuses a reused attempt ID. A handler built
   outside the instrumented listener — every unit test, and the flights that are
   not wired into the binary — keeps its previous single identifier.
4. **Logs carry bounded enumerations and counters only.** One access log line
   per request (`request_id`, listener, method, route template, status, request
   and response bytes, duration, stream flag) and one line per finished attempt
   (`request_id`, `attempt_id`, provider, model, connection ID, operation,
   execution class, complete, upstream status, duration). Paths collapse to an
   allowlisted route template, and no body, header, query value, URL, client
   address or credential is ever logged.
5. **Readiness is evidence, liveness is process state.** `/healthz` answers
   while the process serves. `/readyz` answers the published readiness:
   a configuration-driven mode is ready only when the accepted snapshot has
   routable provider routes, a flag-configured mode is ready because startup
   validation already refused anything else, and the bare listener is never
   ready. A rejected reload leaves the previously accepted snapshot serving, so
   readiness does not flap; the rejection is a metric and a log. Management
   status reports identity readiness *and* published readiness, so it also
   reports a drain.
6. **Drain gates new work and never truncates in-flight work.** On SIGINT or
   SIGTERM the node marks the drain, withdraws readiness, refuses requests that
   *start* afterwards (503, `Connection: close`) and only then calls
   `http.Server.Shutdown` with `-drain-timeout` (default 10 s, bounded to
   1 s–10 m). Liveness, readiness and node status keep answering during the
   drain. The metrics listener closes last, so a scrape can observe the drain.
   Drain duration, forced drains and the draining state are metrics, and the
   completed drain is one log line.
7. **Attempt signals come from the journal, not from flight signatures.**
   `attemptlog.Options.Observer` receives each durable intent and final
   observation. An observer must be concurrency-safe, non-blocking and must
   never influence dispatch, retry, fallback or settlement; a panic in it is
   contained after the record is already durable. Provider health is derived
   from that evidence only: `EXECUTED` marks a reachable upstream, `UNKNOWN`
   marks an ambiguous one, and `NOT_SENT` and `REJECTED_WITHOUT_EXECUTION` —
   neither of which carries an upstream response — leave the gauge untouched.

## Consequences

- Operators get request, attempt, retry-class, stream, byte, latency, provider
  health, configuration reload and drain signals from one scrape, with request
  and attempt IDs that correlate logs, journal records and metrics.
- The node gains one optional listener and three flags; without
  `-metrics-addr` there is no metrics route, no pprof route and no behaviour
  change. Instrumented listeners still allocate request IDs and emit an access
  log when a logger is configured.
- Metric cardinality is bounded by design: route templates, methods, status
  classes, execution classes and operator-configured provider namespaces only.
  There is no per-model, per-connection or per-request label, and no histogram
  of upstream bodies. The series bound and its drop counter make an unexpected
  label set visible instead of silent.
- The response wrapper observes status, bytes and streaming without buffering. It
  cannot forward net/http's unexported oversized-body signal, so the middleware
  closes an unread body on `413` itself; a panic after a partial response and a
  hijacked connection are both reported as `aborted` rather than as a status
  that was already written.
- Metrics are not settlement. They are derived from the same evidence the
  journal already holds and must never be used for billing, quota or
  exactly-once accounting.
- Not included: distributed tracing, per-model or per-connection latency
  labels, log sampling or rotation, remote metric push, and a scrape proxy for
  non-loopback collectors. Ingress authentication (#2/#17/#18) and the packaging
  and security review (#18) remain open.
