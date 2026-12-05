# Instance acceptance gap progress

This tracks the node-side batches from the issue/roadmap audit. The first batch
was merged through [PR #84](https://github.com/codeasier/go-router/pull/84)
at `531e33c`; the execution-facts and routing follow-up was merged through
[PR #86](https://github.com/codeasier/go-router/pull/86) at `a877d15`; the
storage and import batch was merged through
[PR #87](https://github.com/codeasier/go-router/pull/87) at `4bf8bd0`; the admin
API batch through [PR #88](https://github.com/codeasier/go-router/pull/88) at
`26ee767`, observability through
[PR #89](https://github.com/codeasier/go-router/pull/89) at `d6015af`, packaging
and the security review through
[PR #90](https://github.com/codeasier/go-router/pull/90) at `a985514`, and the
M1.1 batches through
[PR #91](https://github.com/codeasier/go-router/pull/91)–[PR #95](https://github.com/codeasier/go-router/pull/95)
at `b565245`. Nothing here declares an issue, milestone or core v1 complete.
The original acceptance criteria in [GOALS](GOALS.md) and the
[roadmap](ROADMAP.md) still apply.

| Acceptance item | Implemented and verified here | Still required |
| --- | --- | --- |
| #6: custom Chat/Responses upstream selection | `-generic-chat-protocol chat\|responses`; fixed connection destination and credentials, all three client protocols, JSON/SSE, no protocol fallback | Remaining #6 provider/protocol acceptance and reference evidence |
| #7: fixed 16-request admission ceiling | `-chat-max-in-flight 1..16384`, default 16; shared across routes and managed Volce generations; actual stock executable accepted 1,024 held streams and rejected the next request before dispatch | Full G3 no-TLS, same-host 9router comparison, p99, TTFB, RSS, shutdown and 10,000-stream targets |
| #4/#7: single-file journal capacity and serial sync bottleneck | Retained sealed segments, bounded group commit, full-chain replay fencing, synced per-intent authorization, corruption/failure rejection, close/drain | Finite-capacity archival policy; prolonged crash/load validation |
| #4: dispatcher and durable execution facts | Shared one-shot boundary across implemented handlers; immutable synced outcomes; four evidence classes; missing final recovers UNKNOWN; cancellation closes bodies; outcome failure fences new dispatch; AST bypass guard | Merged in PR #86; billing/account settlement and extended usage coverage belong to later work |
| #13: combos, request-scoped fallback and account priority | Immutable routing snapshot with per-connection priority and eligibility, published combos over canonical models, one receipt and one outcome per attempt, continuation only after `NOT_SENT` or a trusted refusal, no continuation after `UNKNOWN`/`EXECUTED`/429/cancellation, no continuation after client bytes, observed usage aggregation | Merged in PR #86; operator publication of combos/priorities (connection management, #16/M3); cross-flight combos over unregistered OAuth handlers; quota/health-aware scheduling; live-provider fallback evidence |
| #14: SQLite driver, schema and migrations | `internal/store` on pure-Go `modernc.org/sqlite`; one writer with `BEGIN IMMEDIATE`, `query_only` reader pool, WAL, `synchronous=FULL`, 5s busy timeout; versioned migrations with checksums and fail-closed verification; configuration and telemetry tables; sealed-only connection secrets; append-only `dispatch_records`; driver comparison benchmark | Merged in PR #87; key distribution, retention and archival policy; the store is read only through the opt-in admin API, never by an inference path |
| #16: minimal admin API | `internal/adminapi` over `internal/store`: read-only providers and usage summaries, connection CRUD, secret-free responses (opaque `credential_ref`, sealed-secret presence only, metadata, credential reference and base URL re-validated before they are echoed), fixed error text, bounded bodies, windows and scans; `internal/server` mounts it only with `-admin-store`, adds a capability-less service-key class that is `403` on every admin route, refuses an unmatched admin path before the `404` and keeps the read/write key split; `Repos.UsageSummary` aggregates `usage_events` with all-or-unknown counters, an explicit truncation flag and a count of unparsable timestamps | Merged in PR #88; provider-node and other configuration writes; secret rotation and key distribution; retention and archival policy; not deployed |
| #5: OpenAI-compatible chat completions and models endpoints | `GET /v1/models` and `POST /v1/chat/completions` (streaming and non-streaming) on `internal/singlepilot`; tool-call correlation and argument compaction, byte-exact adapter goldens for non-streaming and SSE (`internal/openaichat/testdata`), all-or-unknown usage extraction, client error envelopes with mapped statuses, and cancellation that closes the upstream body. This branch adds the missing error event (ADR 0013): an interrupted generic or native-Chat stream ends with one identified `event: error` frame — `upstream_error`, `incomplete_upstream_stream` or `invalid_upstream_response`, fixed messages, no upstream body, status or header — and never a fabricated `[DONE]`. It also adds the route-boundary goldens (`internal/singlepilot/testdata/route-completion.{json,sse}`): the client body is byte-identical to the upstream body for non-streaming and SSE, upstream comments are not relayed, image/audio content parts and unknown top-level fields survive verbatim, a route-level client disconnect closes the upstream body exactly once with an incomplete `UNKNOWN` outcome and a cancelled upstream request context, and `internal/chatwire` now pins its SSE field strictness (only `data`, comments and `event: error`; `id:`, `retry:`, other named events, repeated or empty event names and unterminated frames invalidate the stream) | This branch adds the usage evidence of the same milestone (ADR 0014): the Chat lane reads `prompt_tokens_details.cached_tokens` and `completion_tokens_details.reasoning_tokens` as optional detail counters next to validated core counters, `dispatcher.ChatUsage` maps them to the durable `CachedInput`/`ReasoningOutput`, and every outcome records `usage_source` (`upstream` or `unknown`) so coverage is observable without zero-filling | No client-visible error event on the managed-Volce, converted and Responses-upstream lanes, which still abort the connection; no reference-backed decision on whether `id:`, `retry:` and named non-error events should be tolerated instead of invalidating the stream | Typed validated repositories for connections, provider nodes, aliases, combos and settings; `internal/import9r` reads a snapshot through a read-only foreign handle, refuses protected data directories without approval, maps legacy provider IDs, never copies credential material, is create-only and idempotent, supports dry run and reports conflicts, malformed rows, duplicates and skipped objects | Merged in PR #87; an operator-approved dry run against a real snapshot; connection models, usage history and service keys are deliberately not imported |

## Verification

- `gofmt`, `git diff --check`, `go vet ./...`, `go test -race ./...`.
- `CGO_ENABLED=0 go build ./...` on Linux/amd64; cross-builds for Linux/arm64
  and Darwin/arm64.
- Static gateway/Dashboard binaries pass the existing fleet digest/rollback,
  synthetic Chat and generic Chat TLS process smokes.
- `TestGenericResponsesStockExecutable` runs six successful JSON/SSE requests,
  checks native endpoint/body/auth/header binding against a local TLS fixture,
  holds the configured number of streams, rejects overload without dispatch,
  propagates cancellation and verifies exact durable intent and outcome counts.
  It additionally checks 429 and truncated JSON remain UNKNOWN, validated
  Responses usage survives conversion, reopened IDs cannot dispatch again, and
  restarting the stock gateway never replays stored attempts. At 1,024 held
  streams: 1,032 intents/finals, six EXECUTED, 1,026 UNKNOWN, no overload dispatch.
- `TestGenericResponsesUpstream`, failure and truncation tests exercise the
  native and converted Responses paths. An explicit stream body flag wins over
  conflicting Accept negotiation. Truncated streams never gain success terminals.
- Journal tests cover blocked/failed group sync, duplicate pending attempts,
  close/drain, retained archives, capacity, subprocess recovery and malformed
  segment chains. See [journal contract](../internal/attemptlog/README.md).
- Execution-fact tests cover all four classes, direct versus wrapped/contradictory
  refusal assertions, missing/torn finals, immutable bindings, cross-segment
  recovery, outcome capacity/sync failures and fail-closed cancellation paths.
  See the [dispatcher contract](../internal/dispatcher/README.md).
- [Microbenchmark commands and raw results](benchmarks/dispatch-journal.md)
  document the primitive's improvement and its limits, not overall G3 success.
- Routing tests cover deterministic priority order, inactive exclusion,
  ambiguous-snapshot rejection, combo expansion and bounds, and usage
  aggregation limits. End-to-end tests against a real journal cover a single
  attempt on the first eligible connection, fallback after a trusted refusal and
  after an unavailable credential, continuation after an unpreparable target,
  exhaustion without execution, and no fallback after a transport error, an HTTP
  429 or a cancelled mid-stream attempt, each with its own receipt and durable
  class. See the [routing contract](../internal/routing/README.md).
- Store tests cover empty-database and version-1 upgrade migrations, idempotent
  reruns, refusal of a newer database, an unknown step, a tampered checksum, a
  history gap and a failed migration that rolls back completely; pragmas, pool
  sizes, reader `query_only`, rollback, uncommitted-write isolation, concurrent
  writers with readers, two handles on one file, foreign keys, read-only and
  immutable opens, sealed-only connection secrets with a raw-file plaintext
  scan, secret-shaped JSON rejection, append-only `dispatch_records` and
  negative token counters. See the [store contract](../internal/store/README.md).
- [SQLite driver benchmark](benchmarks/sqlite-driver.md) records the
  modernc/mattn comparison, the CGO and cross-build verification and its
  limits. It is storage evidence, not gateway throughput.
- Repository tests cover create/read/update/delete for all five entities,
  `ErrExists`/`ErrNotFound`, rollback with the transaction, and validation
  refusals for identifiers, auth types, credential references, metadata,
  base URLs, alias protocols, combo targets and setting values.
- Admin API tests cover literal path matching without aliasing, connection
  CRUD, secret-free responses (raw ciphertext, key ID, algorithm and plaintext
  assertions), redaction of directly written metadata, credential references and
  base URLs, request-shape and
  body-limit refusals before the body is read, usage-summary aggregation with
  unknown counters, an oversized window and truncation, and a read-only store.
  Listener tests cover the authorization matrix: a service key is `403` on every
  admin route, a read key cannot mutate, only the write key can, an unknown
  bearer is `401`, an unmatched admin path is refused before the `404`, and an
  unmounted admin path stays `404`. A Linux process test
  starts the real binary with `-admin-store`, drives the endpoints over HTTP,
  restarts to prove persistence and asserts that a rejected configuration
  creates no database.
- Import tests cover a full synthetic snapshot: five connections, one node, one
  combo, two aliases and settings. They assert that no credential material
  reaches the target database, that the source digest is unchanged, that a
  second run is a no-op, that a dry run writes nothing, that an existing
  operator record is reported as a conflict and not overwritten, and that
  missing tables, incompatible columns, malformed rows, unsupported auth types
  and duplicate identifiers are reported instead of guessed. Protected data
  directories are refused both explicitly and through `DATA_DIR`.

These are local working-tree checks, not evidence of a new remote CI run or
deployment. No live supplier, production data or inference service is required
by these tests.

## Remaining node and fleet work

- Account/billing settlement and expanded usage normalization; durable attempt
  outcomes do not prove invoice, quota or cross-node exactly-once accounting.
- #8-#12: complete runnable Phase 1 provider bindings and supported native scope.
- #13: operator publication of combos/priorities, cross-flight combos, and
  quota/health-aware scheduling. Request-scoped fallback and fill-first account
  priority are implemented for the generic/native/xAI-OAuth Chat routes only;
  no wired provider currently supplies a trusted pre-execution refusal proof.
- #14/#15: storage ADR, schema, migrations, repositories and the read-only
  import were merged in PR #87. An operator-approved dry run against a real
  9router snapshot, connection-model import, usage history and service keys
  remain open.
- #16: the minimal admin API is implemented locally as an opt-in, loopback-only
  listener surface and is not deployed. Provider-node and other configuration
  writes, secret rotation, key distribution and retention policy remain open.
- #5/#6 usage: cached and reasoning detail counters now reach the durable
  outcome, and every attempt records whether validated usage exists
  (`usage_source` `upstream` or `unknown`), which closes the "quality/coverage
  is recorded" half of the #6 criterion. This branch adds ADR 0015: a generic
  Chat stream may confirm usage from its last content frame, which is what the
  managed-Volce Chat lane this node serves actually reports — before it, every
  streaming request on that lane was recorded as `unknown` while the
  client-visible stream carried counters. The native and OpenCode Go lanes keep
  the reference rule. This branch adds ADR 0016: an upstream that speaks
  Anthropic Messages now records its `input_tokens`/`output_tokens` pair and its
  cache counters instead of `unknown`, with no synthesized total — the node's
  models are configured `auto`, so a `/v1/messages` client gets a native
  Messages upstream that previously recorded nothing. Converted-to-Chat
  streaming still observes only its terminal frame and stays open.
- #5: an interrupted Chat stream on the generic and native-Chat lanes now ends
  with one identified error event and never a fabricated terminal frame
  (ADR 0013, this branch), and the route boundary is pinned by goldens for
  byte-identical JSON and SSE delivery, comment handling, image/audio and
  unknown-field preservation, route-level disconnect with a closed upstream
  body, and `internal/chatwire` SSE field strictness. The managed-Volce,
  converted and Responses-upstream lanes still abort the connection, and the
  Chat-lane usage details and the SSE field-tolerance decision listed in the
  table remain open.
- #17: observability and operations were merged in PR #89: a dependency-free
  Prometheus exposition on an opt-in loopback metrics listener (`-metrics-addr`,
  optional `-pprof`), locally allocated request IDs with structured access and
  attempt logs, a liveness/readiness split where readiness follows the published
  provider configuration and a drain that gates new work without truncating
  in-flight responses. Not deployed.
- #2: service API-key authentication for ingress was merged in PR #91: an
  opt-in key set from `GO_ROUTER_INGRESS_KEYS` / `GO_ROUTER_INGRESS_KEYS_FILE`,
  digest-only constant-time comparison, refusals inside instrumentation so no
  dispatch intent is recorded, probes exempt, and a warning when an
  unauthenticated listener is not loopback. The M1.1 identifier criterion was
  merged in PR #92: `request_id` in every gateway error envelope, including
  mid-stream failure frames, while an uninstrumented handler stays
  byte-identical (ADR 0009). This branch adds the last M1.1 scope item and the
  missing socket bounds (ADR 0010): one opt-in token bucket per inference
  listener after authentication, probes exempt, `429` with `Retry-After` and an
  identified envelope that never reaches handler state, plus `ReadTimeout`,
  `IdleTimeout` and `MaxHeaderBytes` on the default inference listener without a
  `WriteTimeout` that would truncate a committed stream. This branch adds the
  configuration surface of the same milestone (ADR 0011): an allowlisted
  `GO_ROUTER_<FLAG>` override that never touches action flags or routing inputs,
  a redacted `-print-config` export that opens nothing and reports secret
  presence only, and a capability inventory in the management status. This
  branch adds the last scope item (ADR 0012): a `-config-file` YAML startup
  configuration file of flag names and scalar values, with precedence command
  line > environment > file > default, the same allowlist as the environment,
  no secrets, strict parsing with value-free diagnostics, and
  `gopkg.in/yaml.v3` as the only new direct dependency. Not deployed.
  All four M1.1 acceptance criteria are met on `main`; per-model or per-route
  authorization and per-caller rate fairness were never part of the issue's
  scope or criteria and are tracked as later work, not as a #2 gap.
- #18: packaging and the security review were merged in PR #90: a distroless non-root image with a read-only root filesystem and an
  unprivileged container smoke, a hardened systemd example, an outbound
  destination policy for operator-supplied upstreams (`internal/netpolicy`,
  ADR 0007) with configuration-time and dial-time enforcement, a working-tree
  and full-history credential guard, and a signed-off checklist in
  `docs/security/SECURITY-CHECKLIST.md`. Ingress authentication (#2) remains
  open; image signing, SBOM and the release pipeline are M5 work.
- #7/#24/#25/#26: formal performance, full parity, soak and staged cutover/rollback.
- Fleet pilot: authenticated cross-host identity, controller publication,
  partial apply/reconciliation, ingress drain and usage/quota aggregation.

The minimal Dashboard remains eligible for parallel fleet-pilot work under the
roadmap. Its development is not proof that the node acceptance gaps are closed.
