# SQLite persistence: driver, schema and migrations

Scope is M3.1 ([#14](https://github.com/codeasier/go-router/issues/14)) plus
the M3.2 ([#15](https://github.com/codeasier/go-router/issues/15)) repository
layer: the driver decision, the schema, a versioned migration framework and
typed, validated repositories. The read-only 9router import lives in
[import9r](../import9r/README.md) and the minimal admin API in
[adminapi](../adminapi/README.md) (M3.3). The store is reachable only through
the opt-in `-admin-store` flag on the loopback management listener: no
inference path reads or writes it, and without that flag no route, default or
deployed behavior changes.

## Driver

`modernc.org/sqlite` (pure Go, no CGO), selected in
[ADR 0004](../../docs/adr/0004-sqlite-driver.md). It keeps the single static
binary and the `CGO_ENABLED=0` cross-builds for Linux/amd64, Linux/arm64 and
Darwin/arm64 that every batch in this repository is gated on. `go.mod` must
keep the exact `modernc.org/libc` version that `modernc.org/sqlite` requires;
the upstream driver documents that coupling as fragile.

## Connection discipline

`Open` builds two pools on one file:

| Pool | Connections | Transaction mode | Guard |
| --- | --- | --- | --- |
| writer | exactly 1 | `_txlock=immediate`, WAL, `synchronous=FULL`, `foreign_keys=1` | `Write` also takes a process-wide mutex |
| reader | `MaxReaders` (default 4) | WAL snapshot reads | `query_only=1` |

`BusyTimeout` defaults to 5s. A second process may open the same file; the
busy timeout plus `BEGIN IMMEDIATE` serializes writers, and WAL keeps readers
unblocked. `Options.ReadOnly` opens with `mode=ro` and refuses every write;
`Options.Immutable` adds `immutable=1` and is only safe for a frozen snapshot
that no other process writes. New database files are created with mode `0600`;
the data directory must already exist.

## Migrations

`Migrate` applies every pending step inside one transaction, so a failure
leaves the previous version intact. Each applied step is recorded in
`schema_migrations` with a SHA-256 checksum over its statements, and
`PRAGMA user_version` mirrors the head version.

`Open` verifies before returning a handle and fails closed on:

- a database newer than this binary (`ErrSchemaTooNew`);
- an applied step this binary does not ship (`ErrUnknownMigration`);
- a recorded checksum that differs from the shipped statements
  (`ErrChecksumMismatch`);
- a non-contiguous history (`ErrMigrationGap`);
- a `user_version` that disagrees with `schema_migrations`
  (`ErrVersionMismatch`).

It never repairs, downgrades or rewrites a divergent database. An operator
must reconcile it explicitly.

Current head is version 2:

| Version | Name | Content |
| --- | --- | --- |
| 1 | configuration plane | `provider_nodes`, `connections`, `connection_models`, `aliases`, `combos`, `combo_targets`, `settings` |
| 2 | telemetry plane | `usage_events`, `dispatch_records` plus append-only triggers |

Version 2 exists as a separate step so the telemetry schema, which follows the
execution-facts contract from PR #86, can evolve without touching the
configuration plane that M3.2 and M3.3 will read.

## Schema rules

- `connections` never stores a plaintext credential. A connection carries an
  opaque `credential_ref` or a sealed triple (`secret_alg`, `secret_key_id`,
  `secret_ciphertext`); a CHECK constraint rejects a partially populated
  triple, and `auth_type <> 'none'` requires one of the two forms.
- `SealedSecret` is the only secret representation. `Seal` produces AES-256-GCM
  ciphertext bound to the algorithm and key ID, so a ciphertext cannot be
  replayed under another key identity. `Open` fails on a wrong key, a tampered
  ciphertext or a changed key ID; none of those degrade to plaintext.
- `metadata`, `provider_nodes.metadata` and `settings.value` are JSON columns.
  The schema only proves they are JSON; repositories must call
  `ValidateSecretFreeJSON` before writing, which rejects secret-shaped keys at
  any depth.
- `dispatch_records` mirrors durable attempt outcomes for querying. It is
  append-only: UPDATE and DELETE are refused by triggers. The
  [attempt journal](../attemptlog/README.md) remains the dispatch authority;
  these rows never authorize a replay.
- `usage_events` counters are nullable and non-negative. Missing counters stay
  unknown; nothing here computes cost, quota or settlement.
- `aliases.protocol` is limited to `''` or `'chat'` because only Chat aliases
  are honored by the current data plane. Widening it requires a migration.

## Repositories

`Store.Repos()` returns typed repositories for connections, provider nodes,
aliases, combos and settings. Reads take a `Queryer` (`*sql.DB` or `*sql.Tx`);
writes take a `*sql.Tx`, so a caller composes them inside `Store.Write`.

Every record is validated before it reaches SQL: identifiers are bounded and
restricted to a safe character set, metadata and settings values must be
secret-free JSON, a credential reference must look like a reference rather than
a literal key, provider node base URLs must be http/https without credentials,
aliases are limited to the `''`/`chat` protocols, and combos need at least one
unique target. `Create` returns `ErrExists` on a collision, `Update` and
`Delete` return `ErrNotFound`; `Equal` compares semantic content and ignores
timestamps, which is what makes an import idempotent.

`Repos.UsageSummary` aggregates `usage_events` for one window. A counter missing
from any contributing event, or a sum that would overflow int64, stays unknown
instead of becoming a lower bound. Timestamps are compared after parsing,
because RFC3339 text with mixed fractional precision does not sort
chronologically, so the read is an ordered scan of the table bounded by
`MaxUsageScannedRows` and by `MaxUsageGroups`; `Truncated` reports either limit,
and `Unparsable` counts rows whose `occurred_at` is not RFC3339. A writer that
normalizes `occurred_at` is what would let this become an indexed range read.

## Foreign databases

`OpenForeign` opens a database this package does not own, strictly read-only
(`mode=ro` plus `query_only`), with no schema verification. The importer uses
it so a source snapshot can never be written. A snapshot for import should be
produced with `VACUUM INTO`; a WAL database opened read-only needs its
`-shm`/`-wal` sidecars or `Immutable`.

## Not included

- Secret rotation, key distribution, retention or archival policy.
- Import of connection models, usage history or service keys.
- Any change to a deployed gateway: the admin API is opt-in and off by default.
