# Trae Enterprise (CN): isolated SOLO wire planning

This is a default-off internal component, not a runnable provider. It has no
HTTP client, token, credential lookup, refresh, OAuth login, catalog cache or
fallback provider. Its two fixed URL constants are the enterprise chat and
directory routes; neither is configurable from a request.

An eventual adapter must resolve the actual credential and its owner from a
trusted store **independently** of the selected route. Never synthesize both
arguments to Bind from the route or user input. Credential generation must
change on rotation. Keep the result local to that connection; pass only
directory pages fetched with that same credential from the fixed enterprise
directory. Pages may arrive out of order; first channel wins in CN directory
order. An absent directory on that connection uses the requested model or the
SOLO default, on the **same** enterprise route. A wrong owner, nonenterprise
provider, unknown channel or mixed snapshot is an error. No session ID is
accepted: each envelope receives its own cryptographically random UUIDv4.

Encode takes only the common SOLO translator's already-normalized messages
and tools (size-bounded at ingress). It is not a substitute for that
translator, the transport, or an access check. DecodeEvent operates on one
framed, size-bounded event; later stages own framing, stream cancellation,
assembly, public completion/error formatting, and journaling. It preserves
usage, text/reasoning/tool deltas, terminal reason and numeric status
classification; deliberately does not echo raw upstream error messages.
No OAuth code, client identity headers, retries, enables or route registration
are introduced by this slice.

## Reproduce the offline oracle

The checked-in synthetic fixtures were calculated using the unmodified
codeasier/9router source at 39a793a282629ad8f1bfd6ce703e5dad26be700a
(build/v0.5.123-patch), modules open-sse/services/traeSolo.js and traeRoutes.js.
With that checkout available, run from this directory:

    node testdata/generate.mjs /path/to/9router > /tmp/enterprise-oracle.json
    cmp /tmp/enterprise-oracle.json testdata/oracle.json
    go test -race .

Coverage: five CN channel responses and ten selected rows, 27 model/session
field vectors, 12 prepared envelopes (generated UUID normalized), 79 event
vectors, negative owner/generation mixes, duplicate/unknown pages, canceled
planning and concurrent session freshness. The reference vectors include dotted I,
contextual Greek sigma, and array-valued tool calls. These are synthetic; there was no
supplier traffic. This is not sign-in validation, a directory/network
integration test or complete end-to-end equivalence with 9router.
