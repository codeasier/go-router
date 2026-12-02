# Opt-in Trae CN single-route handler (plain text)

Chat is the native ingress to this text slice. Responses and Messages clients
are supported through the [Go protocol bridge](../protocol/README.md), retaining
the selected personal/enterprise binding and the text-only native scope.

This package is not registered in the production router. Calling New creates a
net/http handler for one authorized local tenant, provider (trae or
trae-enterprise), connection, credential generation and registered model.
Attach it only behind local authenticated middleware that authorizes that
specific grant. Identify returns the grant; Lookup returns independently
stored credential ownership. Changing any component blocks the send.

The route accepts POST /v1/chat/completions. It prepares a personal or
enterprise SOLO message, records the bound provider, model, connection scope
and a digest in the instance's durable attempt journal, and invokes the
explicit one-shot transport at most once. The chosen provider pins the exact
gateway. No caller-provided session, gateway, transport headers, tools or
account are forwarded. Enterprise creates a fresh UUID for each request;
personal uses none. Serve on a properly bounded HTTP server (request/read and
response/write deadlines) with an interruptible body for each upstream call.

Covered: plain string messages, developer-to-system translation, upstream
streaming with downstream JSON aggregation or SSE, reasoning deltas, usage
(including distinct absent, empty and explicit numeric zero), explicit
terminals (including provider-declared network_error after partial output),
leading error classification, redacted stream failures and
cancellation. A recorded intent is not a settlement/usage/billing receipt.
A disconnected or incomplete attempt is never silently retried.
The stream decoder accepts one initial UTF-8 BOM, not a BOM on later frames.

Source oracle: codeasier/9router build/v0.5.123-patch at
39a793a282629ad8f1bfd6ce703e5dad26be700a. Twelve end-to-end reference
vectors compare the entire outbound envelope, gateway and projected public
choices/usage/chunks after normalizing timestamps and generated IDs only.
The generator checks Git blob IDs before evaluating the exact source
offline. No transport or credential access is available to the generator.

    node --no-warnings --experimental-vm-modules internal/traeflight/testdata/oracle.mjs /path/to/extracted/9router > /tmp/trae-flight.json
    cmp internal/traeflight/testdata/oracle.json /tmp/trae-flight.json
    go test -race ./internal/traeflight

Use the same generator with `bom` as the final argument to reproduce
`testdata/stream-bom.json` (initial data, usage, leading errors and a midstream control).

## Optional local directory snapshot

A route created with `New` still uses the 9router empty-directory mapping.
An operator with an already-authorized local CN catalog may instead attach
`snapshotHandler, err := handler.WithCatalog(originalObservedAt, pages)` and
serve that new handler. Each page carries its independently recorded tenant,
provider, connection and credential generation, one native CN channel name,
and only the ID/display name/usage/optional remote-service flag for each row.
This API is for trusted local construction, never request input.

Pages may be missing or out of order. Both codecs apply the pinned five-channel
order; the first exact config ID survives, a case-insensitive ID beats any
display alias, and a miss uses the pinned model with `solo_work_lite`. With
a directory, the completion and every SSE chunk report the exact outbound
config ID as `model`, as in the pinned SOLO executor. The registered model
still authorizes ingress and is recorded in the intent journal. An
invalid/mismatched snapshot is rejected, not retried or installed. The handler
does not retain caller-owned row slices or booleans. Max 5 distinct pages,
1,024 total rows, 512 valid UTF-8 bytes per text field, 64 KiB total field
bytes; control characters are rejected. The snapshot expires ten minutes after
its original observation. Install a fresh handler with fresh approved data to
renew. Expired or future-dated data and changed credential ownership fail
closed; expiration is not a reason to use the legacy empty mapping.

The offline catalog oracle runs the pinned source functions against fourteen
synthetic selection probes (including alias/ID collisions, channel and row
ties and excluded rows). It verifies JSON and SSE response labels with the
blob-verified `open-sse/executors/trae.js`, substituting a fixture catalog and
a test-only transport, not running discovery or credential logic. Each probe
is exercised via real local HTTP ingress and one test-only TLS relay POST per
lane and response mode (56 requests, zero vendor traffic).
Regenerate the vector file with the same command as above plus `catalog` as
the last argument, redirecting the result to `/tmp/trae-catalog.json` and
comparing it with `testdata/catalog.json`.

Limits: the client-facing model remains pinned to the registered local route.
No authenticated directory retrieval, live supplier calls, real client
identity configuration, credential bootstrap/refresh, global lane, routing
registration, tool history or multimodal parity is claimed. Request shape
outside the supported text subset fails instead of dropping fields. Strict
local limits and requiring a valid, framed terminal (rather than guessing
success on upstream EOF) differ from the JS reference on malformed input.
The caller supplies a trusted read-only credential lookup and an authorized
transport with no redirects, implicit retries, fallback or credential
replay. Synthetic local HTTP and the fixed source comparison are not a
live-provider or full-provider acceptance result.
