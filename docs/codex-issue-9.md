# Codex and Codex Backup (issue #9)

Status: static implementation. No build, test, OAuth exchange, inference request,
or deployment was performed for this change. Issue [#9] remains open pending
acceptance. The source baseline is `codeasier/9router` branch
`build/v0.5.123-patch` at [`dc5081566f5a68d9937690c179f09f211673030a`][pin].

## Local opt-in

Codex is mounted on a numeric loopback listener. Provision `codex` and
`codex-backup` separately, using `-codex-login` with a same-machine browser or
the [private lane file format](../internal/codexauth/README.md). Do not share a
rotating refresh grant with another lane or the existing 9router instance.
This implementation does not import or write the 9router database.

Example invocation for future use (not run):

```sh
# Both directories must already exist with mode 0700.
go-router -codex-login codex -codex-oauth-dir "$HOME/.local/share/go-router-codex/oauth"
go-router -codex-login codex-backup -codex-oauth-dir "$HOME/.local/share/go-router-codex/oauth"
go-router -init-provider-journal "$HOME/.local/share/go-router-codex/journal"
go-router -addr 127.0.0.1:20130 \
  -codex-oauth-dir "$HOME/.local/share/go-router-codex/oauth" \
  -codex-journal "$HOME/.local/share/go-router-codex/journal"
```

Use `cx/<model>` and `cx-new/<model>` (or the full `codex` and `codex-backup`
IDs), for example `cx/gpt-6.2-sol` and `cx-new/gpt-6.2-sol-parallel`. A known
bare model selects primary. Either lane can be provisioned on its own. The
same listener can also serve configured Chat providers with their existing
flags and a separate journal. Explicit Chat aliases take precedence over a
bare Codex model on `/v1/chat/completions`.

## Static comparison

| Reference at the pinned commit | Go behavior |
| --- | --- |
| `src/lib/oauth/providers/codex.js` and `open-sse/services/tokenRefresh/providers.js` | Public client, PKCE S256 and fixed loopback callback; form-encoded authorization-code exchange. **Both lanes** use the effective JSON refresh helper without `scope`, despite the registry's form metadata. Refresh is revision-fenced and rotation is persisted before use. The pilot uses one independent operator grant per lane instead of the reference's account pool and dashboard store. |
| `open-sse/providers/registry/{codex,codex-backup}.js` and `open-sse/providers/thinkingLevels.js` | Both catalogs share the pinned LLM IDs, including `[1m]`, review IDs, and both parallel aliases. `gpt-6.2-sol-parallel` and `gpt-6.1-sol-parallel` select regular Responses while retaining base-model reasoning rules; hosted `web_search` also selects regular before dispatch. The Go model list describes directly routable models rather than mirroring 9router's combo-only list. |
| `open-sse/executors/codex.js`, `open-sse/config/codexInstructions.js` and `open-sse/translator/request/openai-responses.js` | Force upstream SSE and `store:false`; use the pinned CLI-version/identity headers, account header, regular/Lite normalization, and exact default prompt. Translate Chat messages, tool history and image parts; retain Responses-native tools. Prefetch uses the same native `input[].content[].image_url` shape, with public-address and size limits and no redirects. `input_image` remains a pass-through, including parts already translated from Chat. Use inline data if the supplier cannot fetch a remote URL. |
| `open-sse/utils/sessionManager.js` | Session hint precedence and assistant/workspace/connection fallbacks; `session_id` and `prompt_cache_key` are scoped by provider, account and connection, including explicit hints. The resulting IDs are intentionally not byte-identical to 9router's. |
| `src/app/api/v1/responses{,/compact}/route.js`, `open-sse/handlers/chatCore.js` and its streaming and aggregation helpers | Chat and Responses produce JSON by default and their respective SSE framing with `stream:true`. Compact selects its endpoint per request and requires a bounded JSON envelope. Ordinary Responses requires SSE with a coherent `response.completed`/`response.done` terminal; EOF is not a success. Native events are validated/reframed even for Codex/Droid user agents. Usage keeps observed cache and reasoning counters; absent counts are not estimated. |
| `open-sse/executors/codex.js`, `open-sse/executors/base.js` and `src/sse/handlers/chat.js` | A single journaled inference send; no speculative SSE peek, replay, account switch or combo failover. Typed overload/capacity and bounded 429 reset hints are mapped, and an upstream 401 can invalidate the token for a future request. **The reference can resend the same inference; issue #9 forbids that behavior once dispatch may have occurred.** |

This is the LLM API scope of [#9]: image **inputs**, as distinct from the
standalone image-generation and speech endpoints. Dashboard, combo routing,
supplier quota/reset automation and bulk import are separate concerns.

## Pending acceptance

- [ ] Build and compare both lanes against the pinned source fixtures: JSON,
  SSE, regular and Lite, tools, session/cache, compact, and image inputs.
- [ ] Verify cancellation, truncated streams, overload, 401, 429, and refresh
  fencing without additional inference sends.
- [ ] With dedicated authorized grants, verify actual login, rotation and model
  requests from both lanes on a separate loopback instance before rollout.

[#9]: https://github.com/codeasier/go-router/issues/9
[pin]: https://github.com/codeasier/9router/tree/dc5081566f5a68d9937690c179f09f211673030a
