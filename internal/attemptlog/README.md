# Durable dispatch intent and outcome journal

Linux and macOS use a private, exclusively owned directory on a local filesystem
with advisory locks and file/directory sync. `RecordIntent` returns success only
after the exact canonical record has been synced. Failed writes or syncs poison
the handle; callers must not dispatch. Recovery never sends or authorizes replay.

## Group commit

One bounded worker coalesces up to 64 records for at most a 1 ms collection
window, then writes and syncs each file chunk once. Its queue holds at most one
batch; additional callers wait. Each caller still receives an individual result
only after its own record is durable. Duplicate attempt IDs are rejected both
within a pending batch and against previously committed segments. A failed sync
does not publish successful receipts for that chunk and stops later dispatches.

`Options.BatchSize` selects 1-256 (zero defaults to 64); `BatchWindow` selects
up to 10 ms (zero defaults to 1 ms). A batch size of 1 skips the collection wait
for comparison or latency-sensitive single-sync use. Caller cancellation does
not discard a submitted intent: after its receipt the dispatcher must recheck
its request context before sending, as the existing handlers do. `Close` stops
new submissions, drains accepted work and waits for the worker before closing
the owner lock. A crash before receipt leaves no permission to replay.

## Segments and capacity

`Create` and `Open` use up to 128 segments, each at most 32 MiB (4 GiB total).
`CreateWithOptions` / `OpenWithOptions` can select smaller `SegmentBytes` and
`MaxSegments`; zero values select those defaults. Segment bytes must accommodate
one maximum-size line plus header and seal, and cannot exceed 32 MiB. Segment
count must be 1-128. Use the same limits when reopening.

The first file remains `dispatch-intents.v1` and holds the owner lock for the
entire lifetime, even after rotation. Subsequent files are
`dispatch-intents.v1.000001`, `.000002`, and so on. Before using a new segment,
the journal syncs its header and directory entry, then appends and syncs a seal
to the preceding segment. The next intent still requires its own sync. No
segment is deleted or reused. A full quota rejects new intents with `ErrFull`;
existing receipts remain available and duplicate attempts remain rejected.

Recovery validates every segment and its seals, checks record digests and
duplicates across the entire chain, and restores the current append position.
The in-memory index stores attempt IDs and file offsets, not complete records.
`Lookup` reads and validates the corresponding retained record. Memory still
grows with retained attempt count; segmentation is not a constant-memory ledger.

## Usage evidence

`Outcome.Usage` holds only validated original upstream counters; a counter the
upstream did not report stays nil and is never zero-filled. `total_tokens` is
nil for an Anthropic Messages upstream, which reports no total: it is never
synthesized from the input and output counters, because those exclude the cache
counters. `Intent.Operation` records the upstream protocol, so a consumer can
tell that a Messages record's `input_tokens` excludes `cached_input_tokens` and
`cache_creation_tokens`, while a Chat record's input counter includes them. `Outcome.UsageSource`
records how that evidence was obtained: `upstream` when `Usage` is present,
`unknown` when no validated usage was observed — absent, ambiguous, estimated,
negative or inconsistent counters, or no terminal observation at all. An empty
`usage_source` is a record written before the field existed and stays valid;
`upstream` without usage or without execution, `unknown` together with usage and
any other value are refused, and an invalid required outcome still fences new
dispatch.

## Compatibility and failure boundaries

An existing unsegmented v1 journal reopens without rewriting its records. After
the first rotation, the seal makes older readers reject the file rather than
silently ignore receipts in later segments. Downgrading therefore requires an
explicit operator plan; do not remove seals or archives to make an old binary
start. Archive and restore the complete directory as one unit.

Missing, malformed, truncated, reordered or unsealed chains fail closed. A crash
during segment creation/sealing can leave an incomplete chain requiring operator
reconciliation; recovery never deletes an apparent orphan or repairs an
ambiguous record. Like the original journal, this cannot detect replacement of
the entire directory with an earlier complete backup.

Tests cover blocked and failed group sync, pending duplicate IDs, close/drain,
real subprocess exit/recovery across segments, owner exclusion,
cross-segment lookup and duplicate rejection, capacity exhaustion, sync failures,
torn seals, missing archives and symlinks. These prove the dispatch barrier and
recovery boundaries, not a seven-day soak, power-loss durability or G3 throughput.

## Execution facts

`RecordOutcome(attemptID, outcome)` appends one immutable final observation for
an existing intent. It copies the original request/provider/model/connection/
operation/body-digest binding; callers cannot replace that metadata. Each final
observation has its own synced checksum record and timestamp. `Lookup` returns
the latest record (its `UnixMilli` is that event's timestamp). The retained
original intent remains unchanged. No second final, orphan final, changed
binding, backwards timestamp or intent after a final is accepted during recovery.

`Record.Execution()` returns `UNKNOWN` for an intent without an outcome. This
includes legacy logs and process exit after a possibly dispatched request.
Recovery never manufactures a successful or not-sent outcome. Final records do
not release an attempt ID for reuse, even for `NOT_SENT` or a confirmed refusal.
The [dispatcher](../dispatcher/README.md) owns classification and one-shot I/O.

Usage contains only validated upstream counters; absent counters remain nil,
including absent totals. No request/response bodies, credentials, provider error
text, inferred totals, prices, billable units or client acknowledgements are
stored. This settles an attempt's observed execution facts, not an account's
invoice, quota or fleet-wide usage ledger.

`Options.Observer`, when set, receives each durable intent and each durable
final observation for metrics and structured logs
([ADR 0006](../../docs/adr/0006-observability.md)). An observer must be
concurrency-safe, must not block and must never influence dispatch, retry,
fallback or settlement; it is notified only after the record is durable, and a
panic in it is contained so the dispatch barrier and the final observation are
unchanged. A nil observer is the default.

An outcome write/sync/capacity failure fences new dispatch on that handle. A
complete but unacknowledged append may recover as a final observation; a torn
append fails recovery. Neither permits replay. Final observations share the
same finite disk quota, so capacity planning must account for both intent and
outcome records. There is no reserved outcome space or automatic archival.

Old v1 intent bytes still read without migration. Once an outcome is appended,
old readers reject its unknown field/canonical bytes rather than ignore it.
Do not delete outcome rows to downgrade. Back up the complete journal directory.
