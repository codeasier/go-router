# 0016 — Usage of an Anthropic Messages upstream

- Status: Accepted
- Date: 2026-12-05
- Deciders: go-router implementation agent
- Scope: M1.5 criterion "Missing usage is not zero-filled" (issue #6) and the
  usage extraction of the protocol lanes (issue #5)

## Context

ADR 0014 made usage coverage observable and ADR 0015 restored the generic Chat
lane. One hole remained: **every upstream that speaks Anthropic Messages was
recorded as `usage_source: unknown`, even when it reported counters.** The
observation code handled only Responses (`observedUsage` returns nil for any
other protocol), and the Chat contract cannot represent Messages counters at
all: it requires `prompt_tokens`, `completion_tokens` and `total_tokens` as one
all-or-unknown set.

Messages reports no total. It reports `input_tokens` and `output_tokens`, plus
the optional `cache_creation_input_tokens` and `cache_read_input_tokens`, and
**its input counter excludes the cache counters**. The repository's own
reference translator already depends on that: `internal/protocol/stream.go`
builds `prompt_tokens` as `input_tokens + cache_read_input_tokens +
cache_creation_input_tokens`.

This is not hypothetical on the pilot node. Its models are configured `auto`,
so a client that posts to `/v1/messages` gets a native Messages upstream, and
every such request currently lands in the journal as unknown usage while the
client-visible response carries counters.

## Decision

### 1. A separate pointer-based shape, not a Chat usage with a missing member

`chatwire.MessagesUsage` carries `InputTokens`, `OutputTokens`,
`CacheCreationInputTokens` and `CacheReadInputTokens` as pointers. A nil member
means the upstream did not report that counter, or reported it in a way this
adapter refuses to trust; it is never zero-filled. Reshaping these counters
into `chatwire.Usage` with a zero total would make an absent total
indistinguishable from a reported zero, so it is not done.

### 2. No total is ever synthesized

`total_tokens` stays nil for a Messages upstream. A total built from the input
and output counters would omit the cached and created tokens and would look
like a number the endpoint reported. A `total_tokens` member, if some provider
adds one to a Messages usage object, is not read either: this contract does not
know what it includes.

### 3. The core pair is all-or-unknown

Both `input_tokens` and `output_tokens` must be present, uniquely keyed with
canonical names, and non-negative integers. Otherwise usage stays unknown. A
partial record — input without output — is never written as upstream evidence,
which keeps the same all-or-unknown rule the Chat contract already uses.

### 4. Cache counters are optional and degrade independently

`cache_creation_input_tokens` and `cache_read_input_tokens` follow the ADR 0014
detail rule: an unreadable or ambiguous member leaves both cache counters
unknown without invalidating the core pair.

### 5. Streaming accumulates the endpoint's final statement

- Input comes from `message_start.message.usage`.
- Output only counts when a `message_delta` reported it. The `message_start`
  output counter is a progress value and never becomes final usage.
- The last statement wins per counter, which is what the reference translator
  does. A counter that **decreases** becomes untrustworthy: the endpoint is then
  not reporting a cumulative statement, so nothing from it is recorded.
- Nothing is recorded before `message_stop`, so a truncated stream can never
  contribute counters.
- A second `message_start`, a `message_delta` before the start, a case-folded
  `message`/`usage`/`type` key, or an unreadable usage object invalidates the
  evidence.

### 6. A complete body reads its top-level usage object

A non-streaming Messages response is read from its top-level `usage` object
with the same rules. The SSE aggregate path — an upstream stream a converter
already aggregated for a JSON client — uses the same accumulation and requires
a terminal `message_stop`.

### 7. One observer per response, scoped by the protocol the upstream speaks

`usageObserver` reads original upstream evidence with the contract of the
protocol the upstream actually speaks: Chat keeps the generic decoder and ADR
0015, Responses keeps its terminal-frame rule, Messages accumulates. The native
and converted lanes both use it, so a converted response records the **original
upstream** counters, never the converted Chat ones.

### 8. The durable record carries the counters and no total

`dispatcher.MessagesUsage` fills `InputTokens`, `OutputTokens`,
`CachedInput` (from `cache_read_input_tokens`) and `CacheCreation` (from
`cache_creation_input_tokens`), leaves `TotalTokens` nil, and the outcome
becomes `usage_source: upstream`. `Intent.Operation` already records the
upstream protocol, so a consumer can tell that a Messages record's input
counter excludes the cache counters.

## Consequences

- `/v1/messages` lanes on the pilot node record validated counters instead of
  `unknown`, and a cached or created token count is no longer lost.
- `total_tokens` stays nil for Messages. Anything that sums, prices or compares
  totals must not assume one exists — it never did for this protocol.
- Input semantics differ by upstream protocol: Chat `prompt_tokens` includes
  cached tokens, Messages `input_tokens` excludes them. Both keep the cache
  counters in separate fields, and the record says which protocol produced it.
- Fail-closed as before: an endpoint that reports output only in
  `message_start`, whose counters decrease, that reports no usage, or whose
  stream is truncated stays `unknown`.

## Alternatives rejected

- **Synthesize `total = input + output`.** It invents a number, omits the cache
  counters, and would be indistinguishable from a reported total.
- **Zero-fill absent counters.** It violates the issue #6 criterion directly.
- **Record a partial core pair as upstream usage.** All-or-unknown for the core
  pair stays consistent with the Chat contract.
- **Fall back to the `message_start` output counter.** It is a progress value.
- **Keep Messages counters in `chatwire.Usage` with a zero total.** An absent
  total would become indistinguishable from a reported zero.

## Out of scope

- **Converted-to-Chat streaming still records no usage.** When the upstream
  speaks Chat and the client speaks another protocol,
  `VolceConverted.decodeConvertedStream` observes only the terminal frame, so a
  usage-bearing final content frame (ADR 0015) or a separate usage frame is not
  read there. That lane needs its own decision and is not changed here.
- `internal/minimaxflight` already records Messages-shaped counters directly and
  is unaffected.
