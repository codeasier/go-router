# Deployment

Two supported shapes: a container image and a systemd unit. Both run the same
static binary unprivileged, with a read-only filesystem everywhere except the
dispatch journal directory, and with every credential supplied at run time.

Nothing in this repository deploys anything. Building an image or installing a
unit is an operator action on the operator's host.

## What the process needs

| Need | Why |
|---|---|
| A writable, owner-only journal directory | The dispatch journal appends and `fsync`s one record per attempt and holds an exclusive `flock`. The directory must be absolute, mode `0700` (no group or other bits) and owned by the effective UID. |
| Outbound HTTPS | Upstreams are TLS-only and verified against the system trust store. A private CA is added with `SSL_CERT_FILE` / `SSL_CERT_DIR`. |
| Loopback listeners | A provider or synthetic mode refuses any inference address that is not a numeric loopback address; the management and metrics listeners are loopback-only by construction. |
| No privileges | Nothing calls `setuid`, binds a privileged port or needs a capability. |

A read-only root filesystem is sufficient: the only writes are the journal
directory and standard output.

## Container image

`Dockerfile` builds two targets from one builder stage. Both final stages are
`gcr.io/distroless/static-debian12:nonroot`: no shell, no package manager, no
interpreter, no root account, and the system trust store.

```sh
docker build --target runtime   -t go-router:dev .   # inference node
docker build --target dashboard -t go-router-dashboard:dev .
```

`make image` builds the runtime target with version metadata from git.

### Running the inference node

The image's default user is `nonroot` (UID 65532). The journal volume must be
owned by the UID the container runs as, so prepare it on the host first:

```sh
sudo install -d -m 0700 -o 65532 -g 65532 /srv/go-router/journal
```

```sh
docker run --name go-router --read-only \
  --user 65532:65532 --cap-drop=ALL --security-opt=no-new-privileges \
  -v /srv/go-router/journal:/var/lib/go-router/journal \
  -e GO_ROUTER_GENERIC_CHAT_KEY \
  go-router:dev \
  -addr 127.0.0.1:20128 \
  -generic-chat-provider custom -generic-chat-models my-model \
  -generic-chat-base-url https://api.example.com/v1 \
  -generic-chat-journal /var/lib/go-router/journal
```

Points that matter:

- **No published port.** A provider or synthetic mode accepts only a numeric
  loopback inference address, so `-p` cannot expose it. Share the host network
  namespace (`--network host`, Linux only) or run a client sidecar with
  `--network container:go-router`. Loopback is not authentication: put an
  authenticated front end in front of the node rather than widening the bind.
- **Secrets at run time only.** Pass them with `-e NAME` (from the environment)
  or `--env-file`. Never use `--build-arg` for a credential and never bake one
  into a layer; `.dockerignore` keeps `*.pem`, `*.key`, `.env*` and database
  files out of the build context.
- **Read-only root filesystem.** `--read-only` works because the journal is the
  only writable path. The image needs no `/tmp`.
- **Drain.** SIGTERM stops reloads, withdraws readiness, refuses new requests and
  shuts every listener down concurrently within `-drain-timeout` (10s by
  default), then exits. Keep `docker stop -t` (or the orchestrator's grace
  period) above that deadline.
- **Metrics and pprof.** `-metrics-addr` must be a numeric loopback address, so
  it is reachable only from inside the namespace. `-pprof` is off by default and
  exposes process memory to whoever can reach the metrics listener; enable it
  only for a bounded debugging window.
- **Non-public upstreams are refused.** An operator-supplied base URL must
  resolve only to public addresses. `-allow-private-upstreams` exists for local
  development and tests; do not set it in a deployment.
- **Ingress authentication is opt-in.** Set `GO_ROUTER_INGRESS_KEYS` or
  `GO_ROUTER_INGRESS_KEYS_FILE` to require `Authorization: Bearer <key>` on
  every inference route; the probes stay open. Without keys the listener is
  unauthenticated, and a non-loopback bind logs a warning. See
  [`docs/ingress-auth.md`](ingress-auth.md).
- **A request rate limit is opt-in.** `-ingress-rate-limit` (requests per
  second) and `-ingress-rate-burst` bound one token bucket per inference
  listener; the probes stay open and a refused request never reaches handler
  state. Without a rate the listener is unlimited. See
  [`docs/rate-limits.md`](rate-limits.md).

### Verifying an image

`scripts/smoke-container.py` builds the runtime target and proves, against a
real container: the image declares a non-root user, the running process has no
UID 0, the root filesystem is read-only, the runtime has no shell, the journal
lives on a mounted volume owned by the runtime UID, a generic Chat request
completes against a local TLS upstream with exactly one upstream request, no log
or response discloses the credential or the request body, and SIGTERM drains and
exits 0. It skips when docker is unavailable unless
`GO_ROUTER_REQUIRE_CONTAINER=1`, which CI sets.

## systemd

`deploy/systemd/go-router.service` and `deploy/systemd/go-router.env.example`
are examples to copy, not files to enable blindly.

```sh
sudo useradd --system --no-create-home --shell /usr/sbin/nologin go-router
sudo install -m 0755 bin/go-router /usr/local/bin/go-router
sudo install -d -m 0750 -o root -g go-router /etc/go-router
sudo install -m 0640 -o root -g go-router deploy/systemd/go-router.env.example /etc/go-router/go-router.env
sudo install -m 0644 deploy/systemd/go-router.service /etc/systemd/system/go-router.service
sudo systemctl daemon-reload
sudo systemctl enable --now go-router
```

- `StateDirectory=go-router` with `StateDirectoryMode=0700` creates
  `/var/lib/go-router` owned by the service user, which is exactly what the
  journal requires. No other path is writable: `ProtectSystem=strict` plus
  `ReadWritePaths=/var/lib/go-router`.
- Fill `/etc/go-router/go-router.env` with variable names only, then add the
  serving-mode flags to `ExecStart`. The example file keeps every line commented
  out so copying it cannot change a running node.
- `ExecReload=/bin/kill -HUP $MAINPID` reloads `-config`. A rejected reload
  keeps the accepted snapshot serving.
- `TimeoutStopSec=20` is above the default 10s drain deadline; keep it above
  `-drain-timeout` if you raise that flag.
- The hardening block removes capabilities, restricts address families and
  system calls, and hides the rest of the host. `MemoryDenyWriteExecute=yes` is
  safe because the binary is static Go with no JIT.

## Not covered here

Image signing, SBOM generation and a release pipeline are M5 work
(`docs/roadmap/M5-dashboard-release.md`). This document covers building and
running an image, not publishing one.
