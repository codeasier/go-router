# 0015 — Usage from the final content frame of a generic Chat stream

- Status: Accepted
- Date: 2026-12-05
- Deciders: go-router implementation agent
- Scope: M1.5 criterion "Usage quality/coverage is recorded; missing usage is
  not zero-filled" (issue #6), and the M1.4 usage extraction of the generic
  OpenAI-compatible Chat lane (issue #5)

## Context

ADR 0014 made usage coverage observable: every outcome records whether
validated usage exists. Deploying it to the pilot immediately showed a real
gap. The managed-Volce Chat lane — the lane this node actually serves — recorded
`usage_source: unknown` on every streaming request, while the client-visible
stream plainly carried counters. A captured response from the running node:

```
data: {"object":"chat.completion.chunk","choices":[{...}]}                       # no usage
data: {"object":"chat.completion.chunk","choices":[{...}],"usage":{...}}         # usage + choices
data: [DONE]
```

The endpoint reports usage on its **last content frame**, not in a separate
usage-only frame. The generic adapter only recognized the separate frame, so the
counters were dropped and every attempt was recorded as unknown.

The obvious fix — accept usage from any content frame — is wrong. The reference
wire fixtures pin the opposite for the native and OpenCode Go lanes:
`native-response.jsonl` has an `incremental-source-usage-max-merge` row and
`opencodego_review_wire.jsonl` has `sse-control`, `sse-missing` and `sse-empty`
rows, all of which require observed usage to stay unknown when it arrives on a
content frame. Those lanes are reference-exact and must not move.

## Decision

### 1. The generic lane accepts usage from the final content frame

When a generic OpenAI-compatible Chat stream (no native projection) completes
with `[DONE]` and no separate usage-only frame was seen, usage is read from the
**last frame that carried choices**, if that frame carries a usage object. It is
the endpoint's final usage statement for the response.

### 2. Only that frame, and only validated counters

An earlier usage-bearing frame is never used: a mid-stream counter can be a
progress value. The counters must still pass the existing all-or-unknown
validation — `prompt_tokens`, `completion_tokens` and `total_tokens` present,
unique, non-negative, with `total == prompt + completion` — and the detail
counters come from the same frame through `ConfirmedUsageDetails`. An invalid
usage object on that frame leaves usage unknown rather than failing the stream.

### 3. A separate usage frame still wins

If the stream contains a usage-only frame, it remains authoritative, exactly as
before, including when a content frame also carried usage.

### 4. Native and OpenCode Go lanes are unchanged

Those lanes keep the reference rule: only a separate final usage frame confirms
usage. Their fixtures stay byte-exact, and this ADR does not touch them.

### 5. Incomplete streams record nothing

A stream without `[DONE]` is still `ErrIncompleteSSE` and records no usage, so a
truncated response can never contribute counters.

## Consequences

- The pilot lane records validated usage, including `cached_tokens` and
  `reasoning_tokens`, instead of `unknown` on every streaming request.
- Nothing changes for clients: frames are still relayed verbatim, and no
  terminal frame is invented.
- A generic endpoint that reports cumulative usage on every chunk is now
  recorded from its final chunk, which is the same value a client reads; an
  endpoint that reports usage only mid-stream stays unknown.
- The native and OpenCode Go lanes keep their reference behavior, so the
  difference between lanes is now deliberate and documented rather than
  accidental.

## Alternatives rejected

- **Accept usage from any content frame.** A mid-stream counter can be a
  progress value; the reference fixtures require exactly that to stay unknown.
- **Accept it in every lane.** It would break reference parity for the native
  and OpenCode Go lanes, which is not a trade this milestone may make silently.
- **Ask for usage instead: add `stream_options.include_usage` to every
  streaming request.** It changes the upstream request body for every provider,
  and an upstream that rejects the member would fail a request that works today.
  It can be revisited per provider with reference evidence.
- **Treat the missing separate frame as an error.** An endpoint that reports
  usage on its final content frame is behaving correctly.
