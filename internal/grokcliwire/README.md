# Offline Grok CLI native Responses wire slice (#12)

This **does not register a provider** or enable an endpoint. Grok CLI is a
Responses lane, not the xAI API-key Chat lane. This code does not read
credentials or environment, make network calls, impersonate an official client,
or synthesize client/device identity headers.

- `Prepare(selectedModel, raw)` accepts already-translated native Responses
  JSON. It maps the known base model and effort suffix, forces streaming and
  non-storage, normalizes native input/continuity, function/custom tools and
  tool choice, applies the upstream request field allowlist, and requests
  encrypted reasoning. Tool argument/output strings preserve JS property
  ordering (including index keys) and JSON escaping. Each call gets fresh data.
- `ObserveFrame` inspects one *complete* LF/CRLF SSE frame. It distinguishes
  terminal success/failure from transport-only `[DONE]`, nonterminal events,
  and comments. It publishes only observed input/output counts; missing,
  non-integer or unsafe-size counters stay absent. It does not translate or
  assemble Chat output, track an entire stream, or manufacture a successful
  finish on EOF. The caller must own cancellation and stream termination.
- `SpendingLimit` recognizes only the fixed spending-limit code on HTTP 402.
  It neither exports arbitrary upstream error text nor chooses a retry.

Local guardrails are intentionally narrower than permissive JS: clean UTF-8
and paired escapes, unambiguous JSON keys, bounded size (256 KiB input/output;
64 KiB per frame), bounded nesting (48), selected-model binding, known base
models, verified native input shapes, and no contradictory stream discriminators. The SSE event name and JSON
`type` must agree if both appear, except that `response.done` and
`response.completed` are success aliases. An explicit terminal event may be
missing `response.status`, but a present status must match that event.
Status-only completion/failure requires an unnamed frame with no explicit
JSON event type. These checks deliberately reject ambiguous frames that the
reference would classify by whichever discriminator it inspected first.
A Chat body with no native input is not translated here. A name whose 128
UTF-16 unit truncation would cut a surrogate is rejected. These guards are not
provider limits. No claims about live OAuth, HTTP routing/headers, SSE relay
or nonstream assembly, account/session turn allocation, aliases/combo fallback,
cancellation, or whole-provider parity follow from these tests.

## Reproduce

```sh
go test -race -count=1 ./internal/grokcliwire
go vet ./internal/grokcliwire
```

The committed test vectors are outputs, not copied reference code. Generate
them from a trusted local checkout of `codeasier/9router` with its Node
dependencies available. Use Node 24, run from this package, and keep your
worktree separate from the reference. Nothing below uses vendor credentials.
The loader checks every imported reference source blob. The harness rejects
network/identity operations and only invokes request transformation or the
pure terminal-event predicate (not `execute`).

```sh
export REF_ROOT=/absolute/path/to/9router
REV=39a793a282629ad8f1bfd6ce703e5dad26be700a
test "$(git -C "$REF_ROOT" rev-parse HEAD)" = "$REV" || exit 1
export REF_TREE="$(mktemp)"
python3 - "$REF_ROOT" "$REV" "$REF_TREE" <<'PY'
import json, pathlib, subprocess, sys
root, rev, out = sys.argv[1:]
tree = []
for row in subprocess.check_output(["git", "-C", root, "ls-tree", "-rz", rev]).split(b"\0"):
    if row:
        attrs, name = row.split(b"\t", 1)
        _, kind, sha = attrs.decode().split()
        tree.append(dict(type=kind, sha=sha, path=name.decode()))
pathlib.Path(out).write_text(json.dumps(dict(sha=rev, truncated=False, tree=tree)))
PY
node --experimental-loader ./testdata/loader.mjs ./testdata/oracle.mjs | cmp testdata/vectors.json -
node --experimental-loader ./testdata/loader.mjs ./testdata/oracle.mjs --events | cmp testdata/events.json -
```

The 44 request vectors run the actual reference `GrokCliExecutor.transformRequest`
on synthetic inputs; the 32 unambiguous SSE vectors run `isOpenAIResponsesTerminalEvent`
and compare terminal/not-terminal, not relay bytes or usage. Additional Go
tests cover framing, sanitized quota classification and failure boundaries.
