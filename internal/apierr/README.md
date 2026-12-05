# internal/apierr

One rule for gateway error envelopes: **carry the request identifier when one
exists, and stay byte-identical when none does.**

## Contract

- `Detail(ctx, map[string]string)` adds `request_id` to an error object that a
  writer already builds as a map. `encoding/json` sorts map keys, so an absent
  identifier leaves the body exactly as it was. The input map is never modified.
- `Object(ctx, fields...)` renders `{"error":{...}}` and `Flat(ctx, fields...)`
  renders `{...}` for a frame without an error object. Fields are written in the
  given order, and `request_id` is appended last, so an envelope keeps the shape
  clients already parse.
- `Frame(event, data)` and `Data(data)` render the server-sent event frames the
  mid-stream failure paths emit.
- Every key and value is JSON-escaped, and a field that already uses the key
  `request_id` is never duplicated.

## Why the identifier is conditional

The identifier comes from `internal/observability`, which allocates it in the
listener middleware. A handler mounted without instrumentation — every unit test
that calls a route directly, and the pinned differential harness — has no
identifier, and its envelope must not change. Adding an empty member would also
be worse than useless: it would look like a correlation key that cannot be
correlated.

## Where it is applied

Every gateway error envelope: `protocol`, `codexflight`, `embeddingflight`,
`traeflight`, `grokcliflight`, `minimaxflight`, `antigravityflight`,
`antigravityimage`, `singlepilot` and `syntheticchat`, including the mid-stream
SSE error frames. `internal/ingress` builds its own refusal envelope and already
carries the identifier. Text/plain refusals — the management API, the metrics
listener, the local Host/Origin check and the drain gate — are not JSON envelopes
and keep their existing bodies; the identifier remains available to them in the
`X-Request-ID` response header. See ADR 0009.
