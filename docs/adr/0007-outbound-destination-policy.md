# 0007 — Outbound destination policy for operator-supplied upstreams

- Status: Accepted
- Date: 2026-12-04
- Deciders: go-router implementation agent
- Scope: M3.5 (issue #18)

## Context

`openaichat` validates that a base URL is well formed: HTTPS only, no userinfo,
no query or fragment, a bounded path, a plausible host. It has always said so
explicitly — `docs/openai-chat-adapter.md` states that syntax validation is not
network approval and that the dispatcher must still enforce destination rules.

Nothing enforced them. A survey of every outbound path found:

- no loopback, private, link-local, shared, reserved or multicast check on any
  path — the only address-class checks in the tree were *inbound* loopback
  restrictions;
- no dial-time resolution check, so a name that resolved to a public address at
  configuration time could resolve to an internal address later;
- no test for a private, link-local or metadata destination; loopback upstreams
  were asserted valid in four places.

The reachable operator-supplied destinations in the shipped binary are the
generic Chat base URL (`-generic-chat-base-url`) and the Embeddings base URL
(`-embeddings-base-url`). Native connections use fixed public provider hosts.

## Decision

Add `internal/netpolicy` and apply it to every operator-supplied upstream:

1. **Configuration-time check.** A literal internal address, `localhost`,
   `*.localhost` and a malformed host are refused before a journal is opened or
   a listener is bound. This applies in both direct and strict-proxy mode,
   because a strict proxy resolves the upstream itself.
2. **Dial-time check.** The transport's dialer resolves the host, requires every
   resolved address to be permitted, and connects to an address it checked.
   This is what defeats DNS rebinding. If any address is refused, nothing is
   dialled — no partial attempt.
3. **Default deny, explicit opt-in.** The zero policy permits only globally
   routable unicast addresses. `-allow-private-upstreams` (and the equivalent
   library fields) permits the internal classes for local development and tests.
4. **Refusals carry a reason class, never the destination**, so they are safe to
   log and to map to a client response.

The strict proxy hop is deliberately *not* subject to the policy: a loopback
CONNECT proxy is a normal operator choice. Native connections keep their fixed
public destinations and are unaffected in practice.

## Consequences

- A deployment that points an upstream at a private or loopback address now
  fails at startup with a destination refusal instead of connecting. That is a
  behaviour change; the migration is to set `-allow-private-upstreams`
  deliberately, or to give the upstream a public address.
- Redirects remain unfollowed, so a redirect cannot be used to reach a refused
  destination.
- The policy is not an egress firewall and not a substitute for network
  segmentation: it decides which addresses this process will dial.
- Tests and fixtures that intentionally dial a loopback upstream must opt in,
  which makes every such intent visible in the test source.
- A future admin API that accepts an upstream URL inherits the same two checks
  instead of inventing its own.

## Alternatives rejected

- **Syntax-only validation plus documentation.** Leaves the gap the roadmap
  calls out ("SSRF checks for user-supplied URLs") and cannot be tested.
- **A host allowlist.** Requires the operator to enumerate upstreams, breaks
  every provider that changes hosts, and still needs dial-time enforcement.
- **Dial-time checks only.** A typo or a malicious configuration would still
  open a journal, bind a listener and record a durable intent before failing.
- **Applying the policy to the strict proxy hop.** A loopback proxy is the
  common case; refusing it would push operators to disable the proxy instead.
