# 0012 — Startup configuration file

- Status: Accepted
- Date: 2026-12-05
- Deciders: go-router implementation agent
- Scope: M1.1 scope item "Config file (YAML) and environment overrides"
  (issue #2), following [ADR 0011](0011-configuration-surface.md)

## Context

ADR 0011 delivered environment overrides, a redacted export and a capability
inventory, and recorded the direction for a configuration file without
implementing it: it needed a parser dependency, a precedence rule and a
secret-reference decision of its own. Those three questions are answered here.

## Decision

### 1. One YAML document of flag names and scalar values

`-config-file` (or `GO_ROUTER_CONFIG_FILE`) names a single YAML document whose
keys are **flag names** and whose values are scalars:

```yaml
addr: 127.0.0.1:20128
node-id: node-a
metrics-addr: 127.0.0.1:20133
ingress-rate-limit: 20
ingress-rate-burst: 40
drain-timeout: 30s
pprof: false
```

Using flag names verbatim avoids a second vocabulary to learn and to keep in
sync. Scalars are rendered as the string a flag expects: a string stays a
string, a boolean becomes `true`/`false`, an integer its decimal form, a float
its shortest round-trip form. A duration must be written as a string (`30s`),
because that is what the flag parses.

### 2. Precedence: command line, then environment, then file, then default

```
command-line flag  >  GO_ROUTER_<FLAG>  >  configuration file  >  flag default
```

A key the command line set is skipped, so an operator can override one value
without editing the file. The environment is applied after the file, so a unit's
environment still wins over a checked-in file. The export reports both lists —
`configuration_file.flags` and `environment_overrides` — so a diff between two
nodes shows where each value came from.

### 3. The file may only set what the environment may set, and never itself

The allowlist is the same one ADR 0011 defined for environment overrides. A key
outside it is refused rather than ignored: an unknown key, an action flag
(`version`, `print-config`, `codex-login`, the `-init-*-journal` operations), a
routing input (`chat-model-alias`) and the file's own path (`config-file`) all
stop the node before anything is opened. So a configuration file can change how
a node listens and how much it accepts, and it can never change which model a
request reaches, start a one-shot operation, or point at another file.

### 4. No secrets in the file

Secrets stay in their existing contracts: environment variables, or a file path
named by an environment variable (`GO_ROUTER_INGRESS_KEYS_FILE`). A
configuration file is a reviewable, backup-friendly artifact; putting credential
material in it would put secrets in code review and in backups, and the node's
own export would then have to redact a file it also has to read.

### 5. Strict parsing, value-free diagnostics

The loader refuses a non-regular file, a file over 1 MiB, a second document, a
root that is not a mapping, a duplicate key, a non-scalar value, an alias and a
null. Every diagnostic names the key and never echoes a value, exactly like the
environment overrides and the ingress key file.

### 6. Dependency: `gopkg.in/yaml.v3`

This repository keeps its dependency set deliberately small — the Prometheus
exposition is hand-written, and the only other direct dependency is the pure-Go
SQLite driver. YAML is the format M1.1 names, and a hand-written subset parser
would be a worse liability than a well-known library: `gopkg.in/yaml.v3` has no
transitive dependencies, and YAML is a superset of JSON, so the same loader also
accepts a JSON file for an operator who prefers it.

## Consequences

- Serving configuration can live in one reviewable file instead of a long
  `ExecStart`, and the node can prove what it is running with `-print-config`.
- The file cannot change routing, start an operation, or carry a secret. That is
  a smaller surface than a general configuration language, on purpose.
- A new serving flag must be added to the allowlist before either the
  environment or the file may set it.
- One new direct dependency, pinned, with no transitive dependencies. The
  container build and the cross builds fetch it through `go.sum` like the SQLite
  driver.

## Alternatives rejected

- **JSON only.** Cheaper, but it contradicts the stated scope, and YAML comments
  are what make a checked-in configuration file reviewable.
- **A hand-written YAML subset parser.** It would be a permanent source of
  surprising parse differences for no dependency saving worth the risk.
- **TOML.** Another dependency, and not the format the milestone names.
- **Secrets in the file, by reference or by value.** By value puts credentials
  in review and backups; by reference duplicates the environment contract that
  already exists for ingress and management keys.
- **Letting the file set routing inputs or action flags.** The same reason ADR
  0011 gives for the environment: a file that can silently change which model a
  request reaches is not a configuration file, it is a second routing table.
