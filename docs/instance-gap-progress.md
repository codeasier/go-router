# Instance acceptance gap progress

This tracks the node-side batches from the issue/roadmap audit. The first batch
was merged through [PR #84](https://github.com/codeasier/go-router/pull/84)
at `531e33c`; the execution-facts follow-up is currently a local worktree.
It does not declare an issue, milestone or core v1 complete. The original
acceptance criteria in [GOALS](GOALS.md) and the [roadmap](ROADMAP.md) still apply.

| Acceptance item | Implemented and verified here | Still required |
| --- | --- | --- |
| #6: custom Chat/Responses upstream selection | `-generic-chat-protocol chat\|responses`; fixed connection destination and credentials, all three client protocols, JSON/SSE, no protocol fallback | Remaining #6 provider/protocol acceptance and reference evidence |
| #7: fixed 16-request admission ceiling | `-chat-max-in-flight 1..16384`, default 16; shared across routes and managed Volce generations; actual stock executable accepted 1,024 held streams and rejected the next request before dispatch | Full G3 no-TLS, same-host 9router comparison, p99, TTFB, RSS, shutdown and 10,000-stream targets |
| #4/#7: single-file journal capacity and serial sync bottleneck | Retained sealed segments, bounded group commit, full-chain replay fencing, synced per-intent authorization, corruption/failure rejection, close/drain | Finite-capacity archival policy; prolonged crash/load validation |
| #4: dispatcher and durable execution facts | Shared one-shot boundary across implemented handlers; immutable synced outcomes; four evidence classes; missing final recovers UNKNOWN; cancellation closes bodies; outcome failure fences new dispatch; AST bypass guard | Remote CI/merge evidence for this follow-up; billing/account settlement and extended usage coverage belong to later work |
| #13: combos, request-scoped fallback and account priority | Immutable routing snapshot with per-connection priority and eligibility, published combos over canonical models, one receipt and one outcome per attempt, continuation only after `NOT_SENT` or a trusted refusal, no continuation after `UNKNOWN`/`EXECUTED`/429/cancellation, no continuation after client bytes, observed usage aggregation | Operator publication of combos/priorities (connection management, #16/M3); cross-flight combos over unregistered OAuth handlers; quota/health-aware scheduling; live-provider fallback evidence |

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
- #14/#15: storage ADR, schema/migrations and complete read-only import.
- #16: general managed connections, credential references and usage summaries.
- #2/#17/#18: ingress authentication/config completion, observability, packaging
  and full security review.
- #7/#24/#25/#26: formal performance, full parity, soak and staged cutover/rollback.
- Fleet pilot: authenticated cross-host identity, controller publication,
  partial apply/reconciliation, ingress drain and usage/quota aggregation.

The minimal Dashboard remains eligible for parallel fleet-pilot work under the
roadmap. Its development is not proof that the node acceptance gaps are closed.
