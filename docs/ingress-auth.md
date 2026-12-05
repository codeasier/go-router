# Ingress authentication

The inference plane can require a service API key. Authentication is opt-in:
without keys the listener behaves exactly as before, which means loopback and
Host checks are its only boundary — and those are not authentication.

## Enabling it

Supply at least one key, then restart the node:

```sh
export GO_ROUTER_INGRESS_KEYS='first-service-key-0123456789abcdef,second-service-key-0123456789ab'
go-router -addr 127.0.0.1:20128 -generic-chat-provider custom \
  -generic-chat-base-url https://api.example.com/v1 -generic-chat-models my-model \
  -generic-chat-journal "$HOME/go-router-chat-journal"
```

Or keep the keys in a file, one per line, with `#` comments and blank lines
ignored. The file must be an absolute path to a regular file that is not a
symlink and is not readable by group or other:

```sh
install -m 0600 /dev/stdin /etc/go-router/ingress-keys <<'KEYS'
# rotation window: both keys are valid
first-service-key-0123456789abcdef
second-service-key-0123456789ab
KEYS
export GO_ROUTER_INGRESS_KEYS_FILE=/etc/go-router/ingress-keys
```

Both sources may be set at once; the union is the accepted set. A key is
32–256 characters from `A-Za-z0-9._~+/-` with optional trailing `=`, must be
distinct from the others, and at most 64 keys are recognized. A present-but-empty
variable, a malformed key, a duplicate, a readable key file or a symlink stops
the node before it binds anything, and the diagnostic never contains a key.

## What a caller sends

```sh
curl -H "Authorization: Bearer $KEY" http://127.0.0.1:20128/v1/models
```

Exactly one `Authorization` header, scheme `Bearer` in any letter case. Query
and cookie credentials are refused, so a key cannot end up in a URL, a referrer
or a front end's access log.

## What is refused, and what is not

| Request | Result |
|---|---|
| Any inference route without a valid key | `401`, `WWW-Authenticate: Bearer`, `Cache-Control: no-store`, body `{"error":{"message":"unauthorized","request_id":"<id>"}}` |
| Duplicate `Authorization` headers, wrong scheme, empty or over-long token | `401` |
| `GET /healthz`, `GET /readyz` | always served, so a probe works without a credential |
| A request that starts during a drain | `503 draining` — the drain wins before any key is examined |
| A local request with a foreign `Host` or any `Origin` | `403 invalid local request` — the locality check runs before authentication |
| The management listener | unchanged: it authenticates with its own keys |
| The metrics listener | unchanged: loopback-only, unauthenticated, pprof off by default |

A refusal is produced before the request reaches a handler: no dispatch intent
is recorded, no upstream is contacted, and nothing about the request body is
read. The refusal is counted in metrics and appears in the access log with its
request identifier, because authentication runs inside request instrumentation.

The response never contains the presented value, a configured key, the path or
any other diagnostic. A rejected request that carried a body is closed rather
than drained, so a large upload cannot hold the listener open.

## Rotation

Add the new key, restart, move callers, remove the old key, restart. Because the
whole set is accepted, both keys work during the window. Keys are held only as
SHA-256 digests and every digest is compared for every request, so a caller
cannot learn which key matched.

## What this does not do

- It does not replace TLS or a front end. Loopback plus a key is still a local
  trust boundary; a cross-host deployment needs an authenticated, encrypted
  front end.
- It does not rate limit. Admission slots bound concurrency, not request rate.
- It does not authorize per model or per route: every configured key reaches
  every inference route of that listener.
- It does not add the request identifier to handler-level error bodies; those
  carry it in the `X-Request-ID` response header.

## Deployment notes

- `deploy/systemd/go-router.env.example` lists both variables.
- A node without keys on a non-loopback address logs a warning at startup.
- See [ADR 0008](adr/0008-ingress-authentication.md) for the decision and its
  alternatives, and `docs/security/SECURITY-CHECKLIST.md` for the review.
