# Native Go protocol conversion

Reference: `codeasier/9router@dc5081566f5a68d9937690c179f09f211673030a`
(`build/v0.5.123-patch`). The implementation uses only the Go standard library.
9router is used offline to generate synthetic comparison fixtures and model
metadata, not included as executable code in the binary.

`Prepare` converts requests between Chat Completions, Responses, and Messages;
`Converter.JSON` and `Converter.Event` project a selected upstream back into
the client's format. Provider-specific model capabilities, transport selection,
thinking precedence and Messages output budgets are resolved before dispatch.
JSON objects that become tool-argument strings preserve JS member order.
Converters have per-request state and must not be shared concurrently.

`Wrap` adds the other client protocols to an existing bound native handler.
It preserves that handler's selected account, authorized transport, journal and
single-attempt semantics. `ProjectText` bridges only the already-migrated text
subset of private Cursor/SOLO/Gemini adapters; tools and media need their own
native execution support and are not silently treated as text.

## Integration matrix

| Selected provider / mode | Upstream and integration |
| --- | --- |
| VolceAPI | Auto follows the client; per-model settings can pin Chat, Responses or Messages. `singlepilot` supports all six cross-format directions. |
| xAI API key / OAuth | The existing connection remains the owner. Responses and Messages convert to its native Chat endpoint. The explicitly selected older text-Responses adapter is retained. |
| Xiaomi Token Plan | Region belongs to the operator connection. Messages uses the native regional Messages endpoint with `x-api-key`; Responses converts to native Chat. |
| OpenCode Go | Per-model `supportedFormats`/`targetFormat` choose the endpoint. Messages has its own auth header; all protocols use the connection-scoped session resolver. The curated Responses-only and Messages-only models can also be configured. |
| Custom OpenAI-compatible | The operator pins Chat or Responses per connection. All three client formats use that fixed upstream; Chat retains its schema fallback. Origin-header/proxy settings remain connection-bound. |
| Codex / Codex Backup | Adds Messages ingress to both lane-specific native Responses bridges. Existing Chat, Responses, Lite and Compact processing stays in `codexwire`. |
| MiniMax Code | Chat and Responses convert to the existing native Messages handler. Its model projection, OAuth binding, quota rules and dispatch fence remain authoritative. |
| Grok CLI | Chat and Messages convert to the selected native Responses handler, retaining encrypted continuity and its session/turn allocator. |
| Trae / Trae Enterprise | Responses and Messages bridge into the existing bound text SOLO handler; the personal and enterprise encoders remain distinct. |
| Antigravity | Responses and Messages bridge into the existing selected Gemini text flight. |
| Cursor | `cursorrequest.RunFormat` exposes the existing selected binary text run to all three client formats. The authorized opener remains supplied by its caller. |

This matrix describes the migrated interfaces, not a claim that their text-only
private-wire slices implement every 9router tool, IDE action, media or provider
feature. Existing stricter integrity, cancellation, observed-usage and no-retry
boundaries still apply. A declared endpoint that the account does not serve is
a model/connection configuration error, not a reason to auto-retry elsewhere.

The reference's Messages-upstream → Responses-client **JSON** branch returns
Chat Completions JSON, whereas its streaming branch emits Responses events.
The codec preserves this behavior.

## Offline reproduction

From the repository root, with the exact reference checkout already available:

```sh
node scripts/generate-protocol-metadata.mjs /path/to/9router
node --experimental-vm-modules scripts/generate-protocol-fixtures.mjs /path/to/9router
go test ./internal/protocol
go test -race ./...
```

The reference matrix includes 1,080 request vectors (12 provider bindings ×
three client protocols × three target protocols × two streaming modes × text,
thinking, tools, system and image inputs), 108 model-override vectors, and 216
JSON/SSE response cases covering text, thinking and tool calls. Only generated timestamps/IDs are normalized in the
response comparison. Provider integration tests additionally exercise the
native handlers or one-shot transports and assert credential/connection
selection and actual dispatch intent digests. No live supplier is required.

The older native-wire fixtures remain labeled with their original `39a793a`
capture. Comparing that revision to `dc508156` shows no changes in
`open-sse/executors`, `open-sse/translator`, or `utils/cursorProtobuf.js`; the
registry delta is the three-line Codex parallel-model alias already handled by
the newer Codex upstream path. This preserves the provenance of the native
fixtures while the new cross-protocol matrices use the current pinned commit.
