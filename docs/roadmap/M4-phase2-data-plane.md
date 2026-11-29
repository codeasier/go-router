# M4 — Phase 2 Data Plane

Status: **planned for custom embeddings and in-scope media**.

## Objective

Extend go-router beyond chat with custom embeddings and media endpoints for providers already in scope. DeepSeek Web is not planned for migration and remains on 9router. Browser automation is outside the current plan and is not a dependency of this milestone.

## Issues

| Issue | Title | Depends on |
|---|---|---|
| M4.3 ([#21](https://github.com/codeasier/go-router/issues/21)) | Custom embeddings and image/media endpoints | M2, M3 |
| M4.4 ([#22](https://github.com/codeasier/go-router/issues/22)) | Media/download fault injection and parity | M4.3 |

[M4.1 / #19](https://github.com/codeasier/go-router/issues/19) and [M4.2 / #20](https://github.com/codeasier/go-router/issues/20) are historical references, not pending migration or acceptance work. Issue numbers for remaining work are unchanged.

## M4.3 — Custom embeddings and image/media endpoints

- Add `/v1/embeddings` for custom embedding provider nodes.
- Add image/media endpoints for in-scope providers, for example Antigravity image generation.
- Distinguish media operations from inference and account for actual units without inventing missing usage.
- Test request, response, usage, download, and resource release on completion and cancellation.
- Do not expose async task APIs.

## M4.4 — Media/download fault injection and parity

- Test network loss, timeout, interrupted downloads, and cleanup of response bodies and temporary files.
- Assess parity for scoped embedding and media paths, including error and cancellation behavior.
- No request bypasses the dispatcher.

## Exit criteria

- Scoped embeddings and media parity tests pass.
- Fault injection proves that response bodies and temporary files are not leaked.
- No browser or DeepSeek Web capability is required to complete this milestone.
