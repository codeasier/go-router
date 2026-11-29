# Codex-family native Responses wire slice

This package is not a provider registration. It performs an in-memory transformation for a *previously* selected model, lane and connection. It contains no destinations, secrets, authentication client, remote image fetching or retry machinery.

- `Prepare`: input JSON → normalized regular/Lite request. The scheduler supplies authoritative catalog metadata, optional resolved session hint, and default instructions; the untrusted body cannot choose the provider, account or upstream model. The client can request JSON or streaming; the upstream body always requests streaming and disables storage.
- `Read`: take ownership of one upstream response body. Optionally emit validated Responses events to a streaming client; return an ordered single JSON response at completion. Destination callback errors and context cancellation stop consumption. Do not use a blocking reader whose Close cannot interrupt reads.
- Cache/session IDs deliberately hash a length-unambiguous (format version, provider, connection, hint) tuple, including explicit client cache hints. The reference may emit a client-provided key verbatim. This is a deliberate namespace boundary, not byte-for-byte session-ID parity. Only provide nonsecret stable account IDs and session hints.
- Responses JSON and SSE frames are bounded; invalid/ambiguous frames and upstream errors cannot become a successful aggregate. Errors carry no upstream error text. In contrast to the reference converter, the caller must have an actual terminal event with a response ID; EOF or [DONE] alone is not success. Event framing accepts both LF and CRLF; a terminal event needs an actual blank-line separator (EOF does not dispatch pending data). The aggregate uses null for absent usage and preserves only explicitly observed counters, including zero; it never computes a missing total. Older reference defaults that fabricate zeros or dispatch at EOF are not the contract here. Only an actual response.completed or response.done event can complete the stream. The terminal response needs its own matching ID and, if present, status completed; response.done without status is supported as in the pinned terminal-event test blob 32ee66c37c650a576361aeba8cf500f679eb3649. Typed discriminators must agree, and non-null upstream error fields prevent forwarding or successful aggregation. The streaming caller is responsible for client-side SSE framing and sanitized failure reporting.

## Offline reproducibility

Reference: `codeasier/9router@39a793a282629ad8f1bfd6ce703e5dad26be700a` (build/v0.5.123-patch). Golden generators verify the Git blobs before running any reference code. They only invoke pure adapters, with synthetic messages, session and default instructions; no credentials, network calls or SDK installation. From this directory:

    node testdata/oracle.mjs /path/to/pinned/9router | cmp - testdata/requests.jsonl
    node testdata/aggregate-oracle.mjs /path/to/pinned/9router | cmp - testdata/response.jsonl
    go test -race -count=1 .

Request vectors cover store/stream, allowlisted fields, regular/Lite and hosted search fallback, tool schema, stored history, server IDs, reasoning, effort, aliases, explicit/implicit cache. The 27 JS outputs run against both lanes; cache value isolation has independent Go assertions. Four JS-derived streamed aggregates check output ordering, tool results, sparse items, alias terminals and usage. Independent negatives cover duplicate fields, malformed/oversize data, early EOF, failed and incomplete terminals, identity mismatch between event/data, and interruption. Reference paths:

- `open-sse/executors/codex.js`, `open-sse/providers/registry/{codex,codex-backup}.js`, `open-sse/providers/codexFamily.js`
- `open-sse/translator/formats/responsesApi.js`, `open-sse/utils/codexToolSchema.js`, `open-sse/utils/sessionManager.js`
- `open-sse/handlers/responsesHandler.js`, `open-sse/transformer/streamToJsonConverter.js`, `open-sse/utils/responsesStreamHelpers.js`, `tests/unit/openai-responses-terminal-event.test.js`

Not covered: HTTP ingress/egress or routing, compact/Chat/media conversions, model eligibility or entitlement, upstream OAuth/refresh, secret storage, quota/failover, end-to-end account/session resolution, or contacting real suppliers. Do not register a supported/production capability on this evidence alone. Hosted tool definitions are inert wire metadata here; forwarding one says nothing about account access or execution.
