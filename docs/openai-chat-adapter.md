# Offline OpenAI-compatible Chat protocol slice

This adapter is not mounted in the executable. It adds no provider, credential
source, outbound network access, production configuration, retry, or billing.
It covers a synthetic **custom OpenAI-compatible API-key** contract for #6;
VolceAPI and OpenCode Go are not accepted by this fixture.

The intended dispatcher integration is:

1. Select one operator-approved HTTPS base URL and connection outside client
   request handling. The adapter validates the syntax and appends
   `/chat/completions`. For example, `https://host.invalid/api/v1` uses
   `/api/v1/chat/completions`. No URL, credential or header from the client
   selects an endpoint. URL syntax validation is **not** network approval:
   `internal/netpolicy` enforces the destination rules at configuration time and
   again at dial time, including DNS/address handling, and the transport keeps
   normal TLS verification. See [ADR 0007](adr/0007-outbound-destination-policy.md).
2. Prepare bounded JSON with the catalog's upstream model name. All other
   fields, including tools, multimodal inputs and provider extensions, remain
   JSON values. Select one connection-bound Bearer separately and build the
   request. Construction has no external effect.
3. Commit intent using the prepared request's exact body digest. Only after
   success may the dispatcher perform one transport call, with a bounded
   deadline, without redirects or replay. The adapter owns no transport and
   returns no retry authorization. Never log the generated HTTP request or
   body.
4. Decode the response, which always closes the response body. Only complete
   non-stream JSON or delimited SSE data frames reach the callback. A complete
   SSE sequence requires a choice followed by `[DONE]`. Non-success HTTP,
   in-stream errors, malformed/oversized frames and incomplete streams never
   establish successful completion. HTTP status is only protocol evidence;
   nothing here proves whether an upstream executed or billed the request.
   Provider error bodies, redirect targets and downstream callback errors
   are not relayed or included in diagnostics. Missing, ambiguous or malformed
   usage remains unknown. In SSE, usage is confirmed by a separate final
   usage frame, or — on the generic lane only — by the last frame that carried
   choices when the endpoint reports it there; an earlier mid-stream counter is
   never used, and the native and OpenCode Go lanes keep requiring the separate
   frame. See [ADR 0015](adr/0015-final-content-frame-usage.md).
   An upstream that speaks Anthropic Messages is read with its own contract:
   `input_tokens` and `output_tokens` must both be present as the core pair,
   `cache_creation_input_tokens` and `cache_read_input_tokens` are optional and
   degrade to unknown, and **no total is ever synthesized** — Messages reports
   none, and its input counter excludes the cache counters. In a stream, input
   comes from `message_start`, output must come from a `message_delta`, the last
   statement per counter wins, a counter that decreases is untrustworthy, and
   nothing is recorded before `message_stop`. See
   [ADR 0016](adr/0016-messages-upstream-usage.md).

Local fixture checks: `go test -race ./internal/openaichat ./internal/syntheticchat`.
The test-only dispatcher runs against a TLS server on loopback. It checks
the exact auth/path and verifies the journal receipt and wire digest when
the server receives the request. A redirect receives no second request and
a failed journal yields no additional request. The two independent wire
fixtures cover JSON and SSE, including tool calls and usage. These tests
never contact a provider and do not establish live provider parity.
