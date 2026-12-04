# One-shot inference dispatcher

`Begin(ctx, log, intent)` persists the intent before returning an `Attempt`.
`Attempt.Send`, `RoundTrip` and `Exchange` are the only adapter inference
boundaries. An attempt can enter an executor at most once. No redirect,
fallback, account selection or retry loop exists here. The trusted executors
must preserve the prepared destination, credentials and one-shot transport
contract. HTTP requests lose `GetBody` and reject idempotency headers, so a
standard Go transport cannot use them to reconstruct the inference POST.

| Durable class | Required evidence |
| --- | --- |
| `NOT_SENT` | Intent committed but the executor was never entered, e.g. cancellation or credential/setup failure before send. |
| `REJECTED_WITHOUT_EXECUTION` | A trusted executor explicitly asserts `ErrRejectedWithoutExecution`, returned directly with a nil response and a live context. The executor must possess positive pre-execution proof. |
| `EXECUTED` | The adapter validates a protocol completion and calls `Completed`; usage is recorded only if independently validated. |
| `UNKNOWN` | Executor entered but no reliable terminal/refusal proof, or recovery finds an intent with no final observation. |

HTTP 2xx alone is not completion. HTTP 4xx/429, quota/reset hints, missing usage,
DNS/TLS errors, EOF, truncated streams, timeouts and cancellation after send are
not proof of non-execution. No currently wired provider infers the explicit
refusal assertion from those observations; the refusal capability is tested
with a trusted fixture. Wrapped/joined assertions, response-plus-error and a
cancelled context deliberately remain `UNKNOWN`. These are evidence classes, not automatic retry authorization: a new durable
receipt is always required and does not itself authorize replay of a possibly
executed logical request. `FallbackAllowed` exposes exactly this rule to the
[routing](../routing/README.md) loop: only `NOT_SENT` and a trusted
`REJECTED_WITHOUT_EXECUTION` may be followed by another target, and that next
target needs its own receipt and its own outcome. `Outcome()` returns the
attempt's finalized snapshot for that decision and for usage aggregation.

The dispatcher wraps each returned body with an exactly-once close and a context
cancellation callback. `Finish` closes it before syncing one final observation,
even if the request context is already cancelled. A required outcome failure
aborts HTTP handlers and fences later dispatch. The Codex bridge returns the
journal error instead of a successful aggregate. Bytes already delivered to a
streaming client cannot be retracted; receiving a protocol terminal is not proof
that the gateway's subsequent final observation was committed. A process crash
in that interval correctly leaves the durable outcome `UNKNOWN`.

All currently implemented inference handlers use this boundary, including the
unregistered/injected Antigravity and Trae paths; this does not register them or
prove production-provider readiness. The AST regression guard checks adapter
code for direct HTTP sends and unfenced injected send/exchange calls. Strict
proxy internals and the first-party Codex sender are trusted transport
implementations. OAuth refresh, input-image fetch and Dashboard polling are
separate non-inference operations.

Chat, original Responses, embeddings, Codex, MiniMax and Antigravity record
validated counters where their existing decoders expose them. The current
all-or-unknown Chat/Responses observation requires all three reported counters;
it does not derive a total for native Messages. Grok CLI and Trae currently
record execution without normalized durable usage. Billing, pricing, broader
counter coverage, account settlement and fleet quota aggregation remain outside
this M1.3 journal primitive.

Tests cover all four classes, status/error ambiguity, journal-first transport,
single use, repeated finish, cancellation unblocking a blocked body, final-sync
failure, duplicate/recovered IDs, cross-segment finals, orphan/changed/torn
records, finite capacity and real subprocess exit without Close. The stock
executable test additionally covers three client protocols over JSON/SSE, 429,
truncated JSON, 1,024 concurrent cancelled streams, exact intent/final counts and
restart without dispatch. These tests do not constitute G3 or long-soak results.
