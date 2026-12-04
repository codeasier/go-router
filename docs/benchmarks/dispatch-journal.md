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

## Default disk budget for the seven-day soak (#25)

Planning arithmetic at [`531e33c`](https://github.com/codeasier/go-router/tree/531e33cda8dece9801a24e0e94b1c615437400a4);
not a writer measurement or soak result. Each v1 line is compact record JSON
plus 66 bytes for the hex checksum, tab and newline. The examples below
replicate that encoding using fixed synthetic metadata and a 13-digit
`unix_milli`. Go 1.26.2 and the original writer were not run for this sizing.

The default raw journal file ceiling is `128 × 32 MiB = 4 GiB`. The writer
reserves the 30-byte header and a 43-byte seal in each segment, including the
last active segment at admission. At most `33,554,359` bytes per segment
(`4,294,957,952` bytes across all 128) can therefore hold intent lines before
tail loss from a line not fitting. For uniform line length `L`, a fresh empty
journal holds at most `N = 128 × floor(33,554,359 / L)` lines with all segments
available. The displayed time is `N / (committed intents/s)`, not request
throughput. Preexisting receipts, environment or workload differences, and
mixed line lengths change the usable budget.

| Synthetic line shape | Bytes/line | Uniform receipts (ideal quota) | Days at 25 intents/s | 7-day equivalent intents/s |
| --- | ---: | ---: | ---: | ---: |
| Existing short test fixture | 375 | 11,453,184 | 5.302 | 18.94 |
| Embeddings-like 32-character request and attempt IDs | 442 | 9,716,992 | 4.499 | 16.07 |
| Same ID widths, widest possible digest numerals | 456 | 9,418,752 | 4.361 | 15.57 |
| All six eligible IDs at 128 characters, widest digest | 1,108 | 3,876,224 | 1.795 | 6.41 |

The first row uses the existing `fixture("attempt-1")`. For the second,
use 32-character lowercase hex IDs, `synthetic-provider`,
`synthetic/embed-v1`, `conn-7`, `embeddings`, and the SHA-256 digest of
`synthetic embeddings sample`. Both use `unix_milli = 1796342400000`.

The 456- and 1,108-byte scenarios are conservative *width* assumptions for
their stated ID lengths and timestamp size. The receipt and duration columns
are ideal uniform-fill calculations, not measured workload guarantees or
system limits. In a mixed stream use the measured committed-intent rate and
line-length distribution, with headroom for current occupancy and segment
tails; a request can produce a different number of journal intents. When the
quota is exhausted the writer refuses new intents; it does not delete old ones.

For [#25](https://github.com/codeasier/go-router/issues/25), an authorized soak
should record committed-intent rate and line sizes, retained receipt count and
remaining disk budget, plus process RSS/heap, goroutines and open descriptors
over time, including restart/recovery. The index retains one attempt ID and
location per committed receipt and is rebuilt by scanning the retained chain.
Disk bytes and benchmark `B/op` do not measure live index memory, RSS or
recovery latency. This arithmetic neither completes #25 nor selects a
retention or archival policy.

## Execution-facts follow-up

The M1.3 follow-up adds a second durable record per finalized attempt and reads
the original intent before appending that outcome. The raw results above are
historical **intent-only** measurements; they do not measure an intent/outcome
pair or justify a new gateway-throughput claim.

Outcomes consume the same finite disk quota, so the budget section above counts
intent lines only: a workload that finalizes every attempt needs capacity for
both records, and no reserved outcome space or archival policy exists yet. Line
sizes for outcome records were not measured for that table.

The strengthened stock test now includes two failure cases (429 and truncated
JSON), validates 1,032 intents and 1,032 outcomes at the 1,024-stream setting,
and restarts without replay. That remains a correctness test, not a new
performance benchmark.
