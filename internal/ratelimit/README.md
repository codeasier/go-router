# internal/ratelimit

One token bucket per inference listener: a request proceeds when a whole token
is available, tokens refill at the configured rate and never exceed the burst.

## Contract

- `New(rate, burst)` validates a rate in requests per second (0 < rate ≤ 100000)
  and a burst in requests (1 ≤ burst ≤ 100000). The bucket starts full: a burst
  is an allowance, not a warm-up penalty. Errors are fixed text.
- `Allow()` reports whether a request may proceed and, when it may not, how long
  until one whole token exists again. It is safe for concurrent use.
- `Wrap(next, exempt)` refuses with `429`, `Retry-After` in whole seconds (never
  below one), `Cache-Control: no-store` and the envelope
  `{"error":{"message":"rate limit exceeded","request_id":"<id>"}}` when
  instrumentation has already allocated an identifier. A refused request never
  reaches `next`, so no handler state changes and no upstream is contacted, and
  a refused request that carried a body is closed rather than drained. A nil
  `*Limiter` returns `next` unchanged.

## Where it sits

`internal/server` applies it to the two inference listener constructors only,
inside request instrumentation and outside the route mux, **after** ingress
authentication:

```
observability middleware (drain gate, request ID, metrics, access log)
  └─ local Host/Origin check        (local inference listeners only)
       └─ ingress authentication
            └─ request rate limit
                 └─ route mux
```

So a refusal is counted, logged and identified; a drain refuses work first; a
foreign `Host` or any `Origin` is still a locality failure; and an
unauthenticated request cannot spend the tokens of an authenticated caller.
Liveness and readiness probes are exempt, so a supervisor can still observe a
node that is shedding load. The management and metrics listeners do not use it.

## What it is not

It is one bucket per listener, not per key, per client or per route. It is not a
quota, a meter or a billing input, and it does not replace the admission slots
that bound concurrency. Per-caller fairness needs a front end or a future
per-identity bucket.

See ADR 0010 and `docs/rate-limits.md`.
