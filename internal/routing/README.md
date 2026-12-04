# Request-scoped routing, combos and account priority

`routing` orders operator-authorized attempt targets. It performs no I/O, holds
no credentials, keeps no cross-request state and authorizes nothing: every
attempt still needs its own durable receipt and its own final observation from
the [dispatcher](../dispatcher/README.md).

## Snapshot

- `Route{Provider, Model, ConnectionID, Priority, Active}` is one target.
  `Model` is the canonical `provider/model` ID; `ConnectionID` is the journal
  identity of one operator-selected connection (account), never a credential.
- `Priority` is a positive integer, smaller first. It is required, and only
  compared, when one model has more than one connection; equal priorities among
  a model's active routes are rejected instead of relying on snapshot order.
  Inactive routes are validated but never attempted.
- `Combo{Name, Targets}` publishes an ordered list of canonical model IDs under
  a new name. Targets expand in order, and each target expands to that model's
  active routes by priority. A combo never changes an upstream model,
  credential, protocol or client body.
- Bounds: 256 routes, 32 combos, 16 targets per combo, 32 attempts per plan.
  An oversized plan fails closed; there is no truncation.

`Validate` rejects duplicate connections for one model, missing or tied
priorities, invalid journal IDs, a model ID that does not belong to its
provider, empty/duplicate/unknown combo targets, duplicate combo names and a
combo name that is already a route. `Resolve` returns the ordered plan for a
combo name or a canonical model ID, or `ErrUnknown`; it never returns a partial
or reordered plan.

## Fallback rule

The gateway continues to the next target only when the finished attempt proves
non-execution:

| Previous attempt | Continue? | Why |
| --- | --- | --- |
| `NOT_SENT` | yes | The executor was never entered, e.g. an unavailable credential or an outbound request that could not be built. |
| `REJECTED_WITHOUT_EXECUTION` | yes | A trusted executor asserted positive pre-execution refusal. |
| `UNKNOWN` | no | The attempt may have reached the provider. |
| `EXECUTED` | no | The request completed; there is nothing to continue. |

A target that cannot even be prepared records no attempt and no receipt; a
later target may still express the same request. HTTP status codes (including
429), quota hints, transport errors, EOF, truncated streams, timeouts and
cancellation after send are not proof of non-execution. Nothing is retried on
the same connection, and no attempt ID is reused: each attempt allocates a new
one, and every recorded ID stays fenced against replay.

Continuing is also refused once any byte has been written to the client, and a
failed required outcome write aborts the response instead of falling back.

## Selection scope

Ordering is deterministic fill-first by priority. There is no round robin, no
health or quota scoring, no sticky sessions, no rotation and no state carried
between requests. Cross-request scheduling, quota-aware rotation and operator
publication of this snapshot belong to the connection-management and persistence
work, not to this package.

## Usage aggregation

`Summarize` reports the durable facts of one request plus the counters observed
on `EXECUTED` attempts. A counter missing from any executing attempt stays
unknown rather than becoming a lower bound, overflow stays unknown, and
non-executed attempts contribute nothing. Because fallback stops at the first
possibly executed attempt, a request has at most one executed attempt in
practice; the aggregation is a guard against double counting and invention, not
a bill. No price, currency, quota or account balance is computed here.

## Verification

`internal/routing` tests cover deterministic priority order independent of
snapshot order, inactive exclusion, tie/missing/duplicate rejection, combo
expansion order, unknown and oversized plans, and usage aggregation limits.
`internal/singlepilot` tests cover the end-to-end loop against a real journal:
single attempt on the first eligible connection, fallback after a trusted
refusal and after an unavailable credential, continuation after an
unpreparable target, exhaustion without execution, and no fallback after a
transport error, an HTTP 429 or a cancelled mid-stream attempt. They also check
one receipt per attempt, durable classes, the observed summary, startup
rejection of ambiguous snapshots and combo listing.

These tests use synthetic fixtures and one trusted refusal assertion that no
currently wired provider produces. They do not prove production-provider
readiness, cross-provider failover behaviour, billing or G3 performance.
