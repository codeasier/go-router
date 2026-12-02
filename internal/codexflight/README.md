# Codex routing and one native Responses attempt

`Routes` also accepts Messages clients through the [native Go protocol layer](../protocol/README.md) for both Codex lanes. Its converted request enters the same lane-bound native Responses bridge as ordinary Responses ingress.
`Routes` exposes opt-in local HTTP ingress as described in the [issue #9 static implementation](../../docs/codex-issue-9.md). `Bridge` dispatches a model already authorized and bound to one lane/account/connection. Each bridge uses its lane-specific OAuth manager and trusted one-shot Responses sender; all bridges share one durable intent journal. The caller cannot select an account within a lane, change a credential lookup, or forward headers into the credentialed send. The router uses locally allocated attempt IDs.

Before credentialed access or inference transport, Dispatch records the attempt ID, selected lane/model, opaque connection scope and normalized-body SHA-256. Scope derives from all three key components, including account when two accounts reuse a connection label. The manager owns refresh fencing; the bridge does not run OAuth login. `Send` receives the exact lookup key, opaque access token, regular/Lite wire selection, normalized body and scoped session ID. It must not redirect, retry, or fall back; it must respect context and return a body whose Close interrupts Read. The production adapter for this opt-in route is `internal/codexauth`.

For ordinary Responses the sender must return a complete identity-encoded HTTP 200 SSE stream; compact expects JSON. The bridge validates the envelope, closes resources, and runs the bounded reader. HTTP streaming switches from the build deadline to an idle budget after accepting the SSE envelope. Callback cancellation, timeout, failed status, partial response, and uncertain send return no successful aggregate or automatic retry. A recorded ID cannot send twice, including on reopen and even across lanes. A journal entry is never proof of completion. A new attempt ID must not be used to replay a possibly executed attempt.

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
