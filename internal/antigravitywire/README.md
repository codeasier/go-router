# Antigravity quota observations (offline, not a provider registration)

`InspectQuota` projects a bounded upstream error into two facts: whether it is
the specific bare request rejection, and the first usable structured reset
time. It does not return or log raw provider text. Neither result authorizes a
retry, account lock, account rotation or model fallback. There is no network,
credential, clock, or mutable session dependency.

Reference: `codeasier/9router` at `39a793a282629ad8f1bfd6ce703e5dad26be700a`,
`open-sse/executors/antigravity.js`, blob `67662e7b213f1a93834a8042a3603a6c52108099`
(`isAntigravityPromptRejection` and the structured-details path of `parseError`).
Only 409 and 429 bodies, up to 64 KiB, are inspected. Supported fields are
case-sensitive; timestamps are RFC3339, durations are positive protobuf JSON
second strings with up to nine fractional digits. Sub-millisecond reset
instants use milliseconds. Malformed date strings, JS numeric prefixes such
as `"3dogs"`, and non-string error messages are deliberately not coerced.
Unlike the reference, the projection does not reproduce the raw error message
or its fallback presentation. A caller reading an HTTP stream must bound the
read before passing the body in.

The frozen fixtures exercise both classifications against the pinned executor
using synthetic bodies and a fixed millisecond clock; no supplier or account
was used. Passing these tests is not end-to-end provider acceptance.

Run `go test ./internal/antigravitywire`. To independently check the fixture
outputs against an existing checkout of the reference (Node.js, no package
installation or network), run `node internal/antigravitywire/testdata/verify.mjs
/path/to/9router/open-sse/executors/antigravity.js` as one command.
