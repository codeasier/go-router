# internal/ingress

Service API-key authentication for the inference plane.

## Contract

- `New(keys)` validates a key set — 32–256 characters from `A-Za-z0-9._~+/-`
  with optional trailing `=`, mutually distinct, at most 64 — and retains only
  SHA-256 digests. Every error is fixed text; no key is ever echoed.
- `Wrap(next)` authenticates every request except `/healthz` and `/readyz`.
  A nil `*Authenticator` returns `next` unchanged, so an unconfigured listener
  keeps its previous behaviour exactly.
- A refusal is `401` with `WWW-Authenticate: Bearer`, `Cache-Control: no-store`
  and `{"error":{"message":"unauthorized","request_id":"<id>"}}` when
  instrumentation has already allocated an identifier. A rejected request that
  carried a body is closed rather than drained.

## Where it sits

`internal/server` applies it to the two inference constructors only, inside
request instrumentation and outside the route mux:

```
observability middleware (drain gate, request ID, metrics, access log)
  └─ local Host/Origin check        (local inference listeners only)
       └─ ingress authentication
            └─ route mux
```

So a refusal is counted, logged and identified, never reaches handler state (no
dispatch intent, no upstream call), a drain refuses work before any key is
examined, and a foreign `Host` or any `Origin` is still a locality failure
rather than an authentication challenge. The management and metrics listeners do
not use it.

## Key sources

`cmd/go-router/ingress.go` reads `GO_ROUTER_INGRESS_KEYS` (comma separated)
and/or `GO_ROUTER_INGRESS_KEYS_FILE` (one key per line, `#` comments, absolute
path, regular file, no symlink, owner-only, bounded). Neither variable set means
authentication is off; a present-but-empty variable is an error. See
`docs/ingress-auth.md` and ADR 0008.
