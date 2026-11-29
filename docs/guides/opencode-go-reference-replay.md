# Replaying OpenCode Go native Chat against 9router

Use this when changing the **single-instance, native OpenAI Chat** path. There
are two independent questions: what the pinned reference actually emits, and
what the Go candidate emits for the same input. This procedure exercises both
without a supplier account. It does **not** validate live model availability,
real token usage/billing, failover, Messages/Responses, or the Dashboard.

## Run from the go-router candidate

The Go fixture regression is self-contained. Use Go 1.26.2 and record the
candidate commit/tree, even when only the test harness changes:

```sh
git rev-parse HEAD HEAD^{tree}
GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go test -count=1 ./internal/openaichat ./internal/singlepilot ./cmd/go-router -run OpenCodeGo
```

To regenerate the **independent oracle**, provide an already available, trusted
local checkout of `codeasier/9router` at commit
`39a793a282629ad8f1bfd6ce703e5dad26be700a` (the reviewed
`build/v0.5.123-patch` snapshot; moving branch names are not pins).
Its tree must be `0aec6fc334ab6cf68cf58a0fb92fd1326685cbf7`.
Use a clean, disposable checkout, **no real configuration, tokens or .env files**,
Python 3.9+, Linux with Git, and Node **v24.22.3** on PATH.
`undici@7.30.2` and `uuid@13.0.0` must already be installed and resolvable from
the reference checkout. Use trusted package artifacts, not an arbitrary
`node_modules` tree. The replay checks versions; it does not audit dependency
code or install anything. No need to copy 9router sources into go-router.

```sh
# REF is the path of the local pinned 9router checkout; go is Go 1.26.2.
python3 scripts/opencode-go-oracle/replay.py "$REF" --go "$(command -v go)" --manifest source-blobs.txt
```

The command refuses to overwrite the manifest. Omit `--go` for a Node-only
reference replay (no listeners). The Go replay requires a sanitized HTTP 400
for the synthetic upstream 400. Add `--historical-502` **only** when replaying
the archived pre-fix candidate; that mode requires the old sanitized 502
instead. Neither mode accepts both. For a source export instead of a Git clone,
also pass `--tree-json /path/to/tree.json`: the complete recursive Git tree
object listing with commit SHA, path, mode, type and object SHA. Both modes
rebuild every tree hash, including the root. The module loader verifies each
loaded first-party source blob against that index. The sorted manifest stores
only relative paths and Git blob IDs, not reference sources. Replays use a
temporary home without inherited credentials, proxies, or Node preloads.
The reference registry selects the genuine OpenCode Go executor; its supplied
fetch is intercepted in process, the usage database is stubbed, and JS network
primitives are denied. The optional Go overlay starts loopback clients/TLS
servers only, rejects external dials, and sends only made-up keys. Run in an
isolated host if OS-level egress denial is required; this is not a sandbox for
untrusted dependencies.

## What each count means

| Count | Evidence |
| :--- | :--- |
| 57 | Initial reference fixtures from selected model/connection through `handleChatCore`, translator, native executor and client JSON/SSE formatter. Thirteen are streaming. `--go` replays these through the candidate handler, checks the outbound request, session, recorded intent and digest, and compares client status, JSON/events and terminal bytes. |
| 79 | The same 57 **plus** 22 fixtures for media, schema/tools, stream options and Kimi compatibility. Not an additional 79 or a second candidate route run. |
| 847 | 79 + 24 explicit-thinking probes + 744 model-grid executions. The grid is 35 model IDs × 20 input shapes plus 4 models × 11 threshold values. The 24 earlier probes overlap grid inputs and expectations. This counts reference executions, not distinct features, real HTTP calls or all-model route tests. |
| 744 + 28 | Candidate fixtures kept in `internal/openaichat/testdata/`: `opencodego_thinking.json` interns the input and outgoing-body patterns, omitting the constant ping message; `opencodego_wire.jsonl` selects 28 named rows from the first 79. These are subsets/projections of the oracle, **not** extra cases. Session discovery is tested separately from the prepared wire fixture. |

The oracle uses only constructed inputs, fake responses and split chunks.
For generated sessions it asserts shape, repeatability and isolation **before**
replacing random IDs with a marker. It verifies the selected connection's
bearer before masking it, and rejects leaked client headers. Only the selected
route's supplied fetch headers are compared; transport-generated header bytes
are not expected to be identical between Node and Go. Upstream-reported usage
is not interchangeable with display estimates.

**Pinned digests (SHA-256):** 847-row reference output
`c9ed90170bc87deedc3ba643038acef5be74ee92653e736fbb5936e69dfcd6ba`;
57-row reference prefix
`5066c56f9778348bb8f805d266725939521b0aee4d041e28cd87dcf84c507415`;
319-blob source manifest
`fd2f36a783f5d6d8951458f326996d9ee6714be85cdd0faf265b5c2f90c7a4ed`.
Raw observations remain temporary. Manifest reproduction verifies reference
provenance, **not** the candidate's correctness.

## Interpreting route results

The historical code tree `f609bfeae31cdbbae3665041ea85c26ae712965f`
used a sanitized 502 for a synthetic upstream 400. The fixed code tree
`1491163e7ca622af271e26627e35343cd9427273` preserves 400 for native OpenCode
Go Chat, without returning the upstream body. Both runs matched outbound
requests and journal checks 57/57, client semantics 54/57, and client semantics
plus terminal bytes 53/57. Matching the upstream status alone does not match
the upstream error body.

The replay asserts these deliberate boundaries individually: no invented
`[DONE]` if upstream ends early; a local sanitized 502 for malformed JSON;
the locally generated error envelope and the selected exact status for
upstream 400; and identical SSE events but canonical LF for a CRLF terminator.
It does not assert the aggregate counts for future candidates or count
differences as equality. Do not relay raw upstream errors, synthesize a
successful end for an incomplete stream, count an estimate as billed usage,
or broaden a fixture exception to make a run green.

For review, record the actual candidate revision, reference/manifest digests,
which commands ran, exact boundary outcomes, and any skipped scope. Unexpected
changes should be investigated on the candidate, not accepted by overwriting
the oracle or silently changing its pins.
