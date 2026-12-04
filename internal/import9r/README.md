# Read-only 9router import (M3.2)

`import9r` copies configuration from a 9router SQLite snapshot into
go-router's [store](../store/README.md). It is read-only on the source,
create-only on the target and idempotent.

## Guarantees

- **Read-only source.** The snapshot is opened through `store.OpenForeign`
  (`mode=ro` plus `query_only`), and the importer issues only `SELECT`. With
  `VerifySourceUnchanged` the file is hashed before and after and a mismatch
  fails with `ErrSourceChanged`.
- **Protected data directories.** A source inside `Options.ProtectedDataDirs`,
  the `DATA_DIR` environment variable or `~/.9router/db` is refused with
  `ErrProtectedData` unless `AllowProtected` is set. Approval only permits
  reading; it never permits a write.
- **Create-only, never overwrite.** A record that already exists is compared
  semantically: identical content counts as `Unchanged`, different content is
  reported as a conflict and left untouched. Re-running the same snapshot
  therefore changes nothing.
- **No credential material.** `providerConnections.data` keys such as
  `apiKey`, `accessToken`, `refreshToken` and `idToken`, and
  `providerSpecificData` credentials and proxy URLs, are never copied. An
  imported connection receives the opaque reference
  `9router:providerConnections:<id>`, and its metadata is restricted to an
  allowlist that is validated with `store.ValidateSecretFreeJSON`.
- **Atomic target writes.** Every create happens in one transaction; a failure
  rolls the whole import back and reports `RolledBack`.

## Mapping

| 9router source | go-router target | Notes |
| --- | --- | --- |
| `providerNodes` | `provider_nodes` | `type` becomes `kind`; `data.baseUrl` becomes `base_url` and must be an http/https URL without credentials; `data.prefix` is kept in metadata |
| `providerConnections` | `connections` | `authType` maps `apikey`→`api_key`, `oauth`→`oauth`, `none`→`none`; anything else, such as `cookie`, is skipped and reported |
| `providerConnections.data` | `connections.metadata` | allowlist only: `defaultModel`, `displayName`, `scope`, `allowOverwrite`, plus `providerSpecificData.{prefix,nodeName,region,userRegion,aiRegion,protocol,chatRoute}` |
| `combos.models` | `combos` + `combo_targets` | JSON array of strings, order preserved, duplicates dropped and reported |
| `kv` scope `modelAliases` | `aliases` | value must be a JSON string; protocol stays unset because the data plane only honours Chat aliases today |
| `settings.data` | `settings` | one row per top-level key; secret-shaped keys, values carrying URL credentials and containers with secret-shaped keys are skipped and reported |

Provider IDs are mapped through the legacy table (`xiaomi-tokenplan-cn` →
`xiaomi-tokenplan`, extendable with `Options.LegacyProviderIDs`) and every
applied mapping is reported. A connection whose provider equals a provider node
ID links to it; a provider that only looks like a node, such as
`openai-compatible-…`, is counted in `UnresolvedNodeLinks` instead of being
guessed.

Combo targets and alias targets are 9router paths such as
`volceapi/volcengine/deepseek-v4.1-flash`. They are imported verbatim and
counted in `UnverifiedTargets`; routing validation rejects any target that is
not a go-router model, so an operator must map them before use.

## Not imported

The summary lists every skipped object with a reason. It always includes
`apiKeys` (out of scope, credential material), `usageHistory`,
`usageDaily`, `requestDetails`, `proxyPools`,
`codexResetCreditAttempts`, non-alias `kv` scopes, `combos.capabilities` and
the `providerConnections.data` credentials. Connection models are not imported
because 9router binds models through provider aliases in `kv`, which
go-router does not share.

## Usage

```go
summary, err := import9r.Import(ctx, import9r.Options{
    SourcePath:            "/path/to/snapshot.db",
    Target:                migratedStore,
    DryRun:                true,
    VerifySourceUnchanged: true,
})
```

`DryRun` performs the same reads and classification and writes nothing. Read
`Summary` for per-entity `Read`, `Created`, `Unchanged`, `Conflicts`,
`Skipped`, `Malformed` and `DuplicateIDs` counts, bounded details, table
statuses, legacy mappings, dropped-field accounting and the not-imported list.

A snapshot for import should be produced with `VACUUM INTO` so it is a single
file. `Options.Immutable` is only safe for a frozen copy that no other process
writes. Running against the live production `DATA_DIR` requires explicit
operator approval and has not been performed for this change.
