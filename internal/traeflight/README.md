# Opt-in Trae CN single-route handler (plain text)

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

Source oracle: codeasier/9router build/v0.5.123-patch at
39a793a282629ad8f1bfd6ce703e5dad26be700a. Twelve end-to-end reference
vectors compare the entire outbound envelope, gateway and projected public
choices/usage/chunks after normalizing timestamps and generated IDs only.
The generator checks Git blob IDs before evaluating the exact source
offline. No transport or credential access is available to the generator.

    node --no-warnings --experimental-vm-modules internal/traeflight/testdata/oracle.mjs /path/to/extracted/9router > /tmp/trae-flight.json
    cmp internal/traeflight/testdata/oracle.json /tmp/trae-flight.json
    go test -race ./internal/traeflight

Limits: the model is pinned and uses the 9router *empty directory* mapping.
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
