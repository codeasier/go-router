# xAI OAuth, native Chat wire only

On 9router build/v0.5.123-patch (`39a793a282629ad8f1bfd6ce703e5dad26be700a`), xAI has two distinct auth modes but one native Chat executor and one inference endpoint. This package binds the **OAuth** selection to its exact local provider, mode, account and connection before returning that existing wire adapter. The API-key lane is unchanged. Neither account nor connection is sent to xAI.

The caller must supply independently trusted local scope metadata at credential handoff; presenting a matching identifier is not authentication. Supported here: the seven ordinary Chat models listed in `open-sse/providers/registry/xai.js`, native OpenAI Chat input, native JSON/SSE responses. Not included: issuing or refreshing credentials, binding actual accounts, scheduling a dispatch, network requests, other client protocols, Grok CLI, search, image/video, Dashboard or runtime enablement. Missing credentials are **not** a reason to use an API key instead.

## Offline differential

The generator runs 9router's real Chat handler, translation, xAI default executor and reply formatters for 15 existing native response fixtures, once per auth mode with separate synthetic record IDs. It intercepts the executor's direct fetch, checking the bearer comes from the selected mode; database writes are stubbed, global network forbidden. It compares both modes' dispatched JSON and checks both client responses against the fixed native goldens. Go tests independently replay the resulting wire body, headers, JSON/SSE frames and raw usage, then cover mis-bound records, unsupported models, cancellation, status and incomplete streams. This is not a real supplier/account acceptance.

For optional regeneration from the repository root, set `REF_ROOT` to the pinned 9router source with its dependencies, and `REF_TREE` to its recursive git tree JSON. The shared loader checks every loaded reference source blob. Node 24, uuid 13 and undici 7 are suitable. No network or real credentials are required.

```sh
work=$(mktemp -d)
env -i HOME="$work" PATH="$PATH" REF_ROOT="$REF_ROOT" REF_TREE="$REF_TREE" \
  MANIFEST="$work/manifest" OUT="$work/requests.jsonl" \
  node --no-warnings --loader ./internal/xaioauthwire/testdata/loader.mjs \
  scripts/opencode-go-oracle/run.mjs
cmp "$work/requests.jsonl" internal/xaioauthwire/testdata/requests.jsonl
go test -race ./internal/xaioauthwire
```
