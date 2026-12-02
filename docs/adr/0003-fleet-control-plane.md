# ADR 0003: lightweight gateway nodes and unified fleet operations

- Status: Accepted for product scope and repository ownership
- Date: 2026-11-25

## Decision

Host the gateway, fleet controller and unified Dashboard in the go-router repository. A gateway node is a lightweight proxy, not a management server for the whole fleet. The controller and Dashboard deploy separately. The fleet Dashboard is a first-class product surface for two-instance operations, not an optional late UI. This changes the Dashboard timing in [ADR 0002](0002-v1-scope.md), not its provider boundaries.

- The controller is the source of desired fleet configuration and displays the per-node applied revision; nodes validate before activation and continue with their last valid configuration when disconnected.
- Configuration, local telemetry, and ingress control are separate interfaces. The controller manages desired weights and drain through an ingress adapter, not by proxying client inference itself. Instance balancing and upstream-account fallback are independent decisions.
- Use stable nonsecret identities for nodes and quota accounts. Distinguish usage events, provider-reported remaining quota and policy budgets. Do not sum duplicate observations of one shared account or imply a strict distributed budget from sampled data.
- Keep node credentials local to the authorized execution path and distribute references rather than plaintext in browser responses or audit records. Authenticate operator access separately from inference keys.
- Existing monitoring and 9router operations are migration references, not runtime dependencies. Keep production deployment state and real fixtures out of this public repository.

### Node-owned management API

Each `go-router` instance owns its management API. The fleet controller is a client of each node: after verifying the registered node's identity, it reads status and pushes desired configuration to that node. Dashboard operations call the controller. A standalone operator can use the same API over loopback.

The API separates three operations:

| Operation | Node responsibility |
| --- | --- |
| Identify and inspect | Report stable node ID, capabilities, readiness, and the actually applied revision and digest. |
| Manage provider connections | Expose secret-free connection metadata. Allow the controller to bind, enable, disable, or remove a node's connection and set its priority using a versioned configuration change. Bind credentials by reference. |
| Validate and apply configuration | Validate a complete candidate and reject stale writes against the expected active revision. Persist and atomically activate valid snapshots; return their revision and digest. Retrying the already-active revision with identical bytes is a no-op. A rejected change leaves the previous snapshot running. |

Use an independent, authenticated management listener. Keep loopback as the default; cross-host access is explicit and requires a private authenticated channel with per-node identity. Inference keys do not grant management access. The management API never returns provider tokens, and ordinary configuration payloads contain only connection IDs and credential references. In managed OAuth mode the central credential service owns refresh; pushing a routing snapshot does not transfer refresh ownership.

For rollout and rollback the controller reads each node's applied identity; transport success alone is not proof of activation. Reconcile nodes independently: a disconnected node keeps its last valid configuration, and a node that rejects a candidate does not stop other nodes from applying it. Rollback publishes a new revision of a previously verified configuration.

The [node API pilot](../node-management-api.md) supports opt-in validation and versioned apply on loopback Linux nodes for synthetic Chat or one locally bound native VolceAPI connection. The next steps are an authenticated cross-host transport, controller publication, and general provider connection management. Track the API work in [#16](https://github.com/codeasier/go-router/issues/16) and the Dashboard integration in [#23](https://github.com/codeasier/go-router/issues/23).

## Consequences

The early acceptance milestone is an end-to-end operating scenario with two nodes. It does not require Phase 2 providers or advanced UI. A failed or disconnected node stays eligible only for routes it can safely serve under the policy; do not redirect an in-progress inference as a silent retry. Frontend technology, protocol transport, and ingress integration are separate implementation decisions.

See the [two-instance pilot](../roadmap/fleet-pilot.md) for acceptance and rollout boundaries.
