# 0008 — Service API-key authentication for ingress

- Status: Accepted
- Date: 2026-12-04
- Deciders: go-router implementation agent
- Scope: M1.1 remainder (issue #2)

## Context

`docs/GOALS.md` G5 requires "Service API-key authentication for ingress", and
M1.1's acceptance criteria require that unauthorized requests are rejected
consistently. The inference plane had no authentication at all: every route —
model listing, Chat, Responses, Messages, Embeddings — answered any caller that
could reach the listener, and the only protection was the loopback restriction of
the provider and synthetic modes plus a Host/Origin check that
`docs/generic-chat-pilot.md` states is not authentication.

The management listener already had a key model worth reusing: keys are validated
for length and grammar, only SHA-256 digests are retained, every candidate is
compared in constant time, and no diagnostic ever contains a key.

## Decision

Add `internal/ingress` and apply it to the two inference listener constructors.

1. **Opt-in.** Authentication is enabled by supplying keys through
   `GO_ROUTER_INGRESS_KEYS` (comma separated) and/or
   `GO_ROUTER_INGRESS_KEYS_FILE` (one key per line, owner-only regular file, no
   symlink, bounded size). With neither variable set the listener keeps its
   previous behaviour exactly. A present-but-empty value is a configuration
   error, never a silent fallback to no authentication.
2. **Digest-only, constant time.** Keys are validated (32–256 characters, the
   same bearer grammar as the management keys), must be distinct, and are
   bounded to 64. Only SHA-256 digests are retained and every digest is compared
   for every request, so neither the stored state nor the comparison order
   reveals which key matched. Multiple keys exist so a rotation has no gap.
3. **Position in the chain.** Authentication runs *inside* request
   instrumentation and *outside* the route mux. A refusal therefore already has
   a request identifier, is counted in metrics, appears in the access log, and
   never reaches handler state — no dispatch intent is recorded. A drain still
   refuses work before any key is examined, and the local Host/Origin check
   still runs first, so a foreign request is refused as a locality failure
   rather than as an authentication challenge.
4. **Probes stay open.** `/healthz` and `/readyz` are exempt: a supervisor or
   load balancer must be able to observe a node before it holds a key. They
   expose no request content and no model.
5. **One refusal shape.** `401` with `WWW-Authenticate: Bearer`,
   `Cache-Control: no-store` and the fixed envelope
   `{"error":{"message":"unauthorized","request_id":"<id>"}}`. The presented
   value, the path and every configured key are absent from the body, and a
   rejected request with a body is closed rather than drained.
6. **Management and metrics are untouched.** The management listener keeps its
   own key model; the metrics listener stays loopback-only and unauthenticated,
   with pprof off by default. Neither adopts the inference key set.
7. **A warning, not a refusal, for an unauthenticated public bind.** A node
   without ingress keys on a non-loopback address logs a warning. Refusing would
   break the documented quick start; the warning makes the exposure visible.

## Consequences

- A deployment that publishes the inference listener can now require a
  credential. A deployment that does not configure keys is unchanged, and its
  exposure is unchanged — loopback and Host checks remain the only boundary.
- A caller must send exactly one `Authorization: Bearer` header. Query and
  cookie credentials are not accepted, so a key cannot leak into a URL, a
  referrer or an access log of a front end.
- Handler-level error envelopes still carry the request identifier in the
  `X-Request-ID` response header rather than in the JSON body; only the
  authentication refusal includes it in the body. Changing every envelope would
  touch every error writer and several exact-body tests, so it stays a separate
  change.
- Rate limiting is still absent. Admission slots bound concurrency, not request
  rate; that remains open under M1.1.
- The default listener still has no `ReadTimeout`, `WriteTimeout` or
  `MaxHeaderBytes`; hardening it is a separate change with its own review.

## Alternatives rejected

- **Authenticate outside instrumentation.** A refusal would have no request
  identifier, no metric and no access-log line, and a drain would be bypassed.
- **Require a key always.** Breaks every existing loopback deployment, test and
  smoke, and turns a local rehearsal into a credential-management problem.
- **Accept the key in a query parameter or a cookie.** Leaks into URLs, logs
  and caches; the header is the only accepted carrier.
- **Compare keys as strings.** Keeps plaintext keys in memory and makes the
  comparison order observable.
- **Apply the inference keys to the management and metrics listeners.** They
  have different trust boundaries and would silently gain a second key set.
