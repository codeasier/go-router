# 0010 — Inference listener limits: request rate and socket deadlines

- Status: Accepted
- Date: 2026-12-05
- Deciders: go-router implementation agent
- Scope: M1.1 scope item "Request IDs, body limits, and rate limits" and the
  HTTP server skeleton (issue #2)

## Context

Every inference route already bounded its own request body, and admission slots
bounded how many provider calls could be in flight at once. Neither bounds how
*often* a caller can ask: a loop that sends one small request after another
costs a full upstream attempt each time, and nothing on the node refused it.
M1.1 lists rate limits as in scope, and the gap was open.

The socket bounds were uneven for the same reason. The local inference
listeners, the management listener and the metrics listener all set
`ReadTimeout`, `IdleTimeout` and `MaxHeaderBytes`. The default inference
listener — the one an operator can bind to a non-loopback address — set only
`ReadHeaderTimeout`, so a slow request body, an idle connection and an
oversized header set were all unbounded.

## Decision

### 1. One token bucket per inference listener, opt-in

`internal/ratelimit` holds a token bucket over the monotonic clock: a request
proceeds when a whole token is available, tokens refill at the configured rate
and never exceed the burst, and the bucket starts full so a burst is an
allowance rather than a warm-up penalty. Configuration is two flags,
`-ingress-rate-limit` (requests per second, `0` disables) and
`-ingress-rate-burst` (capacity, `0` derives it from the rate). Both are
validated with fixed bounds, and a burst without a rate is a configuration
error rather than a silently ignored flag.

The limiter is applied by `internal/server` to the two inference listener
constructors only, and it runs **inside** request instrumentation, **after**
ingress authentication and **outside** the route mux:

```
observability middleware (drain gate, request ID, metrics, access log)
  └─ local Host/Origin check        (local inference listeners only)
       └─ ingress authentication
            └─ request rate limit
                 └─ route mux
```

So a refusal is counted, logged and identified; a drain refuses work before the
bucket is consulted; a foreign `Host` or any `Origin` is still a locality
failure; an unauthenticated request cannot spend the tokens of an authenticated
caller; and a refused request never reaches handler state, so no dispatch intent
is recorded and no upstream is contacted.

Liveness and readiness probes are exempt, exactly as they are exempt from
authentication and from the drain gate: a supervisor must be able to observe a
node that is shedding load. The refusal is `429` with `Retry-After` in whole
seconds (never below one), `Cache-Control: no-store` and the envelope
`{"error":{"message":"rate limit exceeded","request_id":"<id>"}}`; a refused
request that carried a body is closed rather than drained. The management and
metrics listeners do not use the limiter.

### 2. Socket deadlines on the default inference listener

The default inference listener now sets `ReadTimeout` (10s), `IdleTimeout` (30s)
and `MaxHeaderBytes` (16 KiB) alongside its existing `ReadHeaderTimeout` (5s) —
the same values the local inference listeners already use.

`WriteTimeout` stays unset on purpose. A streamed completion may legitimately
outlive any fixed deadline, and cutting it off would truncate a response the
node has already committed to; the drain deadline and the per-attempt context
deadlines bound the work instead. The local inference listeners keep their
existing write deadlines, which are deliberately longer than their bounded
upstream attempts.

## Consequences

- A deployment can bound the request rate of its inference plane without a
  front end. A deployment that sets no rate keeps its previous behaviour
  exactly.
- One bucket per listener is coarse on purpose: a noisy caller can exhaust the
  bucket for everyone on that listener. Per-caller fairness needs a front end or
  a future per-identity bucket, and this change does not pretend to provide it.
- A refusal is visible as `status="429"` in the existing request counter; no
  dedicated Prometheus series was added, because the status label already
  carries the signal and a new series would need its own bound and tests.
- The limiter is not a quota, a meter or a billing input. Metrics are not
  settlement, and the durable journal and the store own those facts.
- A request that arrives during a drain is still refused as `503 draining`
  without spending a token, and an unauthenticated request is still refused as
  `401` without spending one.
- The default inference listener no longer accepts an unbounded header set, an
  unbounded idle connection or an unbounded slow body. A caller that needs a
  longer upload window must use a front end or a local listener with its own
  reviewed deadline.

## Alternatives rejected

- **Per-key or per-client buckets.** A per-key bucket would require the
  authenticator to report which key matched, which ADR 0008 deliberately keeps
  unobservable; a per-client bucket would key on a source address that is
  trivially shared or spoofed behind a proxy.
- **An always-on limit.** Every loopback pilot, test and smoke would need a
  configured rate, and a wrong default would throttle legitimate local traffic.
- **Limiting before authentication.** An unauthenticated flood would exhaust the
  bucket and starve authenticated callers.
- **Rate limiting the management and metrics listeners.** Different trust
  boundaries; the management listener has its own keys and the metrics listener
  is loopback-only by construction.
- **A `WriteTimeout` on the inference listener.** It truncates committed
  streams, which is a correctness failure, not a hardening win.
- **A global body cap in middleware.** Each route already caps its own body with
  a route-appropriate limit, and a middleware cap would either duplicate or
  contradict them.
