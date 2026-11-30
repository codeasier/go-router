# Single-instance xAI API-key Responses (text and ordinary function-call pilot)

The optional `-xai-responses` flag adds **POST /v1/responses** to the same
local gateway and xAI static-key connection that already serve Chat. This
is a **Chat-backed translator**, not an xAI Responses upstream: for the pinned
`codeasier/9router` build `39a793a282629ad8f1bfd6ce703e5dad26be700a`,
the default xAI API-key route for Responses selects the OpenAI Chat transport,
`https://api.x.ai/v1/chat/completions`. Grok CLI is a distinct provider.
This feature never uses a generic route, Grok CLI, xAI OAuth, an ambient proxy
or credentials supplied by a request.

With the existing operator-provided `GO_ROUTER_XAI_CHAT_KEY` and an initialized
private Chat journal (see [Chat setup](generic-chat-pilot.md)):

~~~sh
go-router -addr 127.0.0.1:20128 -generic-chat-journal "$JOURNAL" \
  -xai-chat-models grok-4.7 -xai-responses
curl --noproxy '*' -sS http://127.0.0.1:20128/v1/responses \
  -H 'Content-Type: application/json' -H 'Accept: application/json' \
  -d '{"model":"xai/grok-4.7","input":"Hello","stream":false}'
~~~

Use `"stream":true` and `curl -N` for named Responses SSE events; a normal
terminal is `response.completed`, not Chat's `[DONE]`. Explicit stream mode
wins over Accept; if omitted, the underlying Chat pilot's negotiation applies.
Listing models does not imply every model supports Responses. A request must
name an exact configured xAI API-key model. Other providers and bare/unknown
models never fall back. Chat remains available unchanged. Without the new flag
the Responses route is absent even if xAI Chat is enabled.

* Input: a nonempty string or an array of text messages (user, assistant,
  system or developer); includes text blocks, optional string instructions,
  positive 32-bit `max_output_tokens`, and optional `store:false`. Unknown
  options, hosted/custom tools, images/audio, stored turns and thinking-suffix routing are
  not supported; do not silently convert those into a text-only success.
* Output: one Chat choice converted to a Responses message. JSON additionally
  maps a text reasoning summary, and follows the reference's client-facing
  input-token buffer; **not** billed or observed usage. SSE supports text
  deltas, item/content boundaries, an optional real usage trailer and the
  completed snapshot. In the text-only SSE lane, bounded JSON strings in
  the upstream Chat `reasoning_content` delta are discarded, never decoded
  as text or emitted as summaries. A reasoning-only turn cannot complete.
  The alias `reasoning` still rejects nonempty values, and the function-call
  lane is unchanged. Streaming reasoning, media and resumability are not
  implemented. A truncated stream can contain delivered deltas but **never**
  a successful terminal; require both a finish chunk and a complete upstream
  `[DONE]` frame. Dropping rather than relaying reasoning and refusing
  timeout/EOF completion are intentional deviations from the pinned
  reference. Do not treat this as complete xAI provider parity.
* Function calls (data only): declare one flat Responses function with
  `type:"function"`, a 1–64 character ASCII letter/digit/underscore/hyphen
  name, and optional description, boolean strict and object parameters.
  Parameters may have up to 64 similarly named scalar properties (string,
  number, integer or boolean, plus optional descriptions), required names and
  boolean additionalProperties. Unknown schema features are rejected.
  Omit `tool_choice` or use `auto`, `required` or `none`; named choices,
  parallel calls, custom and hosted tools are not implemented. An explicit
  JSON `"parallel_tool_calls":false` is forwarded unchanged with or without
  a function declaration. Omission stays omitted; `true`, null, other types,
  and duplicate keys are rejected before dispatch. The router submits
  declarations and returns the model's proposed call; it **does not execute
  a function or submit its result**.
* The client may send a `function_call` immediately followed by the matching
  `function_call_output` as history (explicit unique call ID; optional matching
  `fc_<call_id>` item ID; object JSON argument string; string result). The
  forwarded Chat pair preserves the ID and argument/result strings. JSON replies
  may include text and one matching call. SSE supports one call at index 0,
  optionally split ID/name and argument fragments, ordinary function events,
  and the final snapshot. Mixed text/call SSE, unsolicited/changed identity,
  early arguments and arguments over 64 KiB are refused. A partial stream may
  already have delivered deltas, but no successful terminal.
* Bounds: 256 KiB input, up to 256 text messages / 256 parts per message, 1 MiB
  source/output, 64 KiB incoming SSE frame, 256 KiB accumulated output text.
  The existing loopback Host/Origin checks, concurrency limit, journal, timeout
  and cancellation cover both paths. Each send has one prior digest-only
  `responses` dispatch intent; no redirect, second send, or fallback on error.
* Evidence: `go test -race -run TestXAIResponses ./cmd/go-router ./internal/singlepilot ./internal/openaichat`.
  The source fixture generator invokes the fixed resolver, translator, request
  builder and client projections, never a supplier. Tests distinguish stock
  binary admission/guard checks from end-to-end TLS relay using a test-only
  dialer and a private fixture trust pool for the unchanged api.x.ai authority.
  Neither a live provider account nor a public deployment is required or claimed.
