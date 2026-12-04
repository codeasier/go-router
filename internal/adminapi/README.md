# Minimal admin API

Scope is M3.3 ([#16](https://github.com/codeasier/go-router/issues/16)): an
authenticated, API-first admin surface over the [store](../store/README.md).
The decision record is [ADR 0005](../../docs/adr/0005-admin-api-auth.md).

This package owns HTTP handlers, request validation and response shapes. It
does **not** own authentication: the loopback management listener in
[`internal/server`](../server) matches the literal path, classifies the bearer
token and only then calls a handler. Every handler here therefore assumes the
request was already authorized.

## Endpoints

| Method | Path | Capability | Response |
| --- | --- | --- | --- |
| `GET` | `/admin/v1/providers` | read | `{"providers":[{id,kind,name,base_url,metadata,created_at,updated_at}]}` |
| `GET` | `/admin/v1/connections` | read | `{"connections":[…]}` |
| `POST` | `/admin/v1/connections` | write | `201` with the created connection |
| `GET` | `/admin/v1/connections/{id}` | read | one connection |
| `PUT` | `/admin/v1/connections/{id}` | write | the replaced connection |
| `DELETE` | `/admin/v1/connections/{id}` | write | `204` |
| `GET` | `/admin/v1/usage/summary` | read | one aggregated usage window |

`{id}` is exactly one percent-encoded path segment. An identifier containing
`/` must be sent encoded (`tenant%2Fc1`); an empty, dotted, multi-segment or
control-character remainder is not a route. Path matching never cleans,
redirects or aliases a path.

## Request rules

- Bodies must be exactly one `application/json` media type with no content
  encoding and at most 1 MiB, which covers the largest document the repository
  accepts (64 KiB of metadata plus 1,024 models). Header violations are refused
  before the body is read.
- Decoding rejects unknown fields and trailing content. A connection document
  has no field for a credential, so `secret`, `api_key`, `token` and similar
  attempts are `400`.
- `metadata` must be a secret-free JSON object; `credential_ref` must look like
  a reference, not a literal key; `node_id` must name an existing provider node.
- `PUT` is a full replacement: an omitted field takes its zero value. A sealed
  secret already stored for the connection is preserved, because no document
  can carry secret material.
- Query parameters outside the documented set, and any parameter sent twice,
  are `400`.

## Secret posture

- A response never contains a sealed algorithm, key ID or ciphertext, and never
  a decrypted credential. It reports `credential_ref` and
  `sealed_secret_present`.
- Metadata is re-validated with `store.ValidateSecretFreeJSON` before it is
  echoed. A row written outside the repositories (an import, a direct edit) that
  fails the check is reported as `metadata: null` with `metadata_redacted: true`.
- A stored `credential_ref` is re-validated with `store.ValidateCredentialRef`
  and a stored provider `base_url` is re-checked for an http/https scheme, a host
  and no embedded credentials. Either one that fails is reported as an empty
  value with `credential_ref_redacted` / `base_url_redacted`, so a literal key or
  a userinfo credential pasted into the database is never echoed.
- No handler calls `OpenSecret` or `SealedSecret.Open`.

## Usage summary

`GET /admin/v1/usage/summary?since=&until=&group_by=` aggregates
`usage_events`. `since` is required, `until` defaults to now, and `group_by` is
`connection` (default), `provider` or `model`. The window may not exceed 31
days, at most `store.MaxUsageGroups` (1,000) groups are returned and at most
`store.MaxUsageScannedRows` (200,000) rows are read. `truncated: true` means the
result is incomplete — more groups exist, or the scan limit was reached before
the window was covered — so narrow the window or the data set.
`unparsable_timestamps` counts rows whose `occurred_at` is not RFC3339; they are
skipped and reported instead of failing the whole summary.

A counter missing from any contributing event, or a sum that would overflow
int64, is reported as `null` and listed in `unknown_counters`: unknown is never
a lower bound. Nothing here computes cost, quota, settlement or price.
Timestamps are compared after parsing, because RFC3339 text with mixed
fractional precision does not sort chronologically.

## List endpoints

`GET /admin/v1/providers` and `GET /admin/v1/connections` return every row.
The configuration plane is operator-sized, so there is no pagination yet; a
fleet-facing API would need a cursor and an explicit page bound.

## Errors

Responses are fixed text and never echo an identifier, a key, a driver message
or a validation detail.

| Condition | Status |
| --- | --- |
| Invalid record, document, identifier or query | `400 invalid request` / `invalid query` |
| Primary-key collision | `409 conflict` |
| Unknown connection | `404 not found` |
| Read-only or closed store, interrupted request | `503` |
| Anything else | `500 internal server error` |

## Not included

- Authentication, capability checks and method checks (owned by
  `internal/server`).
- Provider node, alias, combo and setting writes.
- Secret creation, rotation or key distribution; the API can only reference an
  existing sealed secret.
- Retention, archival, cost, quota or settlement.
- Any dashboard.
