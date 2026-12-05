# 0011 — Configuration surface: environment overrides, redacted export, capability inventory

- Status: Accepted
- Date: 2026-12-05
- Deciders: go-router implementation agent
- Scope: M1.1 scope items "Config file (YAML) and environment overrides",
  "Secret references by file/env; redacted config export" and "stable node
  identity, capability inventory and applied configuration revision for the
  fleet pilot" (issue #2)

## Context

A node was configured entirely by command-line flags, plus a JSON managed
configuration artifact published through the management API, plus environment
variables for secrets. That left three M1.1 scope items unimplemented:

- **Environment overrides.** A systemd unit or a container had to edit
  `ExecStart` to change a limit, an address or a drain deadline.
- **Redacted config export.** Nothing printed the effective configuration, so
  an operator could not answer "what is this node actually running?" without
  reading the unit file, the process environment and the managed artifact.
- **Capability inventory.** The management status carried `node_id`, `ready`
  and the applied revision and digest, but not what the node can do, so a fleet
  controller could not compare two nodes.

## Decision

### 1. Environment overrides are an explicit allowlist

`GO_ROUTER_<FLAG>` (flag name upper-cased, `-` → `_`) may override a serving
flag that the command line did not set. The set is an allowlist in
`cmd/go-router/configexport.go`, and three exclusions are deliberate:

- **Action flags** (`-version`, `-print-config`, `-codex-login`, the three
  `-init-*-journal` operations) are never overridable: an environment variable
  must not start, replace or suppress a one-shot operation.
- **Routing inputs** stay command-line only. `-chat-model-alias` is the concrete
  case: an unrelated `GO_ROUTER_*` variable must never decide which model a
  request reaches. The repository's own tests assert exactly that, and a
  generic override made them fail.
- **Variables with their own contract** — every secret, the outbound header
  snapshot, the strict proxy URL — keep their existing meaning and are never
  reinterpreted as flag overrides.

An explicit flag always wins over the environment. An unparsable value stops
the node before anything is opened, and the diagnostic names the variable
without echoing its value.

### 2. `-print-config` exports the effective configuration, redacted

The flag prints one JSON document and exits before any listener, journal,
database or upstream is touched:

- build metadata, `node_id`, the capability inventory and every non-action flag
  with its effective value;
- `environment_overrides`, the flags the environment actually changed;
- `secrets`: for each known secret variable, only whether it is set — never a
  value, a length or a prefix;
- `config`: when `-config` is set, the applied artifact's path, revision and
  SHA-256 digest, loaded read-only. An unreadable artifact is an error, because
  an export of a node that cannot read its own configuration is misleading.

### 3. The capability inventory lives in the management status

`GET /admin/v1/status` gains `capabilities`: a sorted, deduplicated list derived
from the effective configuration (`listener:*`, `provider:*`, `protocol:*`,
`admin:*`, `metrics:*`, `security:*`, `limits:*`, `observability:*`,
`lifecycle:*`). Protocol capabilities appear only when a provider route exists;
a bare node advertises none. An apply receipt stays exactly the four fields it
has always been — `node_id`, `ready`, `applied_revision`, `applied_digest` —
because operator tooling compares it field for field.

### 4. A YAML configuration file is accepted in direction, not in this change

M1.1 names a YAML configuration file. Implementing it needs a parser dependency
(`gopkg.in/yaml.v3` is the obvious candidate against this repository's
deliberately small dependency set), a precedence rule between file, environment
and flags, and a decision on whether the file may express secrets by reference.
Those are reviewable decisions of their own, so this change records the
direction and leaves the file out. Until it lands, configuration is flags plus
the allowlisted environment overrides.

## Consequences

- An operator can change a limit, an address or a deadline from the unit's
  environment without touching `ExecStart`, and can prove what a node is
  running with one command that discloses no secret.
- A fleet controller can compare nodes by capability inventory and applied
  revision without reading their configuration.
- The inventory is derived from flags, so a new serving mode must be added to
  the derivation or it will be missing from the inventory; the tests cover the
  provider-gated and listener-gated cases.
- The allowlist must be extended deliberately when a new serving flag appears.
  That is the cost of not letting the environment change routing.
- Existing operator tooling that compares apply receipts keeps working, because
  the receipt shape is unchanged. A consumer that compares the **status**
  document field for field must tolerate the additive `capabilities` member:
  the in-repo fleet-digest and synthetic-Chat smokes were updated to assert the
  required fields and the presence of the inventory instead of comparing the
  whole document.

## Alternatives rejected

- **A generic override for every flag.** It made an unrelated
  `GO_ROUTER_CHAT_MODEL_ALIAS` configure routing and broke the repository's own
  tests; an allowlist keeps the environment from changing what a request
  reaches.
- **Redacting by masking values in place.** A masked value still leaks length
  and shape, and a mistake in the mask list discloses a secret. Presence-only
  reporting cannot.
- **Capabilities in the apply receipt.** It would break field-for-field
  comparisons in operator tooling for no gain: the status document is where an
  inventory belongs.
- **Adding the YAML file in this change.** It mixes a dependency decision and a
  precedence design into a change about overrides and observability of
  configuration.
