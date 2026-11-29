# ADR 0002: v1 scope — data plane plus HTTP/OAuth providers first

- Status: Accepted; Dashboard timing and repository ownership updated by [ADR 0003](0003-fleet-control-plane.md).
- Date: 2026-11-25
- Scope amendment (2026-11-29): DeepSeek Web is not planned for migration; browser and web-cookie work is no longer a Phase 2 gate.

## Context

The production 9router instance supports a large provider registry, but only a small set is actually configured and used. The browser/web-cookie providers and the dashboard add substantial complexity. The new project should deliver a high-performance data plane without waiting for full product parity.

## Decision

v1 is a data-plane rewrite in Go:

1. Start with the HTTP/API-key and OAuth chat providers listed in `docs/GOALS.md`.
2. Include the client protocol adapters, provider registry, connections, token refresh, routing/fallback/combo, usage accounting, and minimal admin API.
3. Defer custom embeddings, image/media endpoints, and the dashboard to later phases. DeepSeek Web stays outside the migration scope.
4. Keep out-of-scope providers on the existing 9router deployment. They do not receive new connector acceptance work.
5. Create the repository as `codeasier/go-router`, public, with the goals committed before implementation.

## Consequences

Positive:

- A smaller, testable core with a clear performance target.
- Faster path to a usable replacement for the majority of production traffic.
- The existing 9router remains a working fallback during the transition.

Negative:

- Functional parity is intentionally incomplete until later phases.
- Two processes must be operated during migration.
- `deepseek-web` remains on the existing 9router deployment and is not a go-router acceptance gate.

## Follow-ups

- Confirm the G3 performance targets after the M1 benchmark.
- Record ADRs for SQLite driver, config format, admin API, and dashboard.
- Revisit scope if a new provider becomes active in production.
