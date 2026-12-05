# go-router Architecture

Status: **M0 complete; M1 next**. Implementation package names and interfaces may change through an ADR.

## 1. High-level shape

```text
client
  |
  v
[ HTTP ingress ]
  |  auth, request limits, protocol detection
  v
[ Router ] -- alias / combo / fallback / smart selection
  |
  v
[ Provider adapter ] -- request build, auth, transport selection
  |
  v
[ Dispatcher ] -- dispatch intent, wire attempt, retry class, cancellation
  |
  v
upstream provider
  |
  v
[ Stream translator ] -- SSE framing, protocol projection
  |
  v
[ Settlement ] -- usage, result, unknown range, request close
  |
  v
client
```

The JS 9router engine remains the reference implementation and the fallback for out-of-scope providers. go-router runs separately from 9router.

The Dashboard and fleet controller are hosted in this repository but deployed separately from gateway nodes. Inference never traverses either. Nodes expose a separately authenticated management surface for stable identity, capabilities, health, applied revision and telemetry. The controller validates and reconciles versioned desired configuration and manages ingress policy through a separate adapter. See [ADR 0003](adr/0003-fleet-control-plane.md).

## 2. Packages

```text
cmd/go-router/          process entry point, flags, signals
internal/server/        HTTP server, routing table, middleware, health
internal/config/        file + env configuration, validation, redaction
internal/auth/          service keys, provider credential resolution
internal/registry/      provider metadata and model catalog
internal/router/        aliases, combos, fallback, account selection
internal/provider/      provider adapters
internal/dispatch/      wire attempts, retry classes, barriers, cancellation
internal/stream/        SSE parsing/framing and client protocol projection
internal/usage/         usage normalization and quality/coverage
internal/store/         SQLite persistence and migrations
internal/import9r/      read-only 9router import (M3.2)
internal/observability/ log plumbing, metrics, readiness, drain (M3.4; no tracing yet)
internal/server/          listeners, including the opt-in /metrics and /debug/pprof routes
internal/version/       build metadata
```

Rules:

- `internal/dispatch` is the only package allowed to call the upstream HTTP transport for inference.
- Provider adapters build requests and parse responses; they do not retry on their own.
- Control operations (token refresh, catalog, upload, download, poll) are declared explicitly and never counted as inference calls.
- `open-sse`-style provider behavior is reimplemented, not imported.

## 3. Request lifecycle

1. **Ingress**: accept HTTP, authenticate the service key, assign a request ID, enforce body/rate limits.
2. **Normalize**: detect the client protocol (OpenAI Chat, Anthropic Messages, OpenAI Responses), parse the request, preserve unknown fields where the protocol allows.
3. **Route**: resolve alias/combo, choose provider and connection, apply fallback order, check capacity.
4. **Prepare**: refresh credentials if needed, build the upstream request, record a dispatch intent.
5. **Dispatch**: send the request through the dispatcher. On network/status failure, classify the result before deciding whether a retry is allowed.
6. **Stream**: translate upstream SSE chunks to the client protocol. Backpressure is applied by the consumer; cancellation closes the upstream body.
7. **Settle**: record the final result and usage snapshot; release capacity and connection resources.
8. **Deliver**: finish the client response, flush, and close.

## 4. Execution facts

Every inference attempt produces a durable record with at least:

- request ID, attempt ID, provider, model, connection ID, operation type
- dispatch intent timestamp and body digest
- result (`NOT_SENT`, `REJECTED_WITHOUT_EXECUTION`, `EXECUTED`, `UNKNOWN`)
- last known usage and its quality/coverage
- retry decision and the receipt for any resend

The dispatcher must fail closed when a required record cannot be committed. A client-visible `UNKNOWN` must never be silently converted into a retry.

## 5. Provider adapter contract

The exact interface is not frozen yet. The intended responsibilities are:

```go
type Adapter interface {
    ID() string
    Prepare(ctx context.Context, req *Request) (*UpstreamRequest, error)
    Decode(resp *http.Response) (*Response, error)
    Stream(ctx context.Context, resp *http.Response, sink StreamSink) error
}
```

Adapters may use a shared base implementation for:

- JSON body construction and field normalization
- auth header application
- transport/format selection
- SSE error detection
- tool-call and usage extraction

## 6. Storage

v1 starts with SQLite so a 9router snapshot can be imported read-only. Candidate schema areas:

- provider connections (secrets encrypted)
- provider nodes and custom OpenAI-compatible providers
- aliases, combos, and routing settings
- service keys and access policy
- usage events and request summaries
- dispatch/attempt records

Driver decision: pure-Go `modernc.org/sqlite` behind `internal/store`, recorded in [ADR 0004](adr/0004-sqlite-driver.md) with the concurrent read/write benchmark in [docs/benchmarks/sqlite-driver.md](benchmarks/sqlite-driver.md). The schema and migration framework are implemented; repositories, the read-only import and the admin API are still open.

## 7. Configuration

- One config file (YAML is the default proposal) plus environment overrides.
- Secrets can reference files or environment variables; exported config redacts them.
- Provider/model catalogs can be loaded from the config or a JSON catalog file.
- Validation happens at startup; invalid config fails fast with actionable errors.

## 8. Observability

- Structured JSON logs with request/attempt IDs; no bodies or secrets by default.
- Prometheus metrics: requests, attempts, retry classes, SSE streams, bytes, latency histograms, provider/connection health.
- Optional pprof, disabled by default.
- Health endpoints distinguish process liveness from upstream readiness.

## 9. Testing

- Unit tests with `httptest` upstream simulators.
- Golden fixtures for protocol translation and SSE ordering.
- Table-driven provider matrices for aliases, headers, body normalization, and error mapping.
- Race detector on concurrent stream tests.
- Fuzz tests for SSE and JSON parsers.
- Parity harness: replay normalized requests against 9router and go-router, compare responses, usage, and error envelopes.
- Load/soak harness for G3 targets.

## 10. Deployment

- Single binary, static by default where dependencies allow.
- Docker image (distroless or minimal) with non-root user and read-only root filesystem.
- systemd unit example.
- Configuration and data directories are explicit; no writes to the 9router production data directory.

Implemented in `Dockerfile` (distroless `nonroot`, no shell, read-only root filesystem), `deploy/systemd/` and `docs/deployment.md`. The image's only writable path is the dispatch journal directory, which must be owner-only and owned by the runtime UID. Secrets are supplied at run time through the environment; no build argument carries one. `scripts/smoke-container.py` proves an unprivileged, read-only, drained run end to end and runs in CI.

## 9.1 Ingress authentication

- Service API-key authentication for the inference plane is opt-in: keys come from `GO_ROUTER_INGRESS_KEYS` and/or `GO_ROUTER_INGRESS_KEYS_FILE`, and a present-but-empty or malformed set stops startup.
- Keys are validated, bounded, kept only as SHA-256 digests and compared in constant time; several keys may be accepted so a rotation has no gap.
- Authentication runs inside request instrumentation and outside the route mux: a refusal is counted, logged and identified, and never reaches handler state. A drain refuses work first, and the local Host/Origin check still precedes authentication.
- Liveness and readiness probes stay unauthenticated so a supervisor can observe a node; the management listener keeps its own keys and the metrics listener stays loopback-only.
- See [ADR 0008](adr/0008-ingress-authentication.md) and [`docs/ingress-auth.md`](ingress-auth.md).

## 9.2 Request identifiers in error envelopes

- `internal/apierr` renders every gateway error envelope: `request_id` is appended last inside the `error` object, values are JSON-escaped, and a mid-stream SSE error frame carries it as well.
- The member appears only when the listener middleware allocated an identifier, so a handler mounted without instrumentation is byte-identical to before and no response advertises an empty correlation key.
- Writers that already build a map keep it (`apierr.Detail`); literal writers use `apierr.Object`, `apierr.Flat`, `apierr.Frame` and `apierr.Data`. No handler imports another handler.
- Text/plain refusals — management API, metrics listener, local Host/Origin check, drain gate, failed identifier allocation — keep their bodies and rely on the `X-Request-ID` header.
- See [ADR 0009](adr/0009-request-identifiers-in-error-envelopes.md).

## 9.3 Inference listener limits

- `internal/ratelimit` is one token bucket per inference listener, opt-in through `-ingress-rate-limit` (requests per second, `0` disables) and `-ingress-rate-burst` (`0` derives it from the rate). The bucket starts full and both flags are validated with fixed bounds; a burst without a rate is a configuration error.
- It runs inside instrumentation, after ingress authentication and outside the route mux, so a refusal is counted, logged and identified, a drain and a locality failure and an unauthenticated request never spend a token, and no handler state changes. Probes are exempt; the management and metrics listeners do not use it.
- A refusal is `429` with `Retry-After` in whole seconds, `Cache-Control: no-store` and `{"error":{"message":"rate limit exceeded","request_id":"<id>"}}`. It is one bucket per listener: not per key, per client or per route, and not a quota, a meter or a billing input.
- The default inference listener also bounds `ReadTimeout` (10s), `IdleTimeout` (30s) and `MaxHeaderBytes` (16 KiB) like the local listeners. It deliberately has no `WriteTimeout`: the drain deadline and the per-attempt context deadlines bound the work instead of truncating a committed stream.
- See [ADR 0010](adr/0010-inference-listener-limits.md) and [`docs/rate-limits.md`](rate-limits.md).

## 9.4 Configuration surface

- Serving flags may be overridden by `GO_ROUTER_<FLAG>` through an explicit allowlist; an explicit flag wins, action flags and routing inputs (`-chat-model-alias`) are never overridable, and variables with their own contract (secrets, outbound header snapshot, strict proxy URL) keep their meaning. An unparsable value stops the node with a value-free diagnostic.
- `-print-config` exports the effective configuration as JSON and exits before anything is opened: build metadata, node ID, capability inventory, effective flags, the overrides the environment applied, secret **presence only**, and the applied managed artifact's path, revision and digest.
- `GET /admin/v1/status` reports a sorted, deduplicated capability inventory derived from the effective configuration; an apply receipt stays the four fields an operator compares.
- `-config-file` (or `GO_ROUTER_CONFIG_FILE`) names one YAML document of flag names and scalar values. Precedence is command line, then environment, then file, then default; the file may set only allowlisted serving flags, may not name itself, and carries no secrets. The loader refuses a non-regular or oversized file, a second document, a duplicate key, a non-scalar, an alias and a null, with diagnostics that name the key and never echo a value. `gopkg.in/yaml.v3` is the only new direct dependency, and YAML being a superset of JSON means the same loader accepts JSON.
- See [ADR 0011](adr/0011-configuration-surface.md), [ADR 0012](adr/0012-startup-configuration-file.md) and [`docs/configuration.md`](configuration.md).

## 9.5 Interrupted Chat streams

- An interrupted Chat stream on the generic and native-Chat lanes ends with exactly one identified event: `event: error` with `{"error":{"code":…,"message":…,"request_id":…}}`, rendered by `internal/apierr`. The code is `upstream_error`, `incomplete_upstream_stream` or `invalid_upstream_response`; messages are fixed text and no upstream body, status, header or provider message is forwarded.
- A `[DONE]` is never fabricated for an interrupted stream, and the attempt classification is unchanged: one outcome, no continuation to another target.
- Nothing is written when the committed media was not `text/event-stream`, when the client context is already done, or when the failure was delivering bytes to that client. A per-attempt deadline that expires while the client is still connected is still reported.
- Managed Volce, converted targets and Responses upstreams still abort the connection with `http.ErrAbortHandler` instead of ending it cleanly; they do not yet emit an error event.
- See [ADR 0013](adr/0013-interrupted-stream-error-event.md).

## 9.6 Usage evidence

- The Chat lane validates `prompt_tokens`, `completion_tokens` and `total_tokens` as one all-or-unknown set, and now also reads `prompt_tokens_details.cached_tokens` and `completion_tokens_details.reasoning_tokens` as optional detail counters. Details never travel without validated core counters, and each counter is independently fail-closed: a missing container, a non-object, an ambiguous member, a null, a negative, a fractional or a string value leaves it unknown — nil, never zero.
- `dispatcher.ChatUsage` maps those details to `attemptlog.Usage.CachedInput` and `ReasoningOutput`; a reported zero stays a zero and an absent counter stays nil.
- `attemptlog.Outcome.UsageSource` records how usage was obtained: `upstream` with validated counters, `unknown` when nothing validated was observed (absent, ambiguous, estimated, negative, inconsistent, or no terminal observation). An empty value is a record written before the field existed and stays readable; inconsistent combinations are refused and still fence new dispatch.
- A generic Chat stream may also confirm usage from its **last content frame** when the endpoint reports it there instead of in a separate usage-only frame; an earlier mid-stream counter is never used, the counters must still pass the all-or-unknown validation, a separate usage frame still wins, and an incomplete stream records nothing. The native and OpenCode Go lanes keep the reference rule that only a separate final usage frame confirms usage.
- An upstream that speaks Anthropic Messages is read with a separate pointer-based shape (`chatwire.MessagesUsage`): the `input_tokens`/`output_tokens` core pair is all-or-unknown, the cache counters are optional and degrade to nil, and `total_tokens` stays nil because Messages reports no total and its input counter excludes the cache counters. In a stream, input comes from `message_start`, output must come from a `message_delta`, the last statement per counter wins, a decreasing counter is untrustworthy, and nothing is recorded before `message_stop`. A converted response records the original upstream counters, not the converted Chat ones.
- See [ADR 0014](adr/0014-usage-details-and-quality.md), [ADR 0015](adr/0015-final-content-frame-usage.md) and [ADR 0016](adr/0016-messages-upstream-usage.md).

## 10.1 Outbound destinations

- An operator-supplied upstream URL is a destination decision, not only a syntax check.
- `internal/netpolicy` refuses loopback, private, link-local, carrier-grade NAT, multicast and reserved destinations by default, before a journal or listener is opened.
- The transport resolves the host itself and connects only to an address the policy checked, so a name cannot be rebound to an internal address after configuration.
- Redirects are never followed on an inference path; a strict proxy never falls back to a direct connection.
- `-allow-private-upstreams` permits internal destinations for local development and tests only. See [ADR 0007](adr/0007-outbound-destination-policy.md).

## 11. Open decisions

- Config format and secret provider.
- Admin API surface and authentication.
- Browser automation is out of the current migration scope; revisit its architecture only if a browser provider is explicitly added.
- Dashboard runtime, management authentication, and ingress adapter details for the first fleet pilot.
- Whether to reuse the 9router provider catalog JSON or generate a Go-native catalog.
