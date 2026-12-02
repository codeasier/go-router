# Single-flight text Chat (injected, not a runnable provider)

`New` accepts Responses and Messages clients through the [native Go protocol
bridge](../protocol/README.md), projecting them into this same selected text
flight and converting the resulting JSON/SSE back into the client format.

This package takes an actual HTTP Chat request for the pinned catalog's
`gemini-pro-agent`, durably records the normalized inner request, calls one
trusted injected exchange, and translates its stream into either OpenAI Chat
JSON or SSE. There is no default exchange, outbound HTTP client, credential
reader, provider registration, catalog advertisement, or CLI switch. The
caller owns any local listener and authentication. Nothing here makes
Antigravity a supported production provider.

The exchange receives only the bound model and ordinary generate-content
`contents`: nonempty user/assistant strings. It returns a context-aware,
closable native stream. Non-text inputs (including tools, system prompts,
thinking, images, extension options) are rejected *before* recording or
calling the exchange. Ordinary adjacent roles are joined and start/end turns
follow the reference. The parser handles wrapped single-candidate text,
known finish reasons and complete ordinary counts. Partial counts are null;
unsupported extensions and contradictory counts fail closed. It doesn't
forward native identifiers, unknown metadata, errors, URLs, or headers.
Client-visible IDs and timestamps are local. Native final reason is the
terminal event; premature EOF never emits a success terminal. No retry or
alternate identity/transport occurs.

A trusted exchange can return `ObservedExchangeFailure` directly with no
stream. The adapter must already have verified the response shape and
projected it to structured `antigravitywire.QuotaHint` from the same status
and observation time. A bare 429 request rejection becomes a generic 400;
a future structured reset preserves the observed 409 or 429. Unclassified,
contradictory, wrapped, timed-out, and stream-plus-error failures remain
generic 502. Reset time, upstream error text and headers (including
`Retry-After`) are never returned. This is status translation only, not
quota management, account lock, retry, or fallback. Late stream failures
keep the same terminal behavior. No adapter or HTTP error-body reader is
registered here.

Validation: `go test -race ./internal/antigravityflight`. The loopback tests
exercise the exact HTTP path and recover the dispatched digest by reopening a
real journal. Other tests cover cancellation and closure, failures without
replay, late-stream errors, unknown fields, and usage. The frozen differential
fixtures cover six inner request transformations and eighteen response
transformations. With a dependency-equipped Node 24 checkout at
`codeasier/9router@39a793a282629ad8f1bfd6ce703e5dad26be700a`, regenerate via
`node testdata/oracle.mjs /path/to/9router | cmp - testdata/oracle.json` from
this directory. The generator invokes the Gemini translator shared by
Antigravity, not the IDE executor. The response oracle compares text, finish
reason, and usage, not timestamp/ID.

To become a runnable provider, a permitted upstream interface, client
authorization contract and operator-supported transport are still needed,
as are broader model, request, streaming and credential integration tests.
No IDE identity, private OAuth client, signature fabrication, quota refusal
rewrite/retry, or supplier call is implemented or needed for these tests.
