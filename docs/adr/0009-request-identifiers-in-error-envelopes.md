# 0009 — Request identifiers in every error envelope

- Status: Accepted
- Date: 2026-12-05
- Deciders: go-router implementation agent
- Scope: M1.1 acceptance criterion "Request IDs appear in logs and error
  envelopes" (issue #2)

## Context

Request identifiers were already allocated by the listener middleware, returned
in `X-Request-ID`, and attached to every access-log and attempt-log line. Only
one response body carried them: the ingress authentication refusal added in
ADR 0008. Every other gateway error — a rejected upstream response, an unknown
model, an oversized body, a capacity refusal, a mid-stream failure frame — was
an anonymous map or a raw JSON string literal with no identifier at all.

That left the M1.1 criterion half met, and it left an operator with a client
report and no way to find the request: the header is easy to lose in a proxy, a
SDK or a bug report, and a body is what a caller actually reads.

Ten packages each had their own writer, with four different envelope shapes and
no shared helper. Some of those bodies are asserted byte-for-byte by tests and
by the pinned differential harness, and those handlers run without
instrumentation, so no identifier exists for them.

## Decision

Add `internal/apierr` and route every gateway error envelope through it.

1. **Inside the error object, last.** The identifier is appended as
   `request_id` inside the `error` object, after the existing members, so an
   envelope keeps its shape and its field order. A frame with no error object
   — the grok-cli mid-stream error event — carries it at the top level.
2. **Only when an identifier exists.** An envelope is byte-identical to what it
   was when the context carries none. Handlers mounted without instrumentation
   — unit tests, the pinned differential harness, the synthetic peer — are
   unaffected, and no response ever advertises an empty correlation key.
3. **Mid-stream frames too.** A stream that fails after the first chunk cannot
   change its HTTP status, so its terminal error frame is the only place a
   caller can learn anything; it carries the identifier as well.
4. **One implementation, no new dependency.** `apierr` reads
   `observability.RequestID` and renders ordered, JSON-escaped members.
   Writers that already build a map keep their map — `encoding/json` sorts map
   keys, so adding a member cannot reorder the others — and call
   `apierr.Detail`. Literal writers call `apierr.Object`, `apierr.Flat`,
   `apierr.Frame` or `apierr.Data`.
5. **Text/plain refusals are unchanged.** The management API, the metrics
   listener, the local Host/Origin check and the two middleware-owned refusals
   (drain gate, failed identifier allocation) keep their existing bodies. They
   are not JSON envelopes, and converting them would change a contract that
   admin clients and probes already parse. The identifier remains available to
   them in the `X-Request-ID` response header, except for the two refusals that
   answer before an identifier exists.

## Consequences

- A caller can correlate any gateway error with the access log, the attempt log
  and the metrics from the body alone, and the value always equals the
  `X-Request-ID` header.
- Error bodies grow by roughly 50 bytes. The response-size bounds in the
  handlers are far larger, and no test asserted a tight bound on a body that now
  grows.
- Ten packages take a dependency on `internal/apierr`, which itself depends only
  on the standard library and `internal/observability`. No handler imports
  another handler.
- The generic Chat process smoke now asserts that the identifier is present and
  matches the header instead of comparing the whole envelope to a two-member
  literal.
- Two refusals still have no identifier: a request that arrives during a drain
  and a request whose identifier allocation failed. Both answer before an
  identifier exists; giving the drain refusal one would mean allocating
  randomness for work the node has already decided to refuse.

## Alternatives rejected

- **Always include `request_id`, empty when unknown.** An empty member looks
  like a correlation key that cannot be correlated, and it would break every
  byte-exact assertion in handlers that legitimately have no identifier.
- **Rewrite bodies in middleware.** Buffering a response to inject a member
  breaks streaming, doubles memory for large replies and hides the field from
  the code that owns the envelope.
- **A top-level `request_id` next to `error`.** Inconsistent with the ingress
  refusal, and it invites a client to read a member that some envelopes cannot
  have.
- **Convert text/plain refusals to JSON.** Changes the management, metrics and
  probe contracts and the drain semantics for no gain in correlation: those
  responses already carry the header.
- **Copy the conditional into each package.** Eleven implementations of the same
  rule, with no single place to test escaping, ordering or absence.
