# 0013 — Client-visible error event for an interrupted Chat stream

- Status: Accepted
- Date: 2026-12-05
- Deciders: go-router implementation agent
- Scope: M1.4 scope item "SSE framing, terminal frames, and error events"
  (issue #5), and the mid-stream half of the envelope contract in
  [ADR 0009](0009-request-identifiers-in-error-envelopes.md)

## Context

`internal/singlepilot` is the mounted `/v1/chat/completions` handler for the
generic OpenAI-compatible lane and for the native Chat upstreams. When a stream
failed after frames had already been committed to the client, three lanes
aborted the connection with `http.ErrAbortHandler` — managed Volce, any
converted target, and any Responses upstream — while the remaining Chat lane
simply returned. The client then received a clean HTTP 200, the frames that had
already been written, no `[DONE]` and no error event: a truncated stream that
only a missing terminal frame distinguished from a completed one.

That contradicted two things already written down. `internal/apierr/README.md`
and `docs/ARCHITECTURE.md` §9.2 state that a mid-stream SSE error frame carries
the request identifier, and every sibling lane emits one
(`internal/syntheticchat`, `internal/codexflight`, `internal/antigravityflight`).
M1.4 lists error events as in-scope. The gap was in `singlepilot` alone.

## Decision

### 1. An interrupted Chat stream ends with one identified error event

The lane writes exactly one server-sent event through the shared renderer:

```
event: error
data: {"error":{"code":"incomplete_upstream_stream","message":"upstream stream did not complete","request_id":"<id>"}}
```

`apierr.Frame` and `apierr.Object` render it, so the identifier is appended last
inside the `error` object when the listener middleware allocated one, values are
JSON-escaped, and a handler mounted without instrumentation stays
identifier-free. The `code` is derived from the adapter's classification:
`upstream_error` for `openaichat.ErrUpstreamError`, `incomplete_upstream_stream`
for `openaichat.ErrIncompleteSSE`, and `invalid_upstream_response` for anything
else. Messages are fixed text.

### 2. No terminal frame is ever fabricated

An interrupted stream never gains a `[DONE]`. The event is the end of the
stream, and the attempt classification is unchanged: an interrupted attempt may
have executed, so it records one outcome and never continues to another target.

### 3. Nothing is written when it would be meaningless or harmful

No event is written when the committed media was not `text/event-stream` — a
partial JSON body must not gain an SSE frame — when the client context is
already done, or when the failure was delivering bytes to that client
(`openaichat.ErrDelivery`). A per-attempt deadline that expires while the client
is still connected is still reported.

### 4. Upstream detail is never forwarded

The event carries a fixed code and message. An upstream body, status, header or
provider-supplied message is not relayed, exactly as the pre-response refusals
on this lane already refuse to relay them.

### 5. The aborting lanes are unchanged

Managed Volce, converted targets and Responses upstreams keep aborting the
connection instead of ending it cleanly. They signal truncation by aborting, and
adding an event there needs reference evidence for those protocol surfaces; this
ADR does not change them.

## Consequences

- A client can distinguish an interrupted stream from a completed one without
  inferring it from a missing `[DONE]`, and the failure is correlated by the
  same identifier as every other gateway error.
- The pre-response JSON refusal envelope is untouched: `{"error":{"message":…}}`
  with the identifier appended.
- Three lanes still abort rather than emit an event. That inconsistency is now
  documented rather than accidental, and it is the next thing to reconcile when
  reference evidence for those surfaces exists.
- No new dependency, no change to journal records, retry classes or usage.

## Alternatives rejected

- **Abort this lane too.** It would discard the frames the client already
  parsed and would still leave the failure unidentified.
- **Forward the upstream error object.** This lane already refuses to forward
  upstream error bodies, statuses and headers; an error event is not an
  exception.
- **Write `[DONE]` after the error event.** A fabricated terminal frame is the
  failure mode this change exists to remove.
- **Add `type` to the envelope.** The lane's JSON refusals carry only `message`,
  and there is no reference evidence for a `type` member on this surface.
