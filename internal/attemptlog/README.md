# Durable dispatch intent journal

Linux and macOS use a private, exclusively owned directory on a local filesystem
with advisory locks and file/directory sync. `RecordIntent` returns success only
after the exact canonical record has been synced. Failed writes or syncs poison
the handle; callers must not dispatch. Recovery never sends or authorizes replay.

## Group commit

One bounded worker coalesces up to 64 intents for at most a 1 ms collection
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

## Remaining execution-fact scope

Records contain intent metadata and a body digest, not prompts, credentials,
execution outcomes or usage settlement. An intent without other evidence remains
`UNKNOWN`. Full four-class execution settlement is still issue #4 work.
