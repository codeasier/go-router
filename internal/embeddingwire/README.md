# Custom embedding node: offline wire contract

This package is not a route or a provider. Nothing calls it by default. It is a
building block for the custom node portion of issue #21, **not** evidence for a
live deployment, native provider, image/media generation, or completed endpoint.

- `ProjectRequest` takes an already-resolved upstream model, not the client's
  public alias. It forwards string/array input, including token arrays, defaults
  a falsy encoding to `float`, and projects only a finite positive converted
  dimension. An undeclared `input_type` and all unrelated top-level keys are
  dropped. No URL or credentials are accepted here.
- `ReadResponse` takes an already-classified HTTP success body. It returns the
  original JSON object (including vector representation and extensions). It
  separately reports usage only if the provider supplies a positive JS-safe
  prompt count, zero completion count, and an equal total, with no boolean
  `estimated: true`. Nullish aliases have the same precedence as the reference;
  missing completion alone defaults to zero. Missing/invalid evidence is nil;
  do not record zero or infer usage from the input or vectors.
- Local guardrails: request and projected body at most 256 KiB, response at
  most 1 MiB, a single valid UTF-8 JSON object, duplicate projected request
  fields rejected, ambiguous duplicate accounting fields yield no usage.
  Response JSON is preserved, not reserialized as JavaScript would do. Semantic
  replay covers ordinary interoperable JSON; neither byte serialization parity
  nor identical behavior on malformed/non-interoperable JSON is claimed.
- HTTP ingress/egress, status policy, content type, target binding, credential
  ownership, fallback, persistence, cancellation and close belong to the caller.
  In particular this slice does not supply a default URL or enable any upstream.

## Offline comparison

The 44 request and 30 response vectors are generated independently from
`codeasier/9router` at `39a793a282629ad8f1bfd6ce703e5dad26be700a`:
`open-sse/handlers/embeddingsCore.js`, its custom OpenAI-compatible node
adapter, and the exact usage helper in `src/sse/handlers/embeddings.js`.
The replay runs the pinned JS core with in-memory fetch; no credentials or
external traffic are required. Executor/refresh services are replaced for
the success path, not tested. Standard Go tests consume the committed fixture
without Node or a reference checkout. Oracle refresh (Node 24+, existing clean
checkout):

    node --disable-warning=MODULE_TYPELESS_PACKAGE_JSON internal/embeddingwire/testdata/replay.mjs /path/to/9router > /tmp/embed-parity.jsonl
    cmp /tmp/embed-parity.jsonl internal/embeddingwire/testdata/parity.jsonl
    go test -race ./internal/embeddingwire
