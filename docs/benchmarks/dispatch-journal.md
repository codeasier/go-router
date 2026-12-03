# Dispatch journal group-commit microbenchmark

Date: 2026-12-04 (UTC+08:00). Working changes based on `main@7d7d920`.

This measures the durable intent primitive, not gateway HTTP throughput or G3
acceptance. No 9router baseline, upstream, TLS, routing, cancellation, request
latency distribution, memory soak or eight-GiB cgroup limit is part of this run.
Every successful operation still waits for a real file sync on ext4.

## Environment and command

- Linux/amd64, Intel Core i7-12700, Go 1.26.2.
- CPU affinity `0,2,4,6`; `GOMAXPROCS=4`.
- Private temporary directories on the host's ext4 filesystem, not tmpfs.
- 64 parallel benchmark callers (`SetParallelism(16)` with four Go processors).
- Synthetic intent metadata and a digest; no credentials or request bodies.
- Three one-second samples per case, run after the regression/build/smoke work.

```sh
GOMAXPROCS=4 taskset -c 0,2,4,6 go test ./internal/attemptlog \
  -run '^$' -bench '^BenchmarkRecordIntent$' -benchtime=1s -count=3
```

`single-sync` uses `BatchSize: 1`; `default` uses up to 64 records and a 1 ms
collection window with 32 MiB segments. `segments-32KiB` uses the default batch
policy but forces frequent seals and directory/file syncs. All cases use the
same implementation and durable filesystem; no sync operation is stubbed.

## Raw results

```text
goos: linux
goarch: amd64
pkg: github.com/codeasier/go-router/internal/attemptlog
cpu: 12th Gen Intel(R) Core(TM) i7-12700
BenchmarkRecordIntent/single-sync-4          252   4266109 ns/op   1775 B/op   8 allocs/op
BenchmarkRecordIntent/single-sync-4          279   4252555 ns/op   1778 B/op   8 allocs/op
BenchmarkRecordIntent/single-sync-4          282   4286387 ns/op   1715 B/op   8 allocs/op
BenchmarkRecordIntent/default-4           16700     71246 ns/op   2256 B/op   8 allocs/op
BenchmarkRecordIntent/default-4           16633     70614 ns/op   2257 B/op   8 allocs/op
BenchmarkRecordIntent/default-4           16831     71524 ns/op   2254 B/op   8 allocs/op
BenchmarkRecordIntent/segments-32KiB-4      5188    224979 ns/op   2218 B/op   8 allocs/op
BenchmarkRecordIntent/segments-32KiB-4      5166    224385 ns/op   2222 B/op   8 allocs/op
BenchmarkRecordIntent/segments-32KiB-4      5022    224367 ns/op   2224 B/op   8 allocs/op
PASS
```

The amortized primitive rate is approximately 233-235 durable intents/s with
single sync versus 14.0-14.2k with default batching under 64 callers. This is
not per-request latency: an individual caller waits for collection and its
group's sync. Frequent 32 KiB segment rotation lowers the primitive rate to
about 4.45k/s. Larger default segments reduce that topology-change frequency.

## Correctness and remaining acceptance

Race tests separately block sync and prove no successful receipt escapes;
injected sync failure rejects the group and later intents. Other tests cover
pending duplicate IDs, close/drain, capacity, segment-chain corruption, owner
exclusion and subprocess recovery without replay. A receipt authorizes only its
own dispatch, not a retry or an assumption of successful provider execution.

The stock executable separately passed an isolated 1,024-held-stream test:

```sh
GO_ROUTER_ACCEPTANCE_CONCURRENCY=1024 go test ./cmd/go-router \
  -run '^TestGenericResponsesStockExecutable$' -count=1 -timeout=90s -v
```

That fixture uses actual loopback HTTPS, six initial JSON/SSE protocol requests,
1,024 concurrent native Responses streams, one rejected over-capacity request,
caller cancellation and exact intent/dispatch counts. All 1,024 admitted streams
start; the extra request records no intent and makes no upstream call. CI uses
32 streams by default; the larger mode is explicit. This does not measure G3's
no-TLS p99/TTFB targets or the 10,000-stream memory target.

Issue #7 still needs a complete, reproducible gateway-versus-9router report
under the stated G3 conditions. Issue #25 still needs long-run evidence. The
journal's retained index and finite disk quota also need capacity planning and
an explicit archival policy before high-volume multi-day operation.
