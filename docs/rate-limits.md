# Request rate limits

The inference plane can bound how often a caller may ask. The limit is opt-in:
without a rate the listener serves every request, exactly as before.

## Enabling it

```sh
go-router -addr 127.0.0.1:20128 -ingress-rate-limit 20 -ingress-rate-burst 40 \
  -generic-chat-provider custom -generic-chat-base-url https://api.example.com/v1 \
  -generic-chat-models my-model -generic-chat-journal "$HOME/go-router-chat-journal"
```

- `-ingress-rate-limit` — requests per second, `0` (the default) disables
  limiting, and the maximum is 100000.
- `-ingress-rate-burst` — bucket capacity in requests, `1` to 100000. `0` (the
  default) derives it from the rate, rounded up, so a steady-state limit needs
  one flag only.

The bucket starts full: a burst is an allowance, not a warm-up penalty. Tokens
refill at the configured rate and never exceed the burst.

A malformed combination stops the node before it binds anything, and the
diagnostic is a fixed line with no configured value:

```
{"level":"ERROR","msg":"invalid ingress rate limit configuration"}
```

A burst without a rate is an error rather than a silently ignored flag.

## What a caller sees

| Request | Result |
|---|---|
| An inference request while a whole token is available | served normally |
| An inference request with no whole token | `429`, `Retry-After` in whole seconds (never below one), `Cache-Control: no-store`, body `{"error":{"message":"rate limit exceeded","request_id":"<id>"}}` |
| `GET /healthz`, `GET /readyz` | always served, and they never spend a token |
| A request that starts during a drain | `503 draining` — the drain wins before the bucket is consulted |
| A local request with a foreign `Host` or any `Origin` | `403 invalid local request` |
| A request without a valid ingress key | `401` — authentication runs first, so it never spends a token |
| The management and metrics listeners | unchanged: they do not use this limiter |

A refused request never reaches handler state: no dispatch intent is recorded,
no upstream is contacted, and the response never echoes the path, a header or a
body. A refused request that carried a body is closed rather than drained, so a
large upload cannot hold the listener open. The refusal is counted in the
request metrics with `status="429"` and appears in the access log with its
request identifier.

## Ordering

```
observability middleware (drain gate, request ID, metrics, access log)
  └─ local Host/Origin check        (local inference listeners only)
       └─ ingress authentication
            └─ request rate limit
                 └─ route mux
```

Each layer refuses before the next one spends anything: a drain costs no token,
a locality failure costs no token, and an unauthenticated request costs no
token. That is why the limiter sits after authentication rather than before it —
otherwise an unauthenticated flood would exhaust the bucket and starve
authenticated callers.

## What this is not

- **Not per caller.** One bucket serves the whole listener, so a noisy caller
  can exhaust it for everyone. Per-caller fairness needs a front end or a future
  per-identity bucket.
- **Not a quota, a meter or a billing input.** Metrics are not settlement; the
  durable journal and the store own those facts.
- **Not a concurrency limit.** Admission slots (`-chat-max-in-flight`) bound how
  many provider calls may be in flight; the rate limit bounds how often new
  requests may start. They are complementary.
- **Not a replacement for authentication or TLS.** A rate limit does not make an
  unauthenticated listener safe to publish; see
  [`docs/ingress-auth.md`](ingress-auth.md).

## Deployment notes

- Set the rate from the upstream's real capacity, not from the node's: the point
  is to protect the upstream and the node's own work.
- Leave headroom in the burst for retries from well-behaved clients; a burst of
  one turns every concurrent client into a `429`.
- See [ADR 0010](adr/0010-inference-listener-limits.md) for the decision and its
  alternatives, and `internal/ratelimit/README.md` for the contract.
