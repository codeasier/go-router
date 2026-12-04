# SQLite driver benchmark (M3.1)

Evidence for [ADR 0004](../adr/0004-sqlite-driver.md). These are driver and
storage measurements on one host. They are not gateway throughput, not a G3
result and not a soak.

## Environment

| Item | Value |
| --- | --- |
| Node | linuxmint, Intel i7-12700, Linux 6.x |
| Go | 1.26.2 |
| C toolchain (comparison only) | gcc 13.3.0 |
| Drivers | `modernc.org/sqlite` v1.64.0, `mattn/go-sqlite3` v1.14.53 |
| Reported SQLite | 3.54.1 for both |
| Discipline | WAL, `synchronous=FULL`, `foreign_keys=1`, 5s busy timeout, `_txlock=immediate`, one writer connection, four readers |
| Table | `dispatch_records` as shipped by migration 2, with its `occurred_at` index |

## Commands

In-repo benchmarks, using the shipped `internal/store` package (modernc only):

```sh
go test ./internal/store/ -run '^$' -bench . -benchtime=2s -count=3
```

Driver comparison. The harness is a separate module so the CGO driver never
enters the go-router dependency graph:

```sh
cd docs/benchmarks/sqlite-harness
go mod tidy
CGO_ENABLED=1 go build -o /tmp/sqlite-harness .
/tmp/sqlite-harness -driver modernc -rows 1000 -repeat 3
/tmp/sqlite-harness -driver mattn   -rows 1000 -repeat 3
```

## In-repo results (`internal/store`, modernc)

| Benchmark | ns/op | Throughput | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| `AppendDispatchRecord` (one transaction per row) | 4,525,714 / 4,548,547 / 4,541,748 | ~220 rows/s | ~1,000 | 23 |
| `AppendDispatchRecordBatch100` | 23,392,567 / 7,374,680 / 6,776,866 | 4,275 / 13,560 / 14,756 rows/s | ~48,800 | ~1,435 |
| `ConcurrentReadWrite` (one writer, four readers) | 4,745,245 / 4,788,073 / 4,705,034 | ~211 writes/s | ~112,000-117,000 | ~3,200-3,350 |
| `ReadRecentRecords` (50 newest rows) | 30,099 / 30,828 / 29,718 | ~33k queries/s | 4,528 | 314 |

The first `AppendDispatchRecordBatch100` run is a cold-start outlier; the two
later runs agree with the harness.

## Driver comparison (harness, 1000 operations per run)

| Workload | Driver | Run 1 | Run 2 | Run 3 |
| --- | --- | ---: | ---: | ---: |
| single-row commits (rows/s) | modernc | 222.2 | 225.1 | 224.3 |
| single-row commits (rows/s) | mattn | 220.5 | 224.7 | 222.4 |
| 100 rows per transaction (rows/s) | modernc | 13,987 | 16,363 | 15,978 |
| 100 rows per transaction (rows/s) | mattn | 17,313 | 18,293 | 19,267 |
| writer with four readers (writes/s) | modernc | 221.0 | 220.8 | 220.0 |
| writer with four readers (writes/s) | mattn | 226.4 | 226.9 | 226.9 |
| reader queries during that run | modernc | 678,236 | 680,414 | 677,481 |
| reader queries during that run | mattn | 1,314,490 | 1,320,070 | 1,310,077 |
| newest 50 rows (queries/s) | modernc | 31,870 | 34,077 | 13,278 |
| newest 50 rows (queries/s) | mattn | 29,210 | 22,740 | 34,956 |

Reading the numbers:

- Single-row durable commits are fsync-bound. Both drivers land at about 220
  rows/s, so durability costs the same.
- Batched writes favor the CGO driver by roughly 15-20%.
- Under a concurrent writer the CGO driver serves about 1.9x more reader
  queries in the same window.
- The newest-50 query is noisy on both drivers; the spread overlaps.

## Build and linkage verification

Both probes were built from throwaway modules outside this repository.

| Check | `modernc.org/sqlite` | `mattn/go-sqlite3` |
| --- | --- | --- |
| `CGO_ENABLED=0` build | succeeds | succeeds, but compiles `static_mock.go` |
| `CGO_ENABLED=0` run | prints SQLite 3.54.1 | panics: "go-sqlite3 requires cgo to work. This is a stub" |
| Linkage | statically linked | dynamically linked against libc |
| `CGO_ENABLED=0` cross-build Linux/arm64 | succeeds | succeeds as a stub |
| `CGO_ENABLED=0` cross-build Darwin/arm64 | succeeds | succeeds as a stub |
| `CGO_ENABLED=1` cross-build Darwin/arm64 | not needed | fails: `clang: error: unsupported option '-arch' for target 'x86_64-pc-linux-gnu'` |
| `CGO_ENABLED=1` cross-build Linux/arm64 | not needed | fails in `gcc_arm64.S` |
| Trivial program size | 9,950,502 bytes | 7,195,056 bytes |

## Limits

- One host, one filesystem, no soak, no concurrent processes beyond the
  two-handle test in `internal/store`.
- The workload is small rows. It does not measure large blobs, long
  transactions, checkpoint behaviour or WAL growth.
- `synchronous=FULL` dominates single-row latency; a different durability
  setting would change both drivers together and is not evaluated here.
- Nothing here measures the gateway. Persistence is not on the inference path.
