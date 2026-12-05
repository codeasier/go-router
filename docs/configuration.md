# Configuration

A node is configured by command-line flags, by an allowlisted set of
environment overrides, and — for the provider and model catalog — by the managed
configuration artifact published through the management API. Secrets are never
flags and never appear in any export.

## Precedence

```
command-line flag  >  GO_ROUTER_<FLAG> environment override  >  flag default
```

An explicit flag always wins. An override applies only to a flag the command
line did not set, and only to the flags listed below. An unparsable value stops
the node before it binds anything, with a diagnostic that names the variable
and never echoes its value:

```
{"level":"ERROR","msg":"invalid environment configuration override","err":"invalid GO_ROUTER_INGRESS_RATE_LIMIT"}
```

## Overridable flags

`GO_ROUTER_<FLAG>` is the flag name upper-cased with `-` replaced by `_`, for
example `GO_ROUTER_INGRESS_RATE_LIMIT` for `-ingress-rate-limit`.

| Area | Flags |
|---|---|
| Listeners | `addr`, `admin-addr`, `metrics-addr`, `pprof` |
| Node identity and configuration | `node-id`, `config`, `admin-store`, `management-config-write`, `managed-volce-chat` |
| Lifecycle and limits | `drain-timeout`, `chat-max-in-flight`, `ingress-rate-limit`, `ingress-rate-burst`, `allow-private-upstreams` |
| Generic Chat | `generic-chat-base-url`, `generic-chat-provider`, `generic-chat-models`, `generic-chat-protocol`, `generic-chat-journal` |
| Native providers | `volce-chat-models`, `xai-chat-models`, `xai-responses`, `xiaomi-chat-models`, `xiaomi-chat-region`, `opencode-go-chat-models`, `opencode-go-chat-connection`, `codex-journal`, `codex-oauth-dir`, `synthetic-journal` |
| Embeddings | `embeddings-base-url`, `embeddings-connection`, `embeddings-journal`, `embeddings-model`, `embeddings-provider`, `embeddings-upstream-model` |

Deliberately **not** overridable:

- **Action flags** — `-version`, `-print-config`, `-codex-login`,
  `-init-synthetic-journal`, `-init-generic-chat-journal`,
  `-init-provider-journal`. An environment variable must never start, replace
  or suppress a one-shot operation.
- **Routing inputs** — `-chat-model-alias`. An unrelated `GO_ROUTER_*` variable
  must never decide which model a request reaches.
- **Variables with their own contract** — every secret
  (`GO_ROUTER_INGRESS_KEYS`, `GO_ROUTER_INGRESS_KEYS_FILE`,
  `GO_ROUTER_MANAGEMENT_KEY`, `GO_ROUTER_MANAGEMENT_WRITE_KEY`,
  `GO_ROUTER_MANAGEMENT_SERVICE_KEYS`, `GO_ROUTER_VOLCE_CHAT_KEY`,
  `GO_ROUTER_XAI_CHAT_KEY`, `GO_ROUTER_XIAOMI_CHAT_KEY`,
  `GO_ROUTER_OPENCODE_GO_CHAT_KEY`, `GO_ROUTER_GENERIC_CHAT_KEY`), the outbound
  header snapshot (`GO_ROUTER_GENERIC_CHAT_HEADERS_JSON`) and the strict proxy
  URL (`GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL`) keep their existing meaning.

## Redacted export

```sh
go-router -addr 127.0.0.1:20128 -node-id node-a -config /etc/go-router/node.json \
  -ingress-rate-limit 20 -print-config
```

The node prints one JSON document and exits before it opens a listener, a
journal, a database or an upstream:

```json
{
  "version": "dev",
  "commit": "5264880",
  "built": "2026-12-05T05:24:15Z",
  "node_id": "node-a",
  "capabilities": ["lifecycle:drain", "lifecycle:readiness", "limits:request-rate", "listener:inference", "observability:access-log", "observability:request-ids"],
  "flags": {"addr": "127.0.0.1:20128", "ingress-rate-limit": "20", "node-id": "node-a"},
  "environment_overrides": [],
  "secrets": [{"name": "GO_ROUTER_INGRESS_KEYS", "set": false}, {"name": "GO_ROUTER_MANAGEMENT_KEY", "set": true}],
  "config": {"path": "/etc/go-router/node.json", "revision": "r1", "digest": "…64 hex…"}
}
```

- `secrets` reports **presence only** — never a value, a length or a prefix.
- `config` is the applied managed artifact's path, revision and SHA-256 digest,
  loaded read-only. An unreadable artifact is an error rather than a partial
  export.
- `environment_overrides` lists the flags the environment actually changed, so a
  diff between two nodes shows what came from where.

The document is safe to paste into a ticket.

## Capability inventory

`GET /admin/v1/status` on the management listener reports
`capabilities`: a sorted, deduplicated list derived from the effective
configuration.

| Prefix | Meaning |
|---|---|
| `listener:*` | `inference`, `management`, `metrics` |
| `provider:*` | a configured provider route (`generic-chat`, `volce-chat`, `xai-chat`, `xiaomi-chat`, `opencode-go-chat`, `codex`, `synthetic-chat`, `embeddings`, `managed-volce`) |
| `protocol:*` | `chat`, `responses`, `messages` — only when a provider route exists |
| `admin:*` | `status`, `config-write`, `store` |
| `metrics:*` | `prometheus`, `pprof` |
| `security:*` | `ingress-auth` when ingress keys are configured |
| `limits:*` | `request-rate` when a rate limit is configured |
| `observability:*` | `request-ids`, `access-log` |
| `lifecycle:*` | `readiness`, `drain` |

An apply receipt from `PUT /admin/v1/config` stays exactly
`{node_id, ready, applied_revision, applied_digest}`: it is an operation
receipt, not an inventory.

## Not implemented yet

A **YAML configuration file** for node startup is accepted in direction but not
implemented; see [ADR 0011](adr/0011-configuration-surface.md). Until it lands,
configuration is flags plus the allowlisted environment overrides above.
