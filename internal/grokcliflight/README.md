# Single-connection Grok CLI Responses flight

An embedding router can construct a handler for one trusted, authorized
`grok-cli` account/connection and exact model/effort ID. It implements
`POST /v1/responses` over HTTP; it is **not** registered in the default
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
details are sanitized. There is no claim of native Chat conversion,
account/session affinity & turn allocation, an approved upstream transport,
live credentials, or whole-provider parity.

`go test -race -count=1 ./internal/grokcliflight` exercises an HTTP client →
local handler → TLS loopback upstream path. All 44 request fixtures come from
the [pinned Grok CLI executor](../grokcliwire/README.md); streaming/nonstream
results, cancellation while reading, per-account binding, durable receipts and
no-retry are verified independently. The encrypted rotation test requires
Linux and a supported local filesystem; it skips elsewhere. These are local
contract tests, not a live supplier run.
