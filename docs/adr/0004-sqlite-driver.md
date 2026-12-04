# ADR 0004: pure-Go SQLite driver for persistence

- Status: Accepted
- Date: 2026-12-04

## Context

M3.1 ([#14](https://github.com/codeasier/go-router/issues/14)) needs a SQLite
driver for connections, provider nodes, aliases, combos, settings, usage and
dispatch records, so that M3.2 can import a 9router snapshot read-only and M3.3
can expose an admin API.

The repository has shipped with an empty dependency graph until now, and every
batch is gated on `CGO_ENABLED=0` builds for Linux/amd64, Linux/arm64 and
Darwin/arm64 plus a static single binary. [ARCHITECTURE](../ARCHITECTURE.md)
left the driver open: pure-Go `modernc.org/sqlite` for a static binary versus
CGO `mattn/go-sqlite3` for speed, to be decided with a concurrent read/write
benchmark.

Measured on 2026-12-04 on linuxmint (Intel i7-12700, Go 1.26.2, gcc 13.3),
both drivers reporting SQLite 3.54.1, under the intended discipline (WAL,
`synchronous=FULL`, 5s busy timeout, one writer connection, four readers).
Raw runs and commands are in
[docs/benchmarks/sqlite-driver.md](../benchmarks/sqlite-driver.md).

| Workload | `modernc.org/sqlite` v1.64.0 | `mattn/go-sqlite3` v1.14.53 |
| --- | --- | --- |
| Single-row durable commits | 222-225 rows/s | 220-225 rows/s |
| 100 rows per transaction | 14.0k-16.4k rows/s | 17.3k-19.3k rows/s |
| One writer plus four readers | ~220 writes/s, ~0.68M reader queries | ~227 writes/s, ~1.31M reader queries |
| `ORDER BY occurred_at DESC LIMIT 50` | 13.3k-34.1k queries/s | 22.7k-35.0k queries/s |

Both drivers are fsync-bound for single-row commits, so durability costs the
same. The CGO driver is roughly 15-20% faster on batched writes and serves
about 1.9x more reader queries in the same window.

The build constraint is not symmetric:

- `modernc.org/sqlite` builds and runs with `CGO_ENABLED=0`, produces a
  statically linked binary, and cross-builds for Linux/arm64 and Darwin/arm64
  without a C toolchain.
- `mattn/go-sqlite3` with `CGO_ENABLED=0` compiles `static_mock.go`, whose
  `Open` returns "go-sqlite3 requires cgo to work. This is a stub"; the program
  panics on first use. With `CGO_ENABLED=1` it links libc dynamically, and
  cross-compiling to Darwin/arm64 or Linux/arm64 from this host fails in the C
  toolchain.

A trivial program linking the driver measured 9,950,502 bytes with
`modernc.org/sqlite` and 7,195,056 bytes with `mattn/go-sqlite3`.

## Decision

Use `modernc.org/sqlite` v1.64.0 through `database/sql`, wrapped by
`internal/store` with one writer connection, a `query_only` reader pool, WAL,
`synchronous=FULL` and a 5s busy timeout.

## Consequences

Positive:

- The static single binary and the `CGO_ENABLED=0` cross-build gate stay
  intact; no C toolchain is required to build or release.
- No libc runtime dependency, so the container and systemd targets stay
  minimal.
- Durable single-row commits cost the same as with CGO, and this workload is
  not on the inference hot path.

Negative:

- Batched writes are roughly 15-20% slower and reader throughput under a
  concurrent writer is roughly half of the CGO driver. Revisit only if
  persistence becomes a measured bottleneck.
- A program linking the driver is about 2.8 MB larger.
- `modernc.org/sqlite` requires the exact `modernc.org/libc` version from its
  own `go.mod`; the pairing must be updated together.
- The module graph gains `modernc.org/libc`, `mathutil`, `memory`,
  `golang.org/x/sys`, `go-humanize`, `uuid`, `go-strftime`, `bigfft` and
  `go-isatty`. Licenses are recorded in [NOTICE](../../NOTICE).
- The transpiled C is large; `go test -race ./...` and cold builds are slower
  than before.

## Alternatives

- **`mattn/go-sqlite3`**: faster on batched writes and reads, but it cannot
  produce a working `CGO_ENABLED=0` binary and cannot be cross-compiled from a
  Linux host without per-target C toolchains. Rejected for v1.
- **No SQLite, keep files only**: the existing attempt journal already covers
  durable dispatch facts, but M3.2 needs to read a 9router snapshot and M3.3
  needs queryable connections and usage. Rejected.
- **Embedded key-value store**: adds a second persistence model and does not
  read 9router snapshots. Rejected.
