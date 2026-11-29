# Synchronous Antigravity PNG flight (isolated, not a production provider)

This package implements a narrow #21 image-generation path with a **real HTTP
handler, mandatory durable dispatch intent, one injected exchange and a fully
validated output**. It is not registered by go-router. It neither supplies a
provider login nor advertises a model. No production transport or end-user
command is included. The caller must protect the listener (including request
read/write deadlines and authentication), authorize the exchange and take
responsibility for its immutable destination and cancellation contract.

- POST `/v1/images/generations`: exact model
  `antigravity/gemini-3.1-flash-image`, nonempty text prompt, optional negative
  prompt, optional `n:1`, optional `response_format:"b64_json"`, the five known
  size mappings or their explicit aspect ratios. Ratio takes precedence over
  size. Missing ratio keeps the unsuffixed target model.
- Before a single exchange: record operation `image.generate`, route, local
  attempt ID and SHA-256 of target model + NUL + canonical adapter body. It is
  neither a chat intent nor an acknowledgement of upstream work. No prompts,
  image bytes, client headers, credentials or full URLs are journaled.
- Read one bounded native JSON body, bare or wrapped, with one candidate and
  1–4 inline PNGs under a shared validation budget. Text and bounded opaque
  `thoughtSignature` strings are never exposed. Validate PNGs marked
  `thought:true` against the same type, byte, dimension and count limits, but
  exclude them from the response and counts. A missing or explicitly false
  `thought` marks an otherwise valid PNG as final. Reject hidden-only replies,
  mixed payloads, file URLs, invalid images and unsupported images.
  Preserve original bytes and ordering of final PNGs. Normal mode
  returns `{created,data:[{b64_json},…]}`; query `?response_format=binary`
  downloads the first PNG. There is no streaming, asynchronous task, edits,
  binary URL fetch, file creation, retry or alternate destination.
- An optional observer separates image count in a valid reply from the count
  in a complete HTTP write. A short/error write does not confirm delivery;
  writing all bytes is still not proof the user consumed them. These are
  observed **media units**, never billed units or fabricated token usage.
- Limits: two concurrent flights, 32 KiB request, 4 MiB upstream JSON, 45 s
  exchange deadline, four inline PNGs total (hidden plus final), maximum 4096 per side and 4 Mi pixels
  per image. Inspect dimensions before decoding. Cancellation closes the
  exchange body; the injected implementation must honor context and support
  Close concurrently with Read. No output is written before validation.

## Reference and acceptance boundary

Fixed source: codeasier/9router@39a793a282629ad8f1bfd6ce703e5dad26be700a,
`open-sse/handlers/imageProviders/antigravity.js` (blob `44d4072c…`),
`_base.js` (`1df72901…`), `imageGenerationCore.js` (`20da1e7b…`), registry
(`6ee79086…`) and `open-sse/executors/antigravity.js` (`67662e7b…`). The
adapter itself delegates the nonstreaming contents and target model to an
executor and normalizes inline images. **That executor also constructs
project/session and provider-specific client identity.** None of those
identifiers, credential flows or vendor calls are implemented here.

The 20 offline vectors run the exact unmodified adapter with a local
capturing executor: 16 match its returned PNGs, and 4 record a deliberate
safety difference because the reference returns hidden PNGs. Cases cover
all five size mappings, explicit ratio override, negative prompt,
direct/wrapped JSON, ordered PNGs, metadata dropping, explicit false and
hidden-only responses. To reproduce, with Node 24 and a local pinned checkout:
`node testdata/oracle.mjs /path/to/9router | cmp - testdata/oracle.json`.
The Go suite additionally drives HTTP ingress → durable journal → real local
TLS exchange → JSON or byte-exact first PNG download, reopens the journal,
tries a redirect, cancels a live read and tests bad data, output caps, timeout,
partial write and overload. Run `go test -race ./internal/antigravityimage`.

Intentional safety subset: malformed/empty or unsupported images and unknown
input fields fail instead of synthesizing an empty success, accepting
arbitrary suffixes, or dereferencing URLs. Reference image inputs, additional
formats/models, account lifecycle, billing and vendor-network parity are not
claimed. No credential is requested. Public listener/dispatcher integration
requires a verified operator-authorized upstream contract; do not enable an
endpoint merely because these tests pass. This does not close #21 or #22.
