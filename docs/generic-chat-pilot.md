# Single-instance generic Chat pilot

This is a loopback-only pilot for an operator-configured OpenAI-compatible connection and/or selected native API-key connections (VolceAPI, xAI, Xiaomi Token Plan and OpenCode Go). It exposes the configured models and accepts Chat, Responses and Messages clients through the [native Go protocol layer](../internal/protocol/README.md), with JSON and SSE responses. It is off by default. Provider-specific transport selection follows the model; proxy pools, fallback and usage settlement remain separate work.

Use a trusted local host. Loopback and exact Host checks are not user authentication; do not publish this pilot through a reverse proxy. Each configured connection uses its own HTTPS origin and path with normal TLS verification. The inlet cannot choose the upstream. The pilot does not use ambient proxy settings, follow redirects, or replay an attempt.

## Upstream destination policy

An operator-supplied base URL must resolve only to public addresses. Loopback, private, link-local, carrier-grade NAT, multicast and reserved destinations — including the metadata addresses `169.254.169.254` and `100.100.100.200`, and the same addresses reached through IPv4-mapped, 6to4 or NAT64 forms — are refused before the journal is opened. A name is resolved again for every connection and every resolved address must be permitted, so a name that is rebound to an internal address afterwards is refused too; the connection is then made to an address the policy checked. A refusal reports a reason class and never the host or URL. This applies in strict proxy mode as well, because the proxy resolves the upstream itself.

For a local development or test upstream, add `-allow-private-upstreams`. It requires an operator-configured base URL, permits every internal class, and must not be used where the configuration is not fully trusted. See [ADR 0007](adr/0007-outbound-destination-policy.md) and `internal/netpolicy/README.md`.

```sh
mkdir -m 700 "$HOME/go-router-chat-journal"
go-router -init-generic-chat-journal "$HOME/go-router-chat-journal"
# Set GO_ROUTER_GENERIC_CHAT_KEY via the local secret environment, not in CLI arguments.
go-router -addr 127.0.0.1:20128 -generic-chat-provider custom \
  -generic-chat-base-url https://provider.example/v1 -generic-chat-models example-model \
  -generic-chat-journal "$HOME/go-router-chat-journal"
```

The base path is used as written; include `/v1` if required. The default
`-generic-chat-protocol chat` appends `/chat/completions`. Select
`-generic-chat-protocol responses` to append `/responses` instead. The choice
belongs to this connection, independently of the client's Chat, Responses or
Messages endpoint. The other client formats are converted to the chosen upstream
before recording its actual body digest. An error never changes that selection.
Explicit empty, `auto`, `messages` or unknown values reject startup. Native
providers retain their own endpoint rules. Do not put a credential in the URL or
model IDs. Provider names and qualified model IDs must satisfy the dispatch
journal ID rules; for example, `@` is not supported. Invalid configured routes
prevent startup rather than making a listed model fail on dispatch. The inbound
model ID is `custom/example-model` and the upstream model ID is `example-model`.
This mode is separate from synthetic, reloadable node configuration, and the
management listener. `/readyz` reports local readiness, not an upstream credential
or availability probe.

The dispatch journal is required: its intent is persisted before forwarding a request. A recorded intent without a complete application result does not prove successful upstream execution. A failed or interrupted stream is not automatically retried. An upstream 429 returns a sanitized JSON 429 before any stream begins, without forwarding the provider error body or retry headers. A full journal refuses new dispatch. [Retained, sealed segments](../internal/attemptlog/README.md) extend the journal beyond one file without deleting receipts or weakening duplicate rejection.

## Request admission

`-chat-max-in-flight` selects a shared admission bound of 1-16,384 requests for
the configured generic/native provider routes. The default remains 16. It also
applies to managed VolceAPI and stays shared across configuration generations;
changing a model snapshot does not grant more slots. It does not change the
separate Codex, Embeddings or synthetic executors' admission policies. Explicit
zero, out-of-range values or use without a supported Chat serving mode reject
startup. Overload returns 503 before recording intent or contacting an upstream.

Selecting 1,024 or more slots permits concurrency testing; it is not evidence
that the G3 latency, throughput, memory or soak targets have been met. The strict
CONNECT proxy separately retains its 16-connection transport bound.

For a **single listener serving both generic Chat and custom Embeddings**, see
[the combined startup examples](custom-embeddings.md). Native VolceAPI Chat
can also share that listener with Embeddings; other native providers cannot.

## Optional explicit Chat model aliases

Alongside the usual operator-defined Chat configuration, add a repeatable
`-chat-model-alias work=custom/example-model` flag. The client can submit
`"model":"work"` to `POST /v1/chat/completions`. Leave the flag absent to
keep only the normal qualified names. No environment variable adds aliases.

The alias must be a bare, case-sensitive ASCII name starting with a letter
or digit and using only letters, digits, dots, underscores, and hyphens.
Its target must be one exact canonical `provider/model` already configured
for Chat. Each part is limited to 128 bytes and at most 64 flags are accepted.
Duplicate aliases, configured provider names, the Xiaomi legacy provider
name, unknown targets, qualified alias names, and self-mappings or chains
refuse startup. A target may not use a legacy provider prefix. Restart
to edit the mapping.

`/v1/models` still lists only canonical IDs. The alias changes neither
the upstream model, credentials or transport, nor the canonical journal
route. It is not accepted by Responses or Embeddings, even when these
operations share the listener. It does not configure a provider, rotate
accounts, infer a model, add combos, retry, or select a fallback.

## Optional VolceAPI native Chat

Set `GO_ROUTER_VOLCE_CHAT_KEY` using the local secret environment and pass
`-volce-chat-models kimi-k3`. The selected model is `volceapi/kimi-k3`.
The fixed HTTPS registry endpoint, Kimi temperature override, Claude temperature
removal, and Kimi/DeepSeek assistant history behavior follow the native Chat
path in `codeasier/9router@39a793a282629ad8f1bfd6ce703e5dad26be700a`.
Native Volce preserves its response schema instead of injecting the generic schema prompt.
A shared journal does not imply shared credentials, retries, or runtime fallback.
Generic operator header overrides stay on the generic origin, never the native
Volce endpoint. Setting generic headers without a generic connection fails startup.
The generic strict proxy option is generic-only: any explicit setting (even empty)
rejects startup when native Volce is enabled. Offline fixtures do not establish
real native supplier acceptance, model discovery, quota, Messages or Responses.

## Generic Chat stream negotiation

An explicit JSON body `stream: true` or `false` selects SSE or JSON respectively,
regardless of client `Accept`. If omitted, this ordinary Chat path prefers SSE
unless `Accept` contains `application/json` and not `text/event-stream`. This
matches the literal checks in 9router `39a793a2`; it does not rank MIME quality
values or detect special client tools. The body keeps its original stream field
(or lack of one). The only upstream `Accept` values are `text/event-stream` or
`*/*` (the baseline Fetch default for non-streaming); client headers are not
copied upstream.

If an upstream instead returns valid Chat JSON when neither the stream field nor
an explicit SSE preference was supplied, the pilot preserves that JSON response.
It does not convert JSON to SSE or aggregate SSE into JSON; explicit mismatches
are rejected. This is a local compatibility boundary, not a claim of response
transformation parity with 9router.

## Optional outbound headers for the fixed origin

Set `GO_ROUTER_GENERIC_CHAT_HEADERS_JSON` in the local operator-managed startup
environment, for example `{"X-Tenant":"tenant-a","User-Agent":"my-gateway"}`.
Do not put secret values in command arguments, shell history, or the node
configuration. Header values are not exposed in the model catalog, readiness
check or dispatch journal. Changing the startup snapshot requires a restart.
Unset means no override; an explicit object is required when set, and supplying
it without the generic Chat pilot is an error.

Only configured values go to the fixed HTTPS origin; requests cannot supply
them and they are not sent in proxy CONNECT. In particular auth, Host,
Accept/Accept-Encoding, framing, hop-by-hop, proxy, cookie and forwarding
identity headers cannot be overridden. Invalid or reserved entries refuse
startup rather than being silently dropped. The JSON object is limited to
16 KiB and 16 entries with valid HTTP token names (max 128 bytes), printable
ASCII string values (max 2 KiB), and an 8 KiB total header budget. Outer spaces
are trimmed; an explicit User-Agent cannot be empty. Exact repeated keys are
rejected; with distinct case spellings only the last value is sent, matching
the case-insensitive override in 9router `39a793a2`. The Go pilot does
not support environment interpolation; placeholders starting with `${`
are rejected, never resolved or sent literally.

## Optional strict egress for this generic Chat connection

Leave `GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL` **unset** for the original direct
transport. To require a proxy, set it in the operator environment before startup,
for example `GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL=https://proxy.example:8443`.
Accepts only an anonymous HTTP or HTTPS CONNECT proxy **origin**, not arbitrary
headers, credentials, path, query, fragment, SOCKS, PAC or relay URLs. HTTPS
also verifies the proxy's certificate; both modes still verify the upstream
TLS certificate and use the same fixed operator-selected Chat endpoint. The
strict mode uses HTTP/1.1 with one tunnel per request, not HTTP/2 multiplexing. Prefer
HTTPS on untrusted networks; an HTTP proxy sees the CONNECT authority.

A present but empty/invalid value refuses startup. An unavailable, rejecting or
untrusted proxy does not retry directly, switch to another proxy, follow a redirect,
or disclose the proxy diagnostic. `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY`
are not inputs to either mode. Requests cannot select or override this policy.
`/readyz` still means local readiness, not a live proxy/authentication check.

Tunnel setup (including waiting for a connection slot, dialing, CONNECT, and TLS
on both legs) shares a 10-second budget within the existing 30-second Chat request
budget. A client disconnect also aborts an unfinished tunnel without waiting for
a response from the proxy. Up to 16 request tunnels may be dialing or active for
this fixed route. After setup, streaming retains the original Chat request deadline.

This implements the explicit strict-proxy failure boundary in
`codeasier/9router` at `39a793a282629ad8f1bfd6ce703e5dad26be700a`
(`open-sse/utils/proxyFetch.js`), not its pool selection, bypass patterns,
authenticated proxies, environment precedence, provider-specific transports,
or direct fallback modes. No Dashboard or live supplier acceptance is implied.

## Scoped request normalization

For generic OpenAI Chat, exact `developer` roles become `system`, an empty
`tools` array is omitted when `messages` is an array, and `stream_options`
is omitted on the effective non-streaming route. Nonempty tools, multimodal
content and unrelated extension values remain intact. For generic OpenAI-compatible Chat only, supported `json_schema` requests
use the pinned executor’s schema instruction and `json_object` fallback.
Ordinary OpenAI tool-call correlation follows the pinned identifier and
missing-result rules for supported inputs. The router never executes tools or
creates new calls. Unbounded/malformed inputs are outside this slice.

## Other native Chat connections

- xAI API-key mode: set `GO_ROUTER_XAI_CHAT_KEY` and pass `-xai-chat-models` with the explicitly selected models. Responses and Messages clients convert to this connection's Chat endpoint. OAuth, media and Grok CLI have separate bindings.
- Xiaomi Token Plan: set `GO_ROUTER_XIAOMI_CHAT_KEY` and pass `-xiaomi-chat-models mimo-v2.6-pro,mimo-v2.6-flash`. Use `-xiaomi-chat-region` to select `sgp` (default), `cn`, or `ams`. A legacy `xiaomi-tokenplan-cn` import must keep region `cn`; no input model or alias selects an upstream region. Messages uses that region's native Messages endpoint; Responses converts to Chat. Audio routes are separate.

### OpenCode Go API-key Chat

Set `GO_ROUTER_OPENCODE_GO_CHAT_KEY` in the private operator environment and add `-opencode-go-chat-models glm-5,kimi-k3 -opencode-go-chat-connection inference-a` to a loopback provider-pilot invocation with `-generic-chat-journal`. The connection ID is a stable, nonsecret label **for this credential slot**, not a key, client session, provider or model name. There is one OpenCode Go slot per process; it can coexist with the other listed native connections and a separately configured generic connection. Models come from the pinned curated catalog, including Responses-only and Messages-only models. A selected request such as `{"model":"opencode-go/glm-5","stream":false,"messages":[{"role":"user","content":"hello"}]}` goes to `https://opencode.ai/inference/go/openai/v1/chat/completions`. The model's supported formats determine the native endpoint, with conversion for the other client protocols. The fixed host, API-key mode and explicit connection binding remain unchanged. Neither an environment key alone nor the generic provider ID enables the lane.

OpenCode Go constructs its own outbound session header: a valid native `X-Opencode-Session` takes precedence; otherwise the pinned client/session rules derive it. The resolver uses bounded per-process caches for connection-scoped fallback. Neither this header nor the incoming credentials, cookies or session-selector headers are copied to other connections. Generic operator headers do not apply to OpenCode Go. The dispatch journal records the operator connection ID and body digest, never the session or provider key. Local readiness does not test supplier reachability or credentials.

### xAI and Xiaomi request and response handling

For these two native Chat connections, the OpenAI-format message filter drops empty non-tool turns, removes unsupported content blocks and per-block signature/cache metadata, and translates supported hybrid tool definitions and choices. Native JSON schemas remain native. The shared protocol layer adds Responses and Messages clients while retaining the selected connection's native executor and response projection; see the [integration matrix](../internal/protocol/README.md).

For valid native xAI/Xiaomi Chat replies the gateway applies the pinned 9router
client projection: it corrects a tool-call finish reason, keeps reasoning-only
JSON, cleans empty streaming tool-call deltas, and displays buffered or
estimated token counts on the reference paths. These client-facing numbers
are **not usage accounting**. Upstream errors, size limits, explicit media
selection, cancellation, and incomplete streams still fail closed. Generic
and VolceAPI Chat retain their existing wire behavior.

## Offline acceptance

```sh
go build -o /tmp/go-router ./cmd/go-router
python3 scripts/smoke-generic-chat.py /tmp/go-router
```

The test uses a private temporary journal, a local TLS fixture, and dummy credentials. It compares the actual sent body to the journal digest and verifies JSON, SSE, truncation and redirect rejection against a built binary. It does not send traffic to a real supplier.

The standard `go test ./cmd/go-router` suite additionally builds the real binary and uses local HTTP/HTTPS CONNECT and TLS fixtures to check enforced tunneling, closure of a still-pending CONNECT on cancellation, credential separation, rejection without direct fallback, invalid configuration, and untrusted TLS peers.
