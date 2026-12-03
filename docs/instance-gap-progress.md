# Instance acceptance gap progress

This change addresses the first node-side batch from the issue/roadmap audit.
It does not declare an issue, milestone or core v1 complete. The original
acceptance criteria in [GOALS](GOALS.md) and the [roadmap](ROADMAP.md) still apply.

| Acceptance item | Implemented and verified here | Still required |
| --- | --- | --- |
| #6: custom Chat/Responses upstream selection | `-generic-chat-protocol chat\|responses`; fixed connection destination and credentials, all three client protocols, JSON/SSE, no protocol fallback | Remaining #6 provider/protocol acceptance and reference evidence |
| #7: fixed 16-request admission ceiling | `-chat-max-in-flight 1..16384`, default 16; shared across routes and managed Volce generations; actual stock executable accepted 1,024 held streams and rejected the next request before dispatch | Full G3 no-TLS, same-host 9router comparison, p99, TTFB, RSS, shutdown and 10,000-stream targets |
| #4/#7: single-file journal capacity and serial sync bottleneck | Retained sealed segments, bounded group commit, full-chain replay fencing, synced per-intent authorization, corruption/failure rejection, close/drain | Full execution-result classes and settlement; finite-capacity archival policy; prolonged crash/load validation |

## Verification

- `gofmt`, `git diff --check`, `go vet ./...`, `go test -race ./...`.
- `CGO_ENABLED=0 go build ./...` on Linux/amd64; cross-builds for Linux/arm64
  and Darwin/arm64.
- Static gateway/Dashboard binaries pass the existing fleet digest/rollback,
  synthetic Chat and generic Chat TLS process smokes.
- `TestGenericResponsesStockExecutable` runs six successful JSON/SSE requests,
  checks native endpoint/body/auth/header binding against a local TLS fixture,
  holds the configured number of streams, rejects overload without dispatch,
  propagates cancellation and verifies exact durable intent counts.
- `TestGenericResponsesUpstream`, failure and truncation tests exercise the
  native and converted Responses paths. An explicit stream body flag wins over
  conflicting Accept negotiation. Truncated streams never gain success terminals.
- Journal tests cover blocked/failed group sync, duplicate pending attempts,
  close/drain, retained archives, capacity, subprocess recovery and malformed
  segment chains. See [journal contract](../internal/attemptlog/README.md).
- [Microbenchmark commands and raw results](benchmarks/dispatch-journal.md)
  document the primitive's improvement and its limits, not overall G3 success.

These are local working-tree checks, not evidence of a new remote CI run or
deployment. No live supplier, production data or inference service is required
by these tests.

## Remaining node and fleet work

- #4: durable execution outcomes, all four retry classes and settlement.
- #8-#12: complete runnable Phase 1 provider bindings and supported native scope.
- #13: combos, request-scoped fallback and account scheduling with execution facts.
- #14/#15: storage ADR, schema/migrations and complete read-only import.
- #16: general managed connections, credential references and usage summaries.
- #2/#17/#18: ingress authentication/config completion, observability, packaging
  and full security review.
- #7/#24/#25/#26: formal performance, full parity, soak and staged cutover/rollback.
- Fleet pilot: authenticated cross-host identity, controller publication,
  partial apply/reconciliation, ingress drain and usage/quota aggregation.

The minimal Dashboard remains eligible for parallel fleet-pilot work under the
roadmap. Its development is not proof that the node acceptance gaps are closed.
