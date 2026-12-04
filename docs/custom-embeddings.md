# Run a single-instance custom Embeddings gateway

The stock `go-router` executable can list one configured model and serve
`POST /v1/embeddings` with one static-key HTTPS upstream. It runs without a
dashboard. Embeddings flags alone enable only Embeddings. With explicit
generic or native VolceAPI Chat configuration, the **same process and
listener** can also serve Chat. Nothing is enabled by an environment key
alone; Messages, media, management and live configuration reload are not
part of this mode.

Use a trusted local host. The listener requires an exact numeric loopback
address and port, rejects a different Host and rejects browser Origin headers.
This does **not** authenticate other local users; do not expose it through
a reverse proxy or use it as a multi-tenant service.

1. Set `GO_ROUTER_EMBEDDINGS_KEY` through your local secret environment. The
   program does not accept a key flag or a key in the base URL. Authorize the
   **exact upstream** and its network before enabling the route; TLS validates
   the endpoint hostname with system roots. No upstream discovery, ambient
   proxy, strict proxy, header override, redirect or fallback is used.
2. Create a new, owner-only journal directory on a durable local filesystem
   exactly once. Start the same binary with the example config, replacing
   the example host, provider, upstream model and connection with yours:

   ```sh
   mkdir -m 700 "$HOME/go-router-embedding-journal"
   go-router -init-provider-journal "$HOME/go-router-embedding-journal"
   go-router -addr 127.0.0.1:20128 \
     -embeddings-provider custom-embedding-demo -embeddings-model alias \
     -embeddings-upstream-model upstream-embed -embeddings-connection emb-1 \
     -embeddings-base-url https://provider.example/v1 \
     -embeddings-journal "$HOME/go-router-embedding-journal"
   ```

   A provider name starts with `custom-embedding-` or `openai-compatible-`.
   The optional upstream model defaults to the unqualified configured model.
   Use nonsecret identifiers; the client sends the qualified public name, never
   the connection, secret or destination. An upstream prefix is preserved and
   `/embeddings` is appended unless already present. Restart for changes.
3. In another terminal on that host:

   ```sh
   curl -f http://127.0.0.1:20128/v1/models
   curl -f http://127.0.0.1:20128/v1/embeddings \
     -H 'Content-Type: application/json' \
     -d '{"model":"custom-embedding-demo/alias","input":"hello"}'
   ```

   Catalog and readiness reflect local configuration, **not** an upstream
   probe. Only the POST contacts the upstream. The synced journal records
   intent and a body digest before each attempt. It is not a billing/usage
   ledger, and recovering it does not replay a request. Unknown models do
   not dispatch; interrupted or invalid responses are not returned as success.

## Serve generic Chat and custom Embeddings on the same port

Keep the Embeddings key and journal above. Set `GO_ROUTER_GENERIC_CHAT_KEY`
in the local secret environment and initialize a **different** private journal
for Chat. Run **one** process with both sets of flags (stop any previous
standalone listener on that port):

```sh
mkdir -m 700 "$HOME/go-router-chat-journal"
go-router -init-generic-chat-journal "$HOME/go-router-chat-journal"
go-router -addr 127.0.0.1:20128 \
  -generic-chat-provider openai-compatible-demo -generic-chat-models chat-a \
  -generic-chat-base-url https://chat.example/v1 \
  -generic-chat-journal "$HOME/go-router-chat-journal" \
  -embeddings-provider openai-compatible-demo -embeddings-model vector-a \
  -embeddings-upstream-model upstream-embed -embeddings-connection emb-1 \
  -embeddings-base-url https://vectors.example/v1 \
  -embeddings-journal "$HOME/go-router-embedding-journal"
```

`GET /v1/models` lists both qualified model IDs in sorted order. Either
operation must use its own model: `openai-compatible-demo/chat-a` at
`POST /v1/chat/completions`, `openai-compatible-demo/vector-a` at
`POST /v1/embeddings`. Different models may share a provider name; an
identical qualified model ID or shared journal refuses startup. One local
`/readyz` indicates both configurations initialized, not that either provider
or credential has been tested live. Each request still uses only its own
credential, HTTPS origin, operation-specific limits and journal; generic
operator headers apply only to Chat. No retry, cross-route fallback or resume
on restart. Strict proxy (even set empty), management and synthetic modes
cannot be combined with Embeddings.

## Serve native VolceAPI Chat and custom Embeddings on the same port

Use `GO_ROUTER_VOLCE_CHAT_KEY` for Chat, `GO_ROUTER_EMBEDDINGS_KEY` for
Embeddings, and two different initialized journals. For example:

```sh
mkdir -m 700 "$HOME/go-router-volce-journal"
go-router -init-provider-journal "$HOME/go-router-volce-journal"
go-router -addr 127.0.0.1:20128 \
  -volce-chat-models kimi-k3 \
  -generic-chat-journal "$HOME/go-router-volce-journal" \
  -embeddings-provider custom-embedding-demo -embeddings-model alias \
  -embeddings-upstream-model upstream-embed -embeddings-connection emb-1 \
  -embeddings-base-url https://vectors.example/v1 \
  -embeddings-journal "$HOME/go-router-embedding-journal"
```

`/v1/models` lists both `custom-embedding-demo/alias` and
`volceapi/kimi-k3` in sorted order. Use the exact VolceAPI ID only with
`POST /v1/chat/completions` and the exact vector ID only with
`POST /v1/embeddings`. Native Chat keeps the fixed VolceAPI endpoint and
its existing Chat JSON/SSE behavior. There is no VolceAPI host or header
override. Generic Chat flags (apart from the shared Chat journal flag),
other native Chat providers, OAuth, and extra serving modes cannot be
added to this combination. For either standalone mode, omit all launch
options for the other lane. A request failure or cancellation cannot
trigger the other operation as a fallback.

**Verification:** the Linux subprocess test builds `./cmd/go-router`, starts
it against an isolated TLS fixture and checks the public endpoints. It compares
44 request vectors and 30 response vectors with fixed
`codeasier/9router@39a793a282629ad8f1bfd6ce703e5dad26be700a`, including
forwarded bodies, no-send errors, and preservation of response/usage fields.
Cancellation, default-off behavior, untrusted TLS and no startup replay are
also checked. A two-origin subprocess case tests simultaneous Chat and Embeddings,
model/credential isolation, independent durable intents and no startup replay.
For VolceAPI coexistence, the stock subprocess verifies selection and
catalog without making a provider request. A separate test-only build
maps just the fixed Chat authority to an isolated loopback TLS origin;
the composed handlers exercise independent TLS origins and journals,
JSON/SSE, cross-operation model rejection, and error/cancellation isolation.
The shared [dispatcher](../internal/dispatcher/README.md) now persists final
execution facts and validated usage when available. This is not a live supplier
run, a multi-model pool, media support or account/billing settlement. See the
[handler contract](../internal/embeddingflight/README.md).
