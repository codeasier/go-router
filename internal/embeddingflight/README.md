# One isolated custom embedding request

Nothing in the production router imports this package. Its constructor prepares
one exact public model on one operator-selected custom node; it adds neither a
global route nor a configuration/credential source. Do not point this test
slice at a real service.

* `POST /v1/embeddings` with a JSON object is the only ingress. Resolve the
  exact case-sensitive `provider/model` and send its configured upstream model.
  The caller cannot select a URL, key, origin headers, account or proxy. The
  fixed HTTPS URL accepts an operator version/prefix with optional final
  `/embeddings` or trailing slash. Reject ambiguous URLs, missing key, proxy
  functions and disabled TLS verification at construction; network ownership
  and DNS/egress policy are still the responsibility of the injecting operator.
* Validate and project at most 256 KiB, then persist one local dispatch intent
  with the outbound body digest **before** transport. No request content, key,
  headers or vectors go into the journal. Its record proves intent, **not**
  upstream execution, billing or success. Errors including a closed journal
  prevent dispatch. Recovery never resends a request.
* Issue a single non-replayable application POST with the operator's Bearer,
  JSON content type and identity encoding. No redirect, retry, refresh or
  alternate model. The caller's cancellation and the upstream deadline cover
  transport and response reads; all responses are closed. No partial downstream
  body is emitted on failed reads. At most 16 requests per handler may be in
  flight; the embedding response limit is 1 MiB. Accept explicit, identity JSON
  2xx responses only; normalize success to 200. Preserve provider 4xx/5xx
  status without forwarding its error text or headers.
* The JSON success object is the wire package's projection. An optional
  in-memory observer receives only exact token usage, keyed by the attempt ID.
  Missing, inconsistent, ambiguous and estimated usage remains unknown.
  Observation is not durable usage settlement, and does not imply delivery
  to the downstream client.

The reference is `codeasier/9router@39a793a282629ad8f1bfd6ce703e5dad26be700a`,
especially `open-sse/handlers/embeddingsCore.js` and
`open-sse/handlers/embeddingProviders/{openaiCompatNode,openai,_base}.js`.
The handler tests run the wire package's 44 request and 30 response fixtures
through the fixed route. The public alias is bound locally for these cases,
instead of passing an already-resolved model to the JS core. A separate
HTTP ingress → TLS loopback upstream test uses a real file journal and tests
canonical URL, method, Bearer, projected body hash, vector delivery and exact
usage. Interrupted upstream bodies are tested for both timeout and cancellation.

No live provider was contacted. This is the static-key, one-attempt **subset**,
not full 9router equivalence: no implicit OpenAI default, provider refresh,
operator-custom headers, fallback pool, native media, usage ledger, runtime
registration or external acceptance. These tests do not close issue #21.
