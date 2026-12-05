# Security checklist — M3.5

- Reviewed: 2026-12-04
- Base: `main@d6015af` (M3.4 merged) plus this branch
- Issue: #18 — M3.5 packaging and security review
- Method: full-tree survey of every outbound request path, credential
  representation, log/metric/diagnostic sink, listener and packaging surface;
  new tests for each gap; a container build and run; a full-history credential
  scan.

Every line below is either **pass** with evidence, or a **finding** with a
disposition. Residual risks are listed and accepted explicitly; there is no open
critical finding.

## 1. Credentials

| # | Control | Status | Evidence |
|---|---|---|---|
| 1.1 | No credential is stored in plaintext in the repository, its fixtures or its documentation | pass | `internal/repohygiene` test `TestRepositoryHasNoCredentialShapedMaterial`; `scripts/scan-secrets.py` |
| 1.2 | OAuth credentials are sealed at rest and only revealed to the bound transport | pass | `internal/oauthconnection/filestore.go`; `TestNoSecretDiagnostic` (`internal/oauthconnection/lifecycle_test.go`) |
| 1.3 | An opaque secret type cannot be printed, formatted or marshalled | pass | `oauthconnection.Secret` `String`/`GoString`; `TestNoSecretDiagnostic` |
| 1.4 | A credential can never become a route, connection, model or node ID, or a journal field | pass | `internal/singlepilot/chat.go` overlap checks; `TestIdentityNeverEchoesHexBearer` (`cmd/go-router/config_test.go`); `internal/controlplane/collector.go` |
| 1.5 | Credentials reach the process only at run time (environment), never through an image layer or a build argument | pass | `Dockerfile` (metadata build args only), `.dockerignore`, `deploy/systemd/go-router.env.example`, `docs/deployment.md` |
| 1.6 | Node configuration rejects credential-bearing keys | pass | `internal/nodeconfig/config_test.go` |

## 2. Logs, metrics, diagnostics and error paths

| # | Control | Status | Evidence |
|---|---|---|---|
| 2.1 | Default logs contain no request or response body, header, query, URL, client address or credential | pass | `internal/observability/request_test.go`; `TestObservabilityMetricsAndLogHygiene` (`cmd/go-router/observability_process_test.go`) |
| 2.2 | Metric labels are bounded enumerations, never a path, URL, host or credential | pass | `internal/observability/metrics.go` label validation; `internal/observability/metrics_test.go` |
| 2.3 | Upstream error text, headers and bodies are never relayed | pass | `internal/openaichat/response.go`; `TestSanitizedErrorsAndUncertainUsage`; `TestRejectionAndRedaction` (`internal/codexflight/flight_test.go`) |
| 2.4 | Client responses use fixed messages; no diagnostic is echoed | pass | `internal/singlepilot/chat.go` rejection helpers; `internal/server/management.go`; `internal/controlplane/dashboard.go` |
| 2.5 | CLI and preflight diagnostics do not print keys, URLs or paths | pass | `TestPreflightPreviewAndCheck` (`cmd/go-router-dashboard/preflight_test.go`); `TestExplicitOptInAndRedactedArgs` |
| 2.6 | Destination refusals carry a reason class, never the host, address or URL | pass | `internal/netpolicy` `BlockedError`; `TestCheckHostAndBaseURL`; `cmd/go-router/ssrf_test.go` |
| 2.7 | Journal records carry identifiers and a body digest only | pass | `internal/attemptlog/journal.go`; `internal/attemptlog/observer_test.go` |

## 3. Ingress

| # | Control | Status | Evidence |
|---|---|---|---|
| 3.1 | Management and metrics listeners accept only a numeric loopback address with a nonzero port | pass | `internal/server/management.go`; `internal/server/observability.go`; `TestManagementConfiguration` |
| 3.2 | Provider and synthetic inference modes require a numeric loopback address | pass | `internal/server/synthetic.go`; `cmd/go-router/synthetic_test.go` |
| 3.3 | Management authentication compares a SHA-256 digest in constant time and never echoes the key | pass | `internal/server/management.go`; `TestManagementStatus` |
| 3.4 | Local listeners reject a non-literal `Host` and any `Origin` | pass | `internal/server/synthetic.go`; `cmd/go-router-dashboard/main_test.go` |
| 3.5 | Reserved outbound headers (authorization, cookie, proxy, forwarding) cannot be overridden; CRLF is rejected | pass | `internal/singlepilot/headers.go`; `TestGenericChatHeadersFailClosed` |
| 3.6 | pprof is off by default, loopback-only and bounded to a 120s profile window | pass | `internal/server/observability.go`; `internal/server/observability_test.go`; `docs/observability.md` |
| 3.7 | Loopback is documented as *not* authentication | pass | `docs/generic-chat-pilot.md`; `docs/deployment.md` |

## 4. Egress

| # | Control | Status | Evidence |
|---|---|---|---|
| 4.1 | An operator-supplied upstream must be a permitted destination, checked before anything is opened | pass (fixed) | `internal/netpolicy`; `internal/singlepilot/ssrf_test.go`; `internal/embeddingflight/policy_test.go`; `cmd/go-router/ssrf_test.go` |
| 4.2 | Every resolved address is checked at dial time and the connection uses a checked address (DNS rebinding) | pass (fixed) | `internal/netpolicy` `DialContext`; `TestDialRefusesRebindingAndPartiallyInternalAnswers`; `TestGenericChatTransportRefusesInternalDestinationAtDialTime` |
| 4.3 | Loopback, private, link-local, metadata, carrier-grade NAT, multicast and reserved destinations are refused by default, including through IPv4-mapped, 6to4 and NAT64 forms | pass (fixed) | `TestCheckAddrClassification`; `internal/netpolicy/README.md` |
| 4.4 | A strict proxy cannot be used to reach a refused destination | pass (fixed) | `internal/singlepilot/chat.go` configuration-time check; `TestGenericChatRefusesNonPublicUpstreamAtStartup` |
| 4.5 | Redirects are never followed on any inference path | pass | `internal/singlepilot/chat.go`, `internal/embeddingflight/handler.go`, `internal/syntheticchat/chat.go` use `RoundTrip`; `TestTLSRedirectNoReplay`; `TestNoReplayOrRedirect`; `TestCollectorRejectsInvalidStatusAndRedirect` |
| 4.6 | Strict proxy mode never falls back to a direct connection, and ambient proxy variables are never read | pass | `internal/singlepilot/proxy.go`; `TestGenericStrictProxyProcess` (upstream/tunnel/ambient counters); `scripts/smoke-generic-chat.py` |
| 4.7 | An unreachable, rejecting or untrusted proxy does not retry, switch proxy or disclose the proxy diagnostic | pass | `TestGenericStrictProxyProcess`; `internal/singlepilot/proxy_test.go` |
| 4.8 | TLS verification is on for every outbound path; `InsecureSkipVerify` is rejected where a transport is injected | pass | `internal/singlepilot/proxy.go`; `internal/embeddingflight/handler.go`; `TestGenericStrictProxyProcess` untrusted-peer cases |
| 4.9 | No attempt is replayed or retried after a dispatch | pass | `internal/dispatcher/boundary_test.go`; attempt-count assertions across `internal/singlepilot` |

## 5. Packaging and runtime

| # | Control | Status | Evidence |
|---|---|---|---|
| 5.1 | The image runs as a non-root user | pass (fixed) | `Dockerfile` (`USER nonroot:nonroot`); `scripts/smoke-container.py` asserts the image user and the running UID |
| 5.2 | The runtime is minimal: no shell, no package manager, no interpreter | pass (fixed) | distroless static base; smoke asserts `docker exec /bin/sh` fails |
| 5.3 | A read-only root filesystem is sufficient; only the journal directory is writable | pass (fixed) | smoke runs with `--read-only` and a mounted journal volume |
| 5.4 | The journal volume is owner-only and owned by the runtime UID | pass (fixed) | `internal/attemptlog/file_unix.go`; smoke initializes the journal inside the container |
| 5.5 | A container smoke test proves an unprivileged, read-only, drained run end to end | pass (fixed) | `scripts/smoke-container.py` (PASS locally; CI job `container` with `GO_ROUTER_REQUIRE_CONTAINER=1`) |
| 5.6 | A hardened systemd example exists and its writable path matches the journal requirement | pass (fixed) | `deploy/systemd/go-router.service`; `deploy/systemd/go-router.env.example`; `docs/deployment.md` |
| 5.7 | Secrets are never baked into an image or committed as a build argument | pass | `Dockerfile`, `.dockerignore`, `docs/deployment.md` |
| 5.8 | Stop timing is documented against the drain deadline | pass | `docs/deployment.md`; `TimeoutStopSec=20` vs `-drain-timeout` 10s |

## 6. Repository hygiene

| # | Control | Status | Evidence |
|---|---|---|---|
| 6.1 | No credential-shaped material, private key, personal home path or forbidden file name in the working tree | pass | `internal/repohygiene` (rules + positive controls + self-match guard) |
| 6.2 | No credential-shaped material in repository history | pass (2 reviewed exceptions) | `scripts/scan-secrets.py`: 146 commits, 1375 object paths, 190,191 added lines, 2 findings, 0 unreviewed |
| 6.3 | Every history exception is recorded with a reason, and the allowlist stores a digest rather than the text so it cannot reintroduce a credential-shaped string | pass | `docs/security/history-scan-allowlist.txt`; finding F-6 below |
| 6.4 | Fixtures use synthetic markers only | pass | `TestSyntheticFixtureMarkersAreNotFindings`; fixture survey in this review |
| 6.5 | Both guards run in CI | pass | `.github/workflows/ci.yml` jobs `test` and `history` |

## Findings

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| F-1 | major | No destination policy for operator-supplied upstreams: loopback, private, link-local, metadata and reserved addresses were reachable, and loopback upstreams were asserted valid in four tests | Fixed: `internal/netpolicy` + wiring in `singlepilot`, `embeddingflight` and `cmd/go-router`; ADR 0007 |
| F-2 | major | No dial-time resolution check, so a name could be rebound to an internal address after configuration | Fixed: policy dialer resolves and pins a checked address; refuses the whole destination if any answer is internal |
| F-3 | major | No container image, no systemd example, no runtime smoke | Fixed: `Dockerfile`, `.dockerignore`, `deploy/systemd/*`, `docs/deployment.md`, `scripts/smoke-container.py`, CI job |
| F-4 | minor | No committed security checklist and no `SECURITY.md` | Fixed: this file and `SECURITY.md` |
| F-5 | minor | No automated guard against committing credential-shaped material | Fixed: `internal/repohygiene` + `scripts/scan-secrets.py` + CI job |
| F-6 | minor | History contains two synthetic `sk-live-*` fixture markers from the M3.1 store tests (`355ba63`) | Fixed in the tree (values reshaped so they cannot be mistaken for a live key); history exception recorded in the allowlist with this reason. No credential material. |
| F-7 | minor | `Makefile` built only the inference binary | Fixed: `build-all`, `image`, `smoke-container` targets |
| F-8 | nit | Documentation claimed syntax validation was sufficient for destinations | Fixed: `docs/openai-chat-adapter.md`, `docs/generic-chat-pilot.md`, ADR 0007 |

## Residual risks (accepted)

| ID | Risk | Why accepted | Mitigation |
|---|---|---|---|
| R-1 | With no serving mode selected, the default inference address is `:20128` on all interfaces | Changing it is a behaviour change beyond M3.5; every provider, synthetic, management and metrics mode already requires loopback | Documented in `docs/deployment.md`; operator chooses a loopback `-addr` |
| R-2 | Startup errors may echo an operator-chosen filesystem path or bind address | No credential flows into those errors; journal, configuration and OAuth-store failures are already collapsed to fixed sentinels | Kept for operability; re-check if a new startup error can carry a credential |
| R-3 | The OAuth file store requires ext\*/XFS/Btrfs/F2FS and rejects overlayfs and tmpfs | The store is not wired into the shipped binary; the constraint is a property of the store's durability assumptions | Documented in `docs/deployment.md`; revisit when the store is wired |
| R-4 | The strict proxy resolves the upstream, so dial-time pinning is impossible in that mode | The proxy is an operator-selected hop; the configuration-time check is the available control | Documented in ADR 0007 and `internal/netpolicy/README.md` |
| R-5 | `-allow-private-upstreams` can be mis-set | It is required for legitimate local upstreams; refusing it outright would push operators to worse workarounds | Startup refuses it without an upstream base URL; documented as development/test only |
| R-6 | Base images are tag-pinned, not digest-pinned; no signing or SBOM | Release engineering is M5 work | `docs/roadmap/M5-dashboard-release.md` |
| R-7 | Unwired library entry points (`singlepilot.New`, `NewWithStrictProxy`) now route through the same policy, but other future callers must not bypass it | They are not reachable from the shipped binary | Re-review trigger below |
| R-8 | No egress firewall: a permitted public destination can still reach internal services through the operator's own network | Out of scope for a process-level policy | `internal/netpolicy/README.md` states the limit |

## Verification performed

Local, on linuxmint, against this branch:

```sh
gofmt -l .                                   # clean
git diff --check                            # clean
go vet ./...                                # clean
go test -race ./...                         # all packages pass
CGO_ENABLED=0 go build ./...                # linux/amd64, linux/arm64, darwin/arm64
python3 scripts/smoke-fleet-digest.py  bin/go-router bin/go-router-dashboard
python3 scripts/smoke-synthetic-chat.py bin/go-router
python3 scripts/smoke-generic-chat.py   bin/go-router
python3 scripts/smoke-container.py          # PASS: unprivileged read-only container served Chat and drained cleanly
python3 scripts/scan-secrets.py             # 0 unreviewed findings
go test ./internal/repohygiene/             # no credential-shaped material in the tree
```

## Acceptance criteria

| Criterion | Status | Evidence |
|---|---|---|
| Container runs as non-root and passes a smoke test | met | `scripts/smoke-container.py`; CI job `container` |
| Security checklist is committed and signed off | met | this file, signed below |
| Proxy failure and SSRF tests pass | met | §4.1–4.7; `internal/netpolicy`, `internal/singlepilot/ssrf_test.go`, `internal/embeddingflight/policy_test.go`, `cmd/go-router/ssrf_test.go`, `TestGenericStrictProxyProcess` |
| No secret material in repository history or fixtures | met | §6; two reviewed synthetic markers recorded in the allowlist |

## Addendum — ingress authentication (2026-12-04, issue #2)

This addendum covers the change merged after the M3.5 sign-off: service API-key
authentication for the inference plane (ADR 0008). The re-review trigger "a new
listener or bind rule" applies, so the affected rows are restated here.

| # | Control | Status | Evidence |
|---|---|---|---|
| A-1 | Ingress authentication is opt-in; a present-but-empty or malformed key set stops startup and no key reaches a log, response or diagnostic | pass | `internal/ingress`; `cmd/go-router/ingress.go`; `TestIngressAuthenticatorIsOptInAndValidated`; `TestIngressConfigurationIsRefusedWithoutEcho` |
| A-2 | Keys are held only as SHA-256 digests, bounded to 64, must be distinct, and every digest is compared for every request | pass | `internal/ingress/ingress.go`; `TestNewValidatesTheKeySet` |
| A-3 | A refusal happens before handler state: no dispatch intent, no upstream call, fixed envelope, no echo of the presented value or any key | pass | `TestIngressRefusalRecordsNoIntent`; `TestWrapRefusesEveryUnauthorizedShape` |
| A-4 | A refusal is still counted, logged and identified; a drain refuses work before any key is examined | pass | `internal/server/ingress_test.go`; `TestIngressAuthenticationProcess` |
| A-5 | Only `Authorization: Bearer` is accepted; query and cookie credentials are refused | pass | `TestWrapRefusesEveryUnauthorizedShape`; `TestIngressAuthenticationProcess` |
| A-6 | A service-key file must be an absolute, non-symlink, owner-only regular file of bounded size | pass | `cmd/go-router/ingress.go`; `TestIngressKeyFileMustBePrivateAndRegular`; `TestIngressKeyFilePermissionsAreEnforced` |
| A-7 | Probes stay unauthenticated; the management and metrics listeners do not adopt the inference key set | pass | `TestProbeRoutesStayUnauthenticated`; `cmd/go-router/observability.go` `inference()` vs `listener()` |
| A-8 | An unauthenticated listener on a non-loopback address warns at startup | pass | `TestUnauthenticatedListenerWarnsOnANonLoopbackBind` |

Residual risks added by this change:

| ID | Risk | Why accepted | Mitigation |
|---|---|---|---|
| R-9 | Authentication is opt-in, so an unconfigured node is still unauthenticated | Requiring a key would break every existing loopback deployment, test and smoke, and turn a local rehearsal into credential management | A non-loopback bind without keys logs a warning; `docs/ingress-auth.md` states that loopback and Host checks are not authentication |
| R-10 | One key set authorizes every inference route and model of the listener | Per-model authorization needs an identity model that does not exist yet | Documented; a front end can scope callers |
| R-11 | No rate limiting; admission slots bound concurrency only | Out of scope for this change | Tracked under M1.1 |

## Re-review triggers

Repeat this review when any of the following changes: a new listener or bind
rule; a new admin write endpoint or any endpoint that accepts a URL; a new
outbound destination source; a new log, metric or diagnostic field; a new
packaging target or base image; a new third-party dependency; or any change to
the strict proxy or transport construction.

## Sign-off

| Role | Name | Date | Statement |
|---|---|---|---|
| Reviewer | go-router implementation agent | 2026-12-04 | Reviewed every outbound path, credential sink, listener and packaging surface listed above; all findings F-1…F-8 are fixed in this branch; residual risks R-1…R-8 are accepted with the stated mitigations; no open critical finding. |
| Operator | repository owner | at merge | Acceptance is recorded by merging this branch into `main`; the merge commit is the operator's countersignature for this review. |
