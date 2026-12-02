# Single-instance native MiniMax Code CN Messages (isolated handler)

`New` creates an `http.Handler` for `POST /v1/messages`. The caller fixes one
provider/account/connection, native model, optional resolved thinking effort,
deadline, existing OAuth credential manager, durable journal and approved TLS
transport. A client can name the bound native model or `minimax-code/<model>`;
it cannot select an account, connection, URL, token or user-agent. The handler
must be mounted behind the application's normal ingress authentication. It
does not start a listener, enable a provider in a deployment, or modify the
default router configuration. Supplying a synthetic adapter does not register
a real OAuth integration.

Requests run from native Messages input through the model projection and
durable dispatch-intent fence to a **single** POST to the fixed CN Messages
origin. A valid provider response becomes native JSON or exact native SSE
frames; an observer can consume only actually reported native counters after
successful output. A missing count is nil, not zero. Upon a partial stream
failure the HTTP response is aborted without a fabricated terminal event or
settlement. Caller cancellation terminates upstream I/O. A known refusal
returns a sanitized error. A quota-related provider 402/403 becomes a native
429 `rate_limit_error` with a fixed `usage limit reached` message; the upstream
message is not copied. A native 429 keeps its existing generic error body.
Both kinds of 429 can carry one validated, unchanged upstream `Retry-After`:
one to ten ASCII digits for 0–2,592,000 seconds, or a canonical GMT HTTP-date
strictly in the future and at most 30 days away. The local clock validates
dates. Missing, repeated, joined or malformed values are omitted. This is
stricter than the pinned reference's header allowlist; other upstream headers
and its separate all-accounts cooldown are not copied or synthesized. A hint
does not schedule a retry or change the account. A transport failure after
intent is unknown. Do not automatically reissue inference with a fresh attempt ID. Exact-ID reuse (including after reopening
the journal) is refused. The journal cannot deduplicate independent client
requests and is not billing settlement.

## Reproduce without a supplier account

Run `go test -race -count=1 ./internal/minimaxflight ./internal/minimaxcodewire`
on Linux/macOS with an owner-only local filesystem supporting the journal.
The tests enter through HTTP. Real loopback clients against the router and a
separately verified local TLS upstream cover success, disconnect and refusal
hints. No external DNS, vendor connections or real tokens are required.

| Evidence | Covered |
| --- | --- |
| `39a793a282629ad8f1bfd6ce703e5dad26be700a` (`codeasier/9router`) | Source oracle in `../minimaxcodewire/testdata`: 64 native model/effort projections, 36 refusal cases, 4 streaming usage cases exercised at the handler boundary, with native frames compared in order. |
| Operator binding | Exact CN target, Bearer and Anthropic version, generated request session, no ingress header forwarding, scoped token lookup, same-ID fence before TLS and after reopening. |
| Failure handling | No redirect, replay after connection loss, usage after disconnect/truncation, or fabricated counters. Unavailable journal and cross-account credential are rejected before transport. |

**Not an assertion of full provider parity:** no real supplier was contacted,
production route registered, or account logged in. This lane dispatches native
Anthropic Messages; Chat and Responses clients use the [Go protocol bridge](../protocol/README.md). It
identifies itself as go-router rather than impersonating another application.
Provider-specific interactive onboarding, desktop/lease credentials, implicit
account switching, and automatic retries are not implemented here. Any
future operator exposure must supply a legitimately authorized token flow,
authenticated ingress and independent review.
