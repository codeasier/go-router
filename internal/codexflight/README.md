# One native Responses attempt, no default egress
This is the single-instance **dispatch layer**, not a public handler or a registered provider. The scheduler must already have authorized a model and selected a lane/account/connection. Bind each route once with its own provider-specific OAuth manager and trusted one-shot Responses sender, all sharing one durable local intent journal. A caller body cannot select an account, change a credential lookup, or forward headers. Pass stable, locally allocated attempt IDs, not client-supplied IDs; select the model from operator metadata, not from unvalidated body fields.

Before credential access or transport, Dispatch records the stable attempt ID, selected lane/model, opaque connection scope and normalized-body SHA-256. Scope derives from all three key components, including account when two accounts reuse a connection label. The shared manager owns refresh fencing; the bridge never obtains authorization itself. Send receives the exact lookup key, opaque access token, regular/Lite wire selection, normalized body and scoped session ID. It must be an authorized implementation, must not redirect/retry/fallback, must respect context and return a body whose Close interrupts Read. There is deliberately **no** built-in destination, public HTTP transport, login/refresh adapter, client impersonation, or runtime enable switch.

For both client modes the sender must return a complete identity-encoded HTTP 200 SSE stream. The package checks the response envelope, closes resources, and runs the bounded native event reader. Streaming clients receive validated events, both modes return the aggregate on a coherent terminal response. Callback cancellation, timeout, failed status, partial response, and uncertain send return no successful aggregate or automatic retry. A recorded ID cannot send twice, including on reopen and even across lanes. A journal entry is never proof of completion. A new attempt ID must not be used to replay a possibly executed attempt.

The tests combine all 27 request fixtures and four response fixtures generated from codeasier/9router at 39a793a282629ad8f1bfd6ce703e5dad26be700a in ../codexwire/testdata, in both lanes and both client modes (432 combinations). They compare normalized request bodies (except intentionally isolated cache scope), streamed events and aggregates. Additional fixtures exercise account isolation, cancellation, a durable fence across process reopen, envelope and disconnect errors. All I/O is an injected synthetic operation plus a temporary local journal; this does **not** establish a live supplier login, deployed gateway behavior or entitlement.

## Native timing versus fallback preflight

The pinned 9router executor's `allowCodexSseFallback=false` path returns the
original stream without reading its head. With fallback enabled it peeks
before returning: reasoning, answer or tool-argument markers release the
buffered prefix without dropping data; overload and capacity markers can
cause a synthesized error, a retry or another account. Its separate combo
layer skips preflight for a single candidate and peeks multiple candidates:
answer/tool output is content, reasoning is live progress, and an empty
stream may advance to another candidate. Content-filter termination and a
final empty candidate are returned as-is. The JSON emptiness check on
non-final candidates recognizes Chat/Anthropic shapes, not bare Responses
`{"output":[]}` as such.

This bridge deliberately does not perform those speculative peeks or
choose a second send. In the two-loopback-TLS fixture the upstream will not
send the next complete event until the caller has seen the preceding one.
This verifies metadata, reasoning, text and tool arguments are delivered
without waiting for answer or completion, **not** that the bridge exposes
9router's byte-for-byte HTTP streaming interface. A real complete
`response.completed` with no output is accepted as an empty aggregate;
EOF, `[DONE]` alone and HTTP JSON are not that terminal response.

HTTP overload, typed SSE overload/capacity and incomplete content-filter
events are sanitized failures with an ambiguous outcome and no second
attempt. Already-emitted progress remains delivered on a later error,
but does not constitute a successful result. Ordinary output containing
the literal text `server_is_overloaded` remains output rather than a
transport signal (the reference's opt-in raw substring peek can match it).
Cancellation before the first event or after reasoning closes the active
body; neither lane can replay a recorded attempt ID even after the journal
is closed and reopened. No fallback, status-specific scheduler policy,
public Responses routing or authorized issuer is established by these tests.

Reproduce the pinned offline observations with Node 24:

```sh
node testdata/terminal-oracle.mjs /path/to/pinned-9router | cmp - testdata/terminal-oracle.jsonl
go test -race -count=1 . -run '^TestNativeTerminalTwoTLSExits$'
```

The reference harness evaluates the exact executor methods with a single
synthetic stream and no permitted retry, and runs the original combo
inspection helpers. The Go test uses independent loopback TLS listeners
for the two credential lanes, with no external supplier or proxy traffic.
