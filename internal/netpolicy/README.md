# internal/netpolicy

One outbound destination policy for operator-supplied upstream URLs.

## Why

`openaichat` validates a base URL's *syntax*; nothing used to judge its
*destination*. An operator-supplied endpoint could therefore point at loopback,
an RFC 1918 address, a link-local metadata service or a carrier-grade NAT
address, and a name that resolved to a public address at configuration time
could resolve to an internal one on the next request. This package closes both
gaps.

## The two checks

| Check | When | What it refuses |
|---|---|---|
| `CheckBaseURL` / `CheckHost` / `CheckAddr` | configuration, before anything is opened | A literal loopback, private, link-local, shared, reserved or multicast address; `localhost` and `*.localhost`; a host that is not a plain DNS name |
| `Apply` / `DialContext` | every connection | Any destination whose *resolved* addresses are not all permitted; the connection is then made to an address this package checked |

Because the dialer resolves the host itself and connects to a checked address,
a name cannot be rebound to an internal address between configuration and the
request. If any resolved address is refused, nothing is dialled at all — there
is no partial attempt.

## Address classes

Refused by default:

- unspecified (`0.0.0.0`, `::`) and loopback (`127.0.0.0/8`, `::1`);
- private (`10/8`, `172.16/12`, `192.168/16`, `fc00::/7`);
- link-local unicast (`169.254/16` including `169.254.169.254`, `fe80::/10`);
- carrier-grade NAT (`100.64/10`, including `100.100.100.200`);
- multicast, including link-local and interface-local multicast;
- reserved and documentation ranges (`0/8`, `192.0.0/24`, `192.0.2/24`,
  `198.18/15`, `198.51.100/24`, `203.0.113/24`, `240/4`, `100::/64`,
  `2001::/32`, `2001:db8::/32`);
- transition prefixes are judged by their embedded IPv4 address, so
  `2002:0a00:0001::1` is refused as private and `64:ff9b::7f00:1` as loopback;
- an address with a zone is refused.

Permitted: globally routable unicast addresses.

## Opting in

`Policy{AllowPrivate: true}` permits every class above. It exists for local
development and tests, is exposed as `-allow-private-upstreams`, and must not be
set for a deployment whose configuration is not fully trusted.

## What this package does not do

- It does not follow redirects. Inference paths use `http.RoundTripper` and
  never an `http.Client`, so a redirect is a response, not a new destination.
- It does not choose or judge a proxy. A strict proxy is an operator-selected
  hop that may legitimately be loopback, so the upstream is checked when the
  connection is configured instead — the proxy resolves it.
- It does not verify TLS or bound a response. Those stay with the transport.
- It is not an egress firewall: a destination that is permitted here can still
  be blocked by the network.

## Refusals

`BlockedError` carries a reason class and never the host, address or URL, so it
is safe to log and to map to a client response. `errors.Is(err, ErrBlocked)`
matches every refusal.
