#!/usr/bin/env python3
"""Build the container image and prove it runs unprivileged and serves Chat.

The smoke asserts, against a real image and a real process:

* the image declares a non-root user and the running process has no UID 0;
* the root filesystem is read-only and the runtime has no shell;
* the dispatch journal lives on a mounted volume owned by the runtime UID;
* a generic Chat request completes against a local TLS upstream, the upstream
  sees exactly one request, and neither the container logs nor the response
  disclose the upstream credential or the request body;
* SIGTERM drains and the process exits 0 without a forced shutdown.

Set GO_ROUTER_REQUIRE_CONTAINER=1 to fail instead of skipping when docker is
unavailable; CI sets it so a skip can never be mistaken for a pass.
"""
import http.client
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import shutil
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import uuid

RUNTIME_UID = 65532
UPSTREAM_KEY = "fixture-upstream-key"
BODY_MARKER = "container-body-marker"

docker = shutil.which("docker")
if docker is None:
    if os.environ.get("GO_ROUTER_REQUIRE_CONTAINER") == "1":
        sys.exit("docker is required because GO_ROUTER_REQUIRE_CONTAINER=1")
    print("SKIP: docker is unavailable; the container smoke did not run")
    sys.exit(0)

repo = Path(__file__).resolve().parent.parent
tag = f"go-router:smoke-{uuid.uuid4().hex[:8]}"
name = f"go-router-smoke-{uuid.uuid4().hex[:8]}"


def run(args, **kwargs):
    return subprocess.run(args, check=True, capture_output=True, text=True, **kwargs)


def free_port():
    with socket.socket() as reserve:
        reserve.bind(("127.0.0.1", 0))
        return reserve.getsockname()[1]


def fail(message):
    print(f"FAIL: {message}", file=sys.stderr)
    try:
        logs = subprocess.run([docker, "logs", name], capture_output=True, text=True)
        print(logs.stdout[-4000:], file=sys.stderr)
        print(logs.stderr[-4000:], file=sys.stderr)
    except Exception:  # noqa: BLE001 - diagnostics only
        pass
    sys.exit(1)


with tempfile.TemporaryDirectory(prefix="go-router-container-") as tmp:
    root = Path(tmp)
    journal = root / "journal"
    journal.mkdir(mode=0o700)
    # The journal must be owned by the UID the process runs as. Prefer the
    # image's own non-root UID; without the privilege to chown, run as the
    # invoking unprivileged UID instead. Either way the process is not root.
    try:
        os.chown(journal, RUNTIME_UID, RUNTIME_UID)
        run_uid = run_gid = RUNTIME_UID
    except PermissionError:
        run_uid, run_gid = os.getuid(), os.getgid()
        if run_uid == 0:
            fail("cannot prepare an unprivileged journal volume as root")
    certs = root / "certs"
    certs.mkdir(mode=0o755)
    cert, key = root / "cert.pem", root / "key.pem"
    run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
         "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1",
         "-out", str(cert), "-keyout", str(key)])
    # Only the public certificate is mounted; the private key never leaves the host.
    (certs / "cert.pem").write_bytes(cert.read_bytes())
    os.chmod(certs / "cert.pem", 0o644)

    calls = []

    class Fixture(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            assert self.path == "/v1/chat/completions", self.path
            assert self.headers["Authorization"] == "Bearer " + UPSTREAM_KEY
            assert self.headers.get("Cookie") is None
            length = int(self.headers["Content-Length"])
            payload = json.loads(self.rfile.read(length))
            assert payload["model"] == "one", payload
            assert BODY_MARKER in json.dumps(payload)
            calls.append(payload["model"])
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"object":"chat.completion","choices":[{"index":0,'
                             b'"message":{"role":"assistant","content":"container-fixture"},'
                             b'"finish_reason":"stop"}]}')

    peer = ThreadingHTTPServer(("127.0.0.1", 0), Fixture)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(cert, key)
    peer.socket = tls.wrap_socket(peer.socket, server_side=True)
    threading.Thread(target=peer.serve_forever, daemon=True).start()

    try:
        build = [docker, "build", "--target", "runtime", "-t", tag, "."]
        try:
            commit = run(["git", "rev-parse", "--short", "HEAD"], cwd=repo).stdout.strip()
            build[2:2] = ["--build-arg", f"COMMIT={commit}"]
        except Exception:  # noqa: BLE001 - metadata is optional
            pass
        run(build, cwd=repo)

        image_user = run([docker, "image", "inspect", "-f", "{{.Config.User}}", tag]).stdout.strip()
        if image_user in ("", "root", "0", "0:0"):
            fail(f"image declares a privileged user: {image_user!r}")

        # The journal is initialized by the same unprivileged runtime, on the
        # mounted volume, with no network and a read-only root filesystem.
        run([docker, "run", "--rm", "--network", "none", "--read-only",
             "--user", f"{run_uid}:{run_gid}", "--cap-drop=ALL",
             "--security-opt", "no-new-privileges",
             "-v", f"{journal}:/var/lib/go-router/journal",
             tag, "-init-provider-journal", "/var/lib/go-router/journal"])
        if not (journal / "dispatch-intents.v1").is_file():
            fail("journal was not created on the mounted volume")

        port = free_port()
        run([docker, "run", "-d", "--name", name, "--network", "host", "--read-only",
             "--user", f"{run_uid}:{run_gid}", "--cap-drop=ALL",
             "--security-opt", "no-new-privileges",
             "-v", f"{journal}:/var/lib/go-router/journal",
             "-v", f"{certs}:/certs:ro",
             "-e", "SSL_CERT_FILE=/certs/cert.pem", "-e", "SSL_CERT_DIR=/certs",
             "-e", f"GO_ROUTER_GENERIC_CHAT_KEY={UPSTREAM_KEY}",
             tag, "-addr", f"127.0.0.1:{port}", "-generic-chat-provider", "custom",
             "-generic-chat-models", "one", "-generic-chat-journal", "/var/lib/go-router/journal",
             "-generic-chat-base-url", f"https://127.0.0.1:{peer.server_port}/v1",
             "-allow-private-upstreams"])

        if run([docker, "inspect", "-f", "{{.HostConfig.ReadonlyRootfs}}", name]).stdout.strip() != "true":
            fail("container root filesystem is writable")
        if run([docker, "inspect", "-f", "{{.HostConfig.NetworkMode}}", name]).stdout.strip() != "host":
            fail("container is not using the host network namespace")

        pid = int(run([docker, "inspect", "-f", "{{.State.Pid}}", name]).stdout.strip())
        status = Path(f"/proc/{pid}/status")
        if status.is_file():
            uids = [line for line in status.read_text().splitlines() if line.startswith("Uid:")][0].split()[1:]
            if "0" in uids:
                fail(f"container process runs with UID 0: {uids}")
            if uids[0] != str(run_uid):
                fail(f"container real UID is {uids[0]}, expected {run_uid}")
        else:
            top = run([docker, "top", name, "-o", "uid"]).stdout.split()
            if "0" in top[1:]:
                fail("container process runs with UID 0")

        # A minimal runtime has no shell to exec into.
        if subprocess.run([docker, "exec", name, "/bin/sh", "-c", "true"],
                          capture_output=True, text=True).returncode == 0:
            fail("the runtime image contains a shell")

        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
        body = json.dumps({"model": "custom/one",
                           "messages": [{"role": "user", "content": BODY_MARKER}]})
        conn.request("POST", "/v1/chat/completions", body,
                     {"Content-Type": "application/json", "Authorization": "Bearer client-key",
                      "Cookie": "foreign"})
        response = conn.getresponse()
        raw = response.read().decode()
        if response.status != 200 or "container-fixture" not in raw:
            fail(f"unexpected Chat response {response.status}: {raw[:400]}")
        if not response.getheader("X-Request-ID"):
            fail("response carries no request identifier")
        if UPSTREAM_KEY in raw or BODY_MARKER in raw:
            fail("response disclosed the credential or the request body")
        if len(calls) != 1:
            fail(f"upstream saw {len(calls)} requests, expected exactly one")

        logs = subprocess.run([docker, "logs", name], capture_output=True, text=True)
        combined = logs.stdout + logs.stderr
        for marker in (UPSTREAM_KEY, BODY_MARKER, "client-key", "foreign"):
            if marker in combined:
                fail(f"container logs disclosed {marker!r}")

        run([docker, "stop", "-t", "20", name])
        exit_code = run([docker, "inspect", "-f", "{{.State.ExitCode}}", name]).stdout.strip()
        if exit_code != "0":
            fail(f"container exited {exit_code} after SIGTERM")
        logs = subprocess.run([docker, "logs", name], capture_output=True, text=True)
        if '"drained"' not in logs.stdout or '"forced":false' not in logs.stdout:
            fail("container did not report an unforced drain")
        print("PASS: unprivileged read-only container served Chat and drained cleanly")
    finally:
        subprocess.run([docker, "rm", "-f", name], capture_output=True, text=True)
        subprocess.run([docker, "image", "rm", "-f", tag], capture_output=True, text=True)
        peer.shutdown()
