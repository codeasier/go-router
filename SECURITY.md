# Security policy

## Reporting a vulnerability

Report a suspected vulnerability privately through this repository's GitHub
security advisory form (repository → Security → Report a vulnerability). Do not
open a public issue for a live vulnerability, and never include a real
credential, token, customer request body or production snapshot in a report.

Include: the affected commit or release, the serving mode and flags, what an
attacker can observe or reach, and a minimal reproduction that uses synthetic
values only.

## What to expect

This project is maintained on a best-effort basis. A report is acknowledged
when it is triaged, and a fix is released with the next batch that can carry it.
There is no bug-bounty programme and no guaranteed response time.

## Scope

In scope: the `go-router` and `go-router-dashboard` binaries, the container
image built from `Dockerfile`, and the deployment examples under `deploy/`.

Out of scope: third-party providers and their endpoints, the operator's host,
network and TLS termination, and any deployment that widens a loopback-only
listener or enables `-allow-private-upstreams` for untrusted configuration.

## Handling credentials

- No credential belongs in this repository, its fixtures, its documentation or
  its history. `internal/repohygiene` guards the working tree and
  `scripts/scan-secrets.py` guards history; both run in CI.
- Supply credentials at run time through the environment variables documented in
  `deploy/systemd/go-router.env.example`.
- Never pass a credential as a Docker build argument or bake one into an image
  layer.
- If a credential is committed by accident, rotate it first; removing it from
  the working tree does not remove it from history.

## Security review

The committed review for the current milestone is
[`docs/security/SECURITY-CHECKLIST.md`](docs/security/SECURITY-CHECKLIST.md),
and the outbound destination rules are in
[`docs/adr/0007-outbound-destination-policy.md`](docs/adr/0007-outbound-destination-policy.md).
