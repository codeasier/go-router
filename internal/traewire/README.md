# Trae personal CN: isolated SOLO wire operations

Reference: `codeasier/9router` build/v0.5.123-patch at
`39a793a282629ad8f1bfd6ce703e5dad26be700a`.
The oracle reads only the route constants and SOLO service from that Git
object (blob IDs `abce292cd1d32a23c87a2a0c32a876b6520b5360` and
`35a88f5649d2aae58f710a251c155292f01bef56`, respectively).

- Before doing any projection, bind the chosen provider and **verified**
  connection owner ID. The personal CN lane accepts only exact `trae` for
  both; the zero value is unusable. Bind does not validate credentials.
- Resolve a model from up to five independent, bounded CN directory documents.
  Channel order and first-owner precedence come from the reference. A catalog
  miss keeps the requested model and uses the default SOLO function. This
  package neither fetches nor caches any directory. Case conversion uses the
  Unicode tables of the installed Go toolchain; fixtures cover ordinary IDs,
  Chinese names, dotted I, and Greek final sigma, not all Unicode versions.
- For plain text chat, project trusted target plus supported openai messages
  to a personal SOLO request with stream=true (even for downstream nonstream).
  Unknown top-level transport/credential fields and client session_id are not
  copied. Structured content, message extensions and tool-history/selection
  requests are deliberately rejected, never sent as text-only. The reference
  supports more request shapes; these are **not** parity claims for them.
- For one already parsed SSE event, normalize output/reasoning, tool fragments,
  usage and terminal reason; distinguish explicit failures from output/usage
  carrying a status-like field. Only numeric code and HTTP classification
  are exposed on failure, deliberately omitting the source's untrusted
  free-text message. A 1 MiB document/event/input cap is local hardening.
- No live route, token, session consumption, account switching, network,
  credentials, enterprise/global fallback, retries or tool invocation.
  Still needed before claiming end-to-end parity: authenticated discovery
  and transport, ingress and proxy/journal integration, richer request
  normalization, SSE framing/aggregation, completion/finish policy,
  cancellation and independent integrated acceptance.

`testdata/oracle.json` comes from executing the pinned JavaScript on
synthetic inputs only; not copied from an existing Go output. Expected JSON
is compared structurally (not serializer whitespace or object member order).
The node VM stubs I/O imports and needs only a local reference clone:

    node --no-warnings --experimental-vm-modules internal/traewire/testdata/oracle.mjs /path/to/9router > /tmp/trae-oracle.json
    cmp /tmp/trae-oracle.json internal/traewire/testdata/oracle.json
    go test -race ./internal/traewire
