# Cursor: one bound text run

`RunFormat` adapts Chat, Responses and Messages clients to this same selected text
run and converts its JSON/SSE output through the [Go codecs](../protocol/README.md).
The native text-only, injected-opener scope described below still applies.

`RunText` takes a resolver-selected Cursor model and same-provider connection,
a strict OpenAI Chat JSON body, a context, a caller-supplied session opener and
a text consumer. It projects the messages, builds one binary Run request with a
fresh per-message UUID, consumes visible text deltas and requires a nonempty
turn with an explicit finish. It returns errors without issuing a second
request. A canceled context closes the stream even if a read is blocked.

The package has **no destination, authentication implementation, production
registration or default opener**. The opener must authorize and bind its
session and reject unsuccessful HTTP status before providing a body. The
consumer can aggregate or render text but this is not yet a router endpoint,
an OpenAI completion/SSE renderer or a supported live Cursor adapter.

## Pinned comparison and scope

Behavioral reference: codeasier/9router `build/v0.5.123-patch`,
`39a793a282629ad8f1bfd6ce703e5dad26be700a`.
The oracle checks the blob IDs of the request translator, Cursor executor and
protobuf encoder. It executes only the pure request mapping and frame encoder on
authored examples. It uses a fixed message UUID so the entire wire can be
compared. It does not start the application or contact Cursor.

- Input is an explicit non-picker model and plain nonempty string messages
  (system/user/assistant), with no tool, media, reasoning, session or generation
  options. OpenAI system turns become user history prefixed with
  `[System Instructions]\n`; the last translated turn must be a user turn.
  Unknown/duplicate fields, model mismatches and unsupported input are rejected
  before opening a session rather than silently dropping client intent.
- Reference path: `openaiToCursorRequest → buildAgentRunFrame →
  wrapConnectRPCFrame`. Output covers conversation history, selected context,
  mode, per-turn UUID and requested model. The response part admits only the
  interaction update's text delta and empty turn-end variants used in these
  fixtures; it does not handle tools, reasoning, IDE context, KV or commands.
- Local stricter limits: 1 MiB and 256 messages per request; 8,192 frames and
  4 MiB each across transmitted and expanded response payloads. Incomplete
  streams, error trailers before turn-end, mixed/unknown events and malformed
  UTF-8 text fail closed. Unlike the reference, EOF after some text does not
  imply success. A caller receiving partial text must honor the final error.
- Live use remains a separate integration decision: the pinned executor opens
  an authenticated bidirectional session using its provider-specific client
  headers and may receive IDE context or other round-trip requests. This
  package neither supplies an official authorized adapter nor implements the
  reference's client identity, opens a third-party connection, acquires
  credentials or processes IDE actions. It does not establish that no supported
  integration exists. Catalog selection, authenticated transport, full stream
  semantics and real server routing are **not** accepted here.

To independently regenerate and test (the test does not need 9router installed):

    node testdata/reference.cjs /path/to/pinned-9router > /tmp/cursor-request-fixtures.json
    diff -u testdata/requests.json /tmp/cursor-request-fixtures.json
    go test -race -count=1 ./internal/cursorrequest

A local HTTP/2-over-TLS test captures an actual POST, compares its payload to
the pinned reference after normalizing the one random UUID, and returns two
binary text events and a finish. It uses no credentials. This is not a Cursor
traffic capture or a live supplier test.

### Composer response differential (test only)

The synthetic Composer fixtures use the same pinned AgentService consumer as
the reference's Run path (interaction update fields 1, 4 and 14), not the
legacy protobuf response's field 25. The fixture runs only the reference's
local decoder/consumer against authored fragments. It does not execute the
network opener, retry wrapper, auth code or any IDE operation.

    node testdata/composer.cjs /path/to/pinned-9router | cmp - testdata/composer.json
    go test -race -count=1 ./internal/cursorrequest

The reference emits the suffix after a marker, including a marker split across
frames; a markerless Composer event produces no answer. It also treats EOF
after output as done. A second marker changes the candidate suffix after
earlier output has already been emitted: in an authored example it has sent
`TEMP` even though the final suffix is `OK`. This is not a reliable boundary
for forwarding unverified data.

Go still accepts only explicit text deltas with an empty turn-end event.
Field 4 and mixed updates fail closed, even if a fixture contains a marker;
an unfinished text turn may return deltas but never success. The fixture
over local HTTP/2 TLS checks one opener and one POST per case. Existing
4 MiB wire and expanded payload limits remain unchanged. This is not
Cursor authorization, production support, or real-supplier acceptance.
