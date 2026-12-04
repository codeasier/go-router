# ADR 0005: admin API authentication, scope and secret posture

- Status: Accepted
- Date: 2026-12-04

## Context

M3.3 ([#16](https://github.com/codeasier/go-router/issues/16)) adds an
authenticated admin API for status, providers, connections and usage summaries
on top of the M3.1/M3.2 store. Two decisions were open in
[GOALS](../GOALS.md) ("Admin API authentication and exposure model") and
[ARCHITECTURE](../ARCHITECTURE.md) ("Admin API surface and authentication").

What already exists:

- The loopback management listener authenticates with two bearer tokens, a read
  key and a write key, and stores only their SHA-256 hashes
  ([ADR 0003](0003-fleet-control-plane.md)).
- [ADR 0003](0003-fleet-control-plane.md) also fixes the boundary: "Inference
  keys do not grant management access. The management API never returns
  provider tokens, and ordinary configuration payloads contain only connection
  IDs and credential references."
- Ingress authentication does not exist yet (M1.1, #2/#17/#18), so there is no
  service-key registry in code or schema. `service keys` today are only a
  concept in the roadmap and the 9router `apiKeys` table, which M3.2
  deliberately does not import.
- Connection secrets in the store are sealed triples or opaque credential
  references; key distribution and rotation are out of scope.

## Decision

1. **Three principal classes on the management listener.** The read key reads.
   The write key reads and mutates. A service key
   (`GO_ROUTER_MANAGEMENT_SERVICE_KEYS`, optional, comma separated) is
   *recognized* and holds **no** management capability: every admin route
   answers it with `403`, reads included. An unknown or malformed bearer is
   `401`. Only hashes are captured and every comparison runs for every
   candidate.
2. **The admin API is opt-in and loopback-only.** It is mounted only with
   `-admin-store` on `-admin-addr`. Without that flag no route, no database and
   no default behavior changes.
3. **The mutation surface is connections only.** Provider nodes, aliases,
   combos and settings stay read-only or absent in this issue; usage summaries
   are telemetry and are never writable.
4. **No secret material crosses the API in either direction.** A connection
   document has no field for a credential, so an unknown-field decode refuses
   `secret`, `api_key`, `token` and similar attempts. Responses carry the opaque
   `credential_ref` and a `sealed_secret_present` flag only — never the sealed
   algorithm, key ID or ciphertext, and never a decrypted value. Because a row
   can also arrive from an import or a direct edit, the read path re-validates
   what it echoes: metadata must still be secret-free, a credential reference
   must still look like a reference, and a provider base URL must still have no
   embedded credentials. Anything that fails is reported as redacted.
5. **Usage summaries keep the store's evidence semantics.** A counter missing
   from any contributing event, or a sum that would overflow, makes that
   counter unknown (`null`) instead of a lower bound. The window is bounded
   (31 days), the group count is capped (1,000) and the scan is capped
   (200,000 rows), with an explicit `truncated` flag and a count of unparsable
   timestamps. Nothing computes cost, quota, settlement or price.
6. **Errors are fixed text.** Repository, driver and validation details never
   reach a response, and no response echoes an identifier or a key.
   Authorization is decided before the method, and the method before any body
   is read. An unmatched admin path is refused for an unknown bearer and for a
   capability-less principal before the `404` is answered, so the admin surface
   cannot be enumerated without a key.

## Consequences

- "A service key cannot mutate configuration" is an explicit, testable rule
  rather than a side effect of unknown-token rejection. Listing service keys
  costs one extra optional environment variable and one comparison per key per
  request, bounded at 64 keys.
- Operators can mount the admin API read-only by omitting the write key: every
  mutation then answers `403`.
- The gateway binary links the SQLite driver because the admin API needs it.
  ADR 0004 already accepted that cost; behavior with default flags is
  unchanged.
- Provider-node and other configuration writes, secret rotation and key
  distribution remain open work, and no issue is closed by this decision.
- The list endpoints return every row: the configuration plane is
  operator-sized, and a fleet-facing API would need a cursor and a page bound.
- The usage summary is an ordered scan of `usage_events` until a writer
  normalizes `occurred_at`; the row cap is what bounds one operator request in
  the meantime.

## Alternatives considered

- **Reject every non-management bearer with `401` and skip the service-key
  class.** Simpler and needs no new configuration, but the acceptance criterion
  would rest on unknown-token rejection. A later change that accepts "any known
  key" on the management listener could silently grant a service key access,
  and nothing would fail.
- **Accept a plaintext credential over the API and seal it server-side.**
  Rejected: it puts plaintext on the wire and requires key distribution, which
  M3.1/M3.2 explicitly left out of scope.
- **Mount the admin API on the inference listener.** Rejected: ADR 0003 keeps
  management and inference on separate listeners, and the existing test suite
  asserts the inference listener never serves a management path.
