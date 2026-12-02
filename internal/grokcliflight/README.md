# Single-connection Grok CLI Responses flight

An embedding router can construct a handler for one trusted, authorized
`grok-cli` account/connection and exact model/effort ID. Its native ingress is
`POST /v1/responses`; Chat and Messages ingress use the [Go protocol codecs](../protocol/README.md). It is **not** registered in the default
binary, and doesn't authenticate incoming clients. Mount only behind the
gateway's access checks with server read/write deadlines. Nothing is read from
the environment. No browser/device login, client impersonation, or provider
credentials are included.

Each request is prepared with the Grok CLI wire transformer. A synced local
dispatch intent for the exact transformed body is recorded **before** the
bound OAuth manager can read or refresh the credential. Different accounts
using the same connection name get different receipt scopes. The upstream
request uses one fixed HTTPS authority/path and only the selected bearer:
no forwarded caller headers, restart replay, HTTP redirects, account fallback,
or second attempts. The injected transport is trusted, must not add retries
or alter the security boundary, and must respect request cancellation.
An unresolved recorded attempt is not proof of payment or execution.

Streaming clients receive validated native SSE frames with original framing;
a model completion ends the stream, not a bare DONE or EOF. Nonstream clients
receive the observed completed native response with ID, status and output;
the handler does not manufacture missing output. Upstream failure/error
details are sanitized. The protocol bridge retains this native lifecycle.
Automatic account affinity, an approved upstream transport, live credentials,
or whole-provider parity. The original constructor sends no continuity
headers unless an embedding router explicitly supplies the local option below.

## Optional process-local session turns

An already-authorized embedding router can create one `NewSessionTurns()`
per process and attach it via `WithSessionTurns` to bindings it owns. No
binary flags, default routes or login configuration are added. The original
handler is unchanged. The new binding still has a fixed provider, account,
connection, model, credential manager and transport.

- Count user messages from the finalized native input, not unfiltered
  history. The initial turn is at least 1. A new request advances to the
  greater of the input's user message count or the previous turn plus one.
  This matches the pinned first, delta and full-history behavior. An entry
  idle more than two hours, evicted by the 5,000-entry LRU, or lost on
  process restart starts again from the input's count.
- Use the first valid native body hint among `prompt_cache_key`,
  `session_id` and `conversation_id`; otherwise use one conversation per
  connection binding. Trim strings and allow up to 256 ASCII bytes from
  letters, digits, hyphen, underscore, dot or colon. A process-random keyed
  derivation scopes the hint (or fallback) to the full provider, account
  and connection. Opaque session and conversation header IDs match each
  other; the request ID is new per dispatch. The original prepared body,
  including any existing `prompt_cache_key`, is not edited by this layer.
- One attempt per scoped session can be in flight; another receives 409
  before a journal intent, credential read or transport call. After the
  journal and bound credential checks, a possible send consumes its turn
  and does not roll back on a broken stream, cancellation or upstream
  error. A known attempt ID cannot bypass the journal even after a restart.

This is narrower than the pinned 9router executor: it accepts raw
conversation headers, metadata user IDs and a workspace fallback; its raw
explicit session names are not scoped to the connection, and its
request-object cache can reuse a turn during internal retries. Go does not
forward or trust those identity cues and does not retry. There are no user,
device, agent or first-party client fingerprint headers. TTL/eviction resets
the local turn counter without rotating the opaque Go session ID during that
process; a new process nonce changes it. This feature is not evidence that a
real issuer, CLI fingerprint or upstream accepts the optional transport.

Reference reproduction (Node 24, exact pinned local source):

```sh
node internal/grokcliflight/testdata/turn-oracle.mjs /path/to/pinned-9router \
  | cmp - internal/grokcliflight/testdata/turn-oracle.jsonl
go test -race -count=1 ./internal/grokcliflight -run '^TestLocalGrok'
```

`go test -race -count=1 ./internal/grokcliflight` exercises an HTTP client →
local handler → TLS loopback upstream path. All 44 request fixtures come from
the [pinned Grok CLI executor](../grokcliwire/README.md); streaming/nonstream
results, cancellation while reading, per-account binding, durable receipts and
no-retry are verified independently. The encrypted rotation test requires
Linux and a supported local filesystem; it skips elsewhere. These are local
contract tests, not a live supplier run.
