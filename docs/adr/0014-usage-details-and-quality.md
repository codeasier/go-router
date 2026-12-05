# 0014 — Usage detail counters and recorded usage quality

- Status: Accepted
- Date: 2026-12-05
- Deciders: go-router implementation agent
- Scope: M1.4 "Usage extraction and normalization" (issue #5) and the M1.5
  criterion "Usage quality/coverage is recorded; missing usage is not
  zero-filled" (issue #6)

## Context

Two gaps in the same area.

**Detail counters were dropped.** The Chat lane validated only
`prompt_tokens`, `completion_tokens` and `total_tokens`. An upstream that
reported `prompt_tokens_details.cached_tokens` or
`completion_tokens_details.reasoning_tokens` had those counters silently
discarded, even though `attemptlog.Usage` already carried
`CachedInput`, `CacheCreation` and `ReasoningOutput` pointers and sibling lanes
populated them.

**Nothing recorded how usage was obtained.** An outcome with no validated usage
was indistinguishable from an outcome whose usage was rejected as ambiguous, and
from one that never reached a terminal observation. Coverage could not be
measured at all, and the M1.5 criterion asks for exactly that: quality and
coverage recorded, missing usage never zero-filled.

## Decision

### 1. Details are a companion of validated core usage

`chatwire.UsageDetails` carries `CachedPromptTokens` and
`ReasoningCompletionTokens`. `Payload.ConfirmedUsageDetails()` returns them only
when `ConfirmedUsage()` is non-nil: details never travel without their core
counters, and a payload whose core counters are absent, duplicated or
inconsistent reports no details either.

Each counter is independently fail-closed. A missing container, a container that
is not an object, an ambiguous member (duplicate or case-folded duplicate), a
null, a negative, a fractional or a string value leaves that counter unknown —
nil, never zero. Extra members inside a container are ignored rather than
guessed at.

### 2. The observation carries both, or neither

`openaichat.Observation` gains `UsageDetails`, which is nil whenever `Usage` is
nil. The JSON and SSE decoders read details from the same payload that produced
the usage, including the final usage frame of a stream.

### 3. The durable record keeps what the upstream reported

`dispatcher.ChatUsage(u, d)` maps `CachedPromptTokens` to
`attemptlog.Usage.CachedInput` and `ReasoningCompletionTokens` to
`ReasoningOutput`. A reported zero stays a zero; an absent counter stays nil.
`CacheCreation` stays unmapped: the Chat schema has no such member.

### 4. Every outcome records how its usage was obtained

`attemptlog.Outcome` gains `UsageSource`:

- `upstream` — `Usage` holds validated original upstream counters.
- `unknown` — no validated usage was observed: absent, ambiguous, estimated,
  negative or inconsistent counters, or no terminal observation at all.

An attempt starts as `unknown` and only `Completed(usage != nil)` promotes it to
`upstream`. `unknown` never authorizes a zero, and it is not a billing input.

### 5. Older records stay readable

An empty `usage_source` is a record written before this field existed. Recovery
must keep reading it — an older journal is evidence, not corruption. Validation
rejects `upstream` without usage or without execution, `unknown` together with
usage, and any other value; an invalid required outcome still fences new
dispatch, as before.

### 6. Out of scope

Messages usage (`input_tokens`/`output_tokens` with no reported total) still
needs a pointer-based usage representation and is not changed here. Neither is
the Responses-native path, whose `observedUsage` keeps its own contract.

## Consequences

- Cached and reasoning counters reach the durable outcome when the upstream
  reports them, and stay unknown when it does not.
- Usage coverage becomes observable: every new outcome says whether validated
  usage exists, so "no usage" and "usage we refused to trust" are no longer the
  same fact.
- Nothing changes for clients: upstream bytes are still relayed verbatim, and
  the client-visible body is untouched.
- Older journals keep recovering; new records carry one additional member.
- `chatwire.Usage` keeps its three counters and its JSON shape, so fixtures that
  decode it and compare it directly are unaffected.

## Alternatives rejected

- **Add detail fields to `chatwire.Usage`.** Fixtures decode that struct from
  JSON and compare it directly; opaque upstream extension fields must stay
  opaque rather than become part of a compared shape.
- **Report details when the core counters are invalid.** Partial usage is worse
  than unknown usage: it invites a total to be inferred from details alone.
- **Treat a missing detail counter as zero.** That is the zero-fill the M1.5
  criterion forbids.
- **Record quality per counter or in a separate table.** Per-counter presence is
  already visible through the nil pointers of `attemptlog.Usage`; a separate
  table belongs to M3 storage, not to the dispatch primitive.
