# Node management API: synthetic and VolceAPI pilots

`go-router` can run a separate, authenticated HTTP management listener on a
numeric loopback address. `GET /admin/v1/status` is available with `-admin-addr`,
`-node-id`, and `GO_ROUTER_MANAGEMENT_KEY`. To opt in to writes on Linux, also
pass `-management-config-write` and `-config` and set a distinct
`GO_ROUTER_MANAGEMENT_WRITE_KEY`. Both management keys must be 32–256 characters
in the bearer-token alphabet. The write key can also read status. Inference
requests and management requests go to different listeners. Select either
`-synthetic-journal` or the managed VolceAPI mode below.

`GO_ROUTER_MANAGEMENT_SERVICE_KEYS` is an optional comma-separated list of
service keys. A service key authenticates but holds no management capability:
every admin route answers it with `403`, reads included. See
[ADR 0005](adr/0005-admin-api-auth.md).

Managed `-config` must name a valid initial snapshot at an absolute path in a
dedicated, process-owned private directory (use mode `0700`) on a local
filesystem. The node locks the directory while it owns the config. Keep it in
place and use the API to change it: opt-in nodes ignore `SIGHUP` reloads. Without
opt-in, file replacement plus `SIGHUP` remains the local workflow and the write
endpoints are absent.

## Endpoints

| Request | Bearer | Successful response |
| --- | --- | --- |
| `GET /admin/v1/status` | Read or write | `node_id`, `ready`, `applied_revision`, `applied_digest` from one active snapshot |
| `POST /admin/v1/config/validate` | Write | Candidate `revision` and `digest`; validates the schema and compiles the routes without contacting the upstream, changing the file or activating the routes |
| `PUT /admin/v1/config` | Write | The status of the applied snapshot, after persistence; requires `X-Go-Router-Expected-Revision` with the last known active revision |

Send the same complete configuration file as the raw `application/json` body
for validation and application, for example with `--data-binary @node.json`.
The body limit is 1 MiB. No upstream URLs or credentials belong in the artifact.
Its identity is the revision label and the lowercase SHA-256 of the exact bytes,
including leading and trailing whitespace. A digest is withheld if it would
echo a management key.

A matching expected revision lets the node persist a valid candidate by atomic
file replacement, then activate its catalog and routes together. In-flight
requests keep the snapshot they started with. Repeating the exact active
artifact is a no-op even if the expected revision has since changed. Other
requests with a stale expected revision or reused candidate label get `409`.
The node remembers up to 1,024 accepted labels per process, including the active
label; at that limit it rejects more changes with `409`. It retains the active
artifact on restart. Always assign unique labels across rollouts. Roll back by
sending the prior configuration under a **new** label, with the current applied
revision as the expectation.

Invalid input gets `400` and leaves the active snapshot intact. An invalid or
missing key gets `401`; using the read key on a write endpoint gets `403`.
Oversized bodies get `413`, and unsupported media types or encodings get `415`.
A persistence failure gets `503`. A failure before rename leaves the old snapshot
active; if directory sync fails after rename, the new snapshot may already be
serving. After `503` or a lost response, fetch status and retry the exact
artifact if appropriate. Status reports what is serving; a successful PUT
receipt also confirms persistence.

## Admin API over the store

`-admin-store <sqlite path>` mounts the minimal admin API of
[`internal/adminapi`](../internal/adminapi/README.md) on the same loopback
listener. It is off by default: without the flag no admin path exists and no
database is opened. The listener configuration is validated before the database
is opened, so a rejected configuration creates nothing. The store is migrated to
this binary's head version on start.

| Request | Bearer | Successful response |
| --- | --- | --- |
| `GET /admin/v1/providers` | Read or write | Provider nodes from the store |
| `GET /admin/v1/connections` | Read or write | Connections, with secret material omitted |
| `GET /admin/v1/connections/{id}` | Read or write | One connection |
| `POST /admin/v1/connections` | Write | `201` with the created connection |
| `PUT /admin/v1/connections/{id}` | Write | The replaced connection; a full replacement that preserves a stored sealed secret |
| `DELETE /admin/v1/connections/{id}` | Write | `204` |
| `GET /admin/v1/usage/summary` | Read or write | One aggregated usage window; unknown counters are `null` |

A connection response carries the opaque `credential_ref` and a
`sealed_secret_present` flag only. No request field accepts a credential, and no
response returns sealed material or a decrypted value. Without
`GO_ROUTER_MANAGEMENT_WRITE_KEY` every mutation answers `403`, so the API can be
mounted read-only. `PUT` and `DELETE` of an unknown connection get `404`, a
duplicate `POST` gets `409`, and an invalid document or query gets `400` with
fixed text that never echoes an identifier or a key.

## Managed VolceAPI Chat

Start with `-managed-volce-chat`, a private initialized
`-generic-chat-journal`, and an operator-provisioned `GO_ROUTER_VOLCE_CHAT_KEY`.
The node resolves the local credential reference `local-volceapi` to that key.
The configuration API selects models for this one binding and the native adapter
uses its fixed HTTPS destination. It does not register arbitrary destinations or
accept bearer values. Use canonical model IDs; `transport: "volce-chat"` selects
the VolceAPI adapter, and each model's `protocol` selects the upstream endpoint.
The startup option `-chat-max-in-flight` sets the shared admission bound (default
16, range 1-16,384), retained across model snapshot updates. It is not a field in
the published configuration artifact.

```json
{"schema_version":1,"revision":"volce-001","providers":[{"id":"volceapi","transport":"volce-chat","credential_ref":"local-volceapi","models":[{"id":"glm-5.3-flash"}]}]}
```

An initial snapshot with `"providers": []` keeps `/v1/models` empty and rejects
inference without dispatch. Apply a configuration and call
`POST /v1/chat/completions` on the inference listener with model
`volceapi/glm-5.3-flash`. A ready node has configured routes; a successful live
request verifies the bound account and model are usable.

### Per-model options

The model object accepts optional fields. For example, the following entry
assumes the account serves `example-response-model` over Responses:

```json
{
  "id": "example-response-model",
  "protocol": "responses",
  "thinking": "high",
  "context_window": 65536,
  "max_output_tokens": 8192,
  "drop_summary": true
}
```

| Field | Behavior |
| --- | --- |
| `protocol` | `auto` (also the default if omitted) follows the client's endpoint. `chat`, `responses`, and `messages` pin the *upstream* protocol; go-router translates when the client calls a different endpoint. |
| `thinking` | A valid model override takes precedence over the client's setting, using the pinned 9router model capabilities and outbound shape. Omit or set `auto` to use normal client-intent handling. Other configuration values: `none`, `low`, `medium`, `high`, `xhigh`, `max`. The reference's model rules determine which overrides take effect. |
| `context_window` and `max_output_tokens` | Token capacities to advertise via `/v1/models`, not tokenization, truncation or request rewriting. Zero or omission leaves the value unreported. |
| `drop_summary` | Applies whenever the selected *upstream* protocol is Responses, including `auto` and converted requests. Removes outbound `reasoning.summary` while preserving Responses history items and returned events. |

The node publishes the upstream protocol setting and configured token capacities
in `/v1/models`. Clients use the body for their own endpoint (`/v1/chat/completions`,
`/v1/responses`, or `/v1/messages`). Managed VolceAPI uses native Go request,
JSON response and SSE converters compared against the pinned 9router. One incoming
request selects one upstream endpoint and makes at most one attempt. An upstream
request rejection is reported without guessing a different protocol. Choose the
model's upstream protocol and thinking settings in the artifact; validation and
publication do not contact VolceAPI. In-flight requests keep their snapshot.

This includes the pinned reference's non-streaming quirk: a Messages upstream
returns Chat Completions JSON to a Responses client; the streamed case emits
Responses events. See [reference and verification](../internal/volcebridge/README.md).

See the [two-instance operations pilot](roadmap/fleet-pilot.md) for fleet scope.
Cross-host authentication, controller and Dashboard publication, and more general
provider connection management are separate milestones.
