# Run a single-instance custom Embeddings gateway

The stock `go-router` executable can list one configured model and serve
`POST /v1/embeddings` with one static-key HTTPS upstream. It runs without a
dashboard. This opt-in mode is **Embeddings only**: Chat, Messages, media,
management and live configuration reload are not mounted. The existing Chat
and default modes do not change. A key in the environment alone does nothing.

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

**Verification:** the Linux subprocess test builds `./cmd/go-router`, starts
it against an isolated TLS fixture and checks the public endpoints. It compares
44 request vectors and 30 response vectors with fixed
`codeasier/9router@39a793a282629ad8f1bfd6ce703e5dad26be700a`, including
forwarded bodies, no-send errors, and preservation of response/usage fields.
Cancellation, default-off behavior, untrusted TLS and no startup replay are
also checked. This is not a live supplier run, a multi-model pool, media
support or durable usage settlement. See the
[handler contract](../internal/embeddingflight/README.md).
