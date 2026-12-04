//go:build linux

package main

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func buildObservabilityBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "go-router")
	build := exec.CommandContext(t.Context(), filepath.Join(runtime.GOROOT(), "bin", "go"),
		"build", "-buildvcs=false", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

// observabilityAddresses reserves distinct loopback ports and holds them until
// every address is known, so the child cannot be given a port another listener
// already took.
func observabilityAddresses(t *testing.T, count int) []string {
	t.Helper()
	listeners := make([]net.Listener, 0, count)
	addrs := make([]string, 0, count)
	for range count {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, ln)
		addrs = append(addrs, ln.Addr().String())
	}
	for _, ln := range listeners {
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return addrs
}

func writeObservabilityTrust(t *testing.T, dir string, certs ...*x509.Certificate) (string, string) {
	t.Helper()
	var trust []byte
	for _, cert := range certs {
		trust = append(trust, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	file := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(file, trust, 0600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "no-certs")
	if err := os.Mkdir(empty, 0700); err != nil {
		t.Fatal(err)
	}
	return file, empty
}

func initObservabilityJournal(t *testing.T, bin, dir, flagName string) string {
	t.Helper()
	journal := filepath.Join(dir, "journal")
	if err := os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, flagName, journal).CombinedOutput(); err != nil {
		t.Fatalf("journal initialization: %v\n%s", err, out)
	}
	return journal
}

type observabilityNode struct {
	cmd     *exec.Cmd
	logs    *lockedBuffer
	done    chan struct{}
	waitErr error
	stopped bool
}

func startObservabilityNode(t *testing.T, bin string, args, env []string) *observabilityNode {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	logs := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	node := &observabilityNode{cmd: cmd, logs: logs, done: make(chan struct{})}
	go func() {
		node.waitErr = cmd.Wait()
		close(node.done)
	}()
	t.Cleanup(func() { node.stop(t) })
	return node
}

func (n *observabilityNode) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := n.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signal %v: %v\n%s", sig, err, n.logs.String())
	}
}

// stop terminates the node once and reports an unclean exit.
func (n *observabilityNode) stop(t *testing.T) {
	t.Helper()
	if n.stopped {
		return
	}
	n.stopped = true
	_ = n.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-n.done:
		if n.waitErr != nil {
			t.Errorf("node exited with %v\n%s", n.waitErr, n.logs.String())
		}
	case <-time.After(15 * time.Second):
		_ = n.cmd.Process.Kill()
		<-n.done
		t.Errorf("node did not stop within the drain deadline\n%s", n.logs.String())
	}
}

func observabilityGet(t *testing.T, client *http.Client, url string) (int, string, http.Header, error) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(body), resp.Header, err
}

func waitObservabilityStatus(t *testing.T, client *http.Client, url string, want int, within time.Duration) (string, http.Header) {
	t.Helper()
	deadline := time.Now().Add(within)
	var lastStatus int
	var lastErr error
	for time.Now().Before(deadline) {
		status, body, header, err := observabilityGet(t, client, url)
		if err == nil && status == want {
			return body, header
		}
		lastStatus, lastErr = status, err
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s never answered %d (last status %d, err %v)", url, want, lastStatus, lastErr)
	return "", nil
}

// hasSample reports whether the exposition contains exactly this sample line.
// A substring test is not enough: "# HELP go_router_draining 1 while ..."
// contains "go_router_draining 1" before the gauge has ever been drained.
func hasSample(scraped, sample string) bool {
	for _, line := range strings.Split(scraped, "\n") {
		if strings.TrimSpace(line) == sample {
			return true
		}
	}
	return false
}

func waitObservabilityMetric(t *testing.T, client *http.Client, base, want string, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	var body string
	for time.Now().Before(deadline) {
		status, scraped, _, err := observabilityGet(t, client, base+"/metrics")
		if err == nil && status == http.StatusOK {
			body = scraped
			if hasSample(scraped, want) {
				return scraped
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("metric sample %q never appeared:\n%s", want, body)
	return body
}

// requireStructuredLogs proves every JSON log line parses and that the required
// keys appear in at least one line.
func requireStructuredLogs(t *testing.T, logs string, keys ...string) {
	t.Helper()
	seen := make(map[string]bool)
	for _, line := range strings.Split(logs, "\n") {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line is not JSON: %v (%s)", err, line)
		}
		for key := range record {
			seen[key] = true
		}
	}
	for _, key := range keys {
		if !seen[key] {
			t.Errorf("no structured log line carried %q:\n%s", key, logs)
		}
	}
}

func TestObservabilityMetricsAndLogHygiene(t *testing.T) {
	const (
		credential   = "fixture-key"
		bodyMarker   = "log-hygiene-body-marker"
		headerMarker = "log-hygiene-header-marker"
	)
	bin := buildObservabilityBinary(t)
	dir := t.TempDir()
	journal := initObservabilityJournal(t, bin, dir, "-init-generic-chat-journal")

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" ||
			r.Header.Get("Authorization") != "Bearer "+credential {
			t.Error("unexpected upstream request shape or credential")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()

	trust, emptyTrust := writeObservabilityTrust(t, dir, upstream.Certificate())
	addrs := observabilityAddresses(t, 2)
	node := startObservabilityNode(t, bin,
		[]string{
			"-addr", addrs[0],
			"-generic-chat-provider", "custom",
			"-generic-chat-base-url", upstream.URL + "/v1",
			"-allow-private-upstreams",
			"-generic-chat-models", "one",
			"-generic-chat-journal", journal,
			"-metrics-addr", addrs[1],
			"-drain-timeout", "8s",
		},
		[]string{
			"GO_ROUTER_GENERIC_CHAT_KEY=" + credential,
			"SSL_CERT_FILE=" + trust,
			"SSL_CERT_DIR=" + emptyTrust,
		})

	client := &http.Client{Timeout: 10 * time.Second}
	gateway, metrics := "http://"+addrs[0], "http://"+addrs[1]
	waitObservabilityStatus(t, client, gateway+"/readyz", http.StatusOK, 5*time.Second)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, gateway+"/v1/chat/completions",
		strings.NewReader(`{"model":"custom/one","messages":[{"role":"user","content":"`+bodyMarker+`"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+headerMarker)
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("chat request: %v\n%s", err, node.logs.String())
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"content":"ok"`) {
		t.Fatalf("chat response = HTTP %d %q err %v\n%s", response.StatusCode, body, err, node.logs.String())
	}
	requestID := response.Header.Get("X-Request-ID")
	if len(requestID) != 32 {
		t.Fatalf("X-Request-ID = %q", requestID)
	}
	for _, marker := range []string{bodyMarker, headerMarker, credential} {
		if strings.Contains(string(body), marker) {
			t.Errorf("the response leaked %q: %s", marker, body)
		}
	}

	scraped := waitObservabilityMetric(t, client, metrics, `go_router_attempts_total{provider="custom",execution="EXECUTED"} 1`, 5*time.Second)
	for _, want := range []string{
		`go_router_requests_total{listener="inference",method="POST",route="/v1/chat/completions",status="2xx"} 1`,
		`go_router_request_bytes_total{listener="inference",route="/v1/chat/completions"} `,
		`go_router_response_bytes_total{listener="inference",route="/v1/chat/completions"} `,
		`go_router_attempts_started_total{provider="custom"} 1`,
		`go_router_attempt_duration_seconds_count{provider="custom"} 1`,
		`go_router_upstream_responses_total{provider="custom",class="2xx"} 1`,
		`go_router_provider_health{provider="custom"} 1`,
		`go_router_ready 1`,
		`go_router_draining 0`,
		`go_router_inflight_requests{listener="inference"} 0`,
		`go_router_metrics_series_dropped_total 0`,
		`go_router_metrics_misuse_total 0`,
		`go_router_build_info{`,
	} {
		if !strings.Contains(scraped, want) {
			t.Errorf("exposition is missing %q:\n%s", want, scraped)
		}
	}
	if strings.Contains(scraped, "go_router_sse_streams_total{") {
		t.Errorf("a JSON response was counted as a stream:\n%s", scraped)
	}

	// The metrics listener serves the exposition and nothing else.
	for _, path := range []string{"/admin/v1/status", "/v1/models", "/healthz", "/readyz", "/debug/pprof/"} {
		status, _, _, err := observabilityGet(t, client, metrics+path)
		if err != nil || status != http.StatusNotFound {
			t.Errorf("metrics listener %s = HTTP %d err %v, want 404", path, status, err)
		}
	}

	for _, marker := range []string{bodyMarker, headerMarker, credential} {
		if strings.Contains(scraped, marker) {
			t.Errorf("the exposition leaked %q:\n%s", marker, scraped)
		}
	}

	logs := node.logs.String()
	for _, marker := range []string{bodyMarker, headerMarker, credential} {
		if strings.Contains(logs, marker) {
			t.Errorf("logs leaked %q:\n%s", marker, logs)
		}
	}
	requireStructuredLogs(t, logs, "request_id", "attempt_id", "execution", "route", "status")

	// The access log, the attempt log and the durable intent all carry the same
	// request identifier, and the attempt keeps its own identifier.
	accessID, attemptID := "", ""
	for _, line := range strings.Split(logs, "\n") {
		var record struct {
			Msg       string `json:"msg"`
			RequestID string `json:"request_id"`
			AttemptID string `json:"attempt_id"`
		}
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		switch record.Msg {
		case "http request":
			if record.RequestID == requestID {
				accessID = record.RequestID
			}
		case "dispatch attempt":
			if record.RequestID == requestID {
				attemptID = record.AttemptID
			}
		}
	}
	if accessID == "" || attemptID == "" {
		t.Fatalf("request %q was not correlated: access %q attempt %q\n%s", requestID, accessID, attemptID, logs)
	}
	if attemptID == requestID {
		t.Errorf("the attempt reused the request identifier: %q", attemptID)
	}
	records, err := os.ReadFile(filepath.Join(journal, "dispatch-intents.v1"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(records), `"request_id":"`+requestID+`"`) ||
		!strings.Contains(string(records), `"attempt_id":"`+attemptID+`"`) {
		t.Errorf("the durable intent did not carry the correlated identifiers:\n%s", records)
	}
	if strings.Contains(string(records), bodyMarker) {
		t.Errorf("the journal stored the request body: %s", records)
	}
}

func TestDrainDoesNotTruncateAnInFlightResponse(t *testing.T) {
	const credential = "fixture-key"
	const firstFrame = "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"one\"}}]}\n\n"
	const secondFrame = "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"two\"}}]}\n\n"
	const terminalFrame = "data: [DONE]\n\n"

	bin := buildObservabilityBinary(t)
	dir := t.TempDir()
	journal := initObservabilityJournal(t, bin, dir, "-init-generic-chat-journal")

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream cannot flush")
			return
		}
		_, _ = io.WriteString(w, firstFrame)
		flusher.Flush()
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		case <-time.After(20 * time.Second):
			t.Error("the drain test never released the upstream")
			return
		}
		_, _ = io.WriteString(w, secondFrame)
		flusher.Flush()
		_, _ = io.WriteString(w, terminalFrame)
		flusher.Flush()
	}))
	defer upstream.Close()

	trust, emptyTrust := writeObservabilityTrust(t, dir, upstream.Certificate())
	addrs := observabilityAddresses(t, 2)
	node := startObservabilityNode(t, bin,
		[]string{
			"-addr", addrs[0],
			"-generic-chat-provider", "custom",
			"-generic-chat-base-url", upstream.URL + "/v1",
			"-allow-private-upstreams",
			"-generic-chat-models", "one",
			"-generic-chat-journal", journal,
			"-metrics-addr", addrs[1],
			"-drain-timeout", "15s",
		},
		[]string{
			"GO_ROUTER_GENERIC_CHAT_KEY=" + credential,
			"SSL_CERT_FILE=" + trust,
			"SSL_CERT_DIR=" + emptyTrust,
		})

	client := &http.Client{Timeout: 30 * time.Second}
	gateway, metrics := "http://"+addrs[0], "http://"+addrs[1]
	waitObservabilityStatus(t, client, gateway+"/readyz", http.StatusOK, 5*time.Second)

	type streamed struct {
		status int
		body   string
		err    error
	}
	results := make(chan streamed, 1)
	go func() {
		request, err := http.NewRequest(http.MethodPost, gateway+"/v1/chat/completions",
			strings.NewReader(`{"model":"custom/one","stream":true}`))
		if err != nil {
			results <- streamed{err: err}
			return
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			results <- streamed{err: err}
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		results <- streamed{status: response.StatusCode, body: string(body), err: err}
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatalf("the upstream never received the streaming request\n%s", node.logs.String())
	}

	// Begin the drain while the response is still in flight.
	node.signal(t, syscall.SIGTERM)
	scraped := waitObservabilityMetric(t, client, metrics, "go_router_draining 1", 5*time.Second)
	if !hasSample(scraped, "go_router_ready 0") {
		t.Errorf("readiness was not withdrawn during the drain:\n%s", scraped)
	}

	// New work is refused: either the listener is already closed or the drain
	// gate answers 503. It must never be served.
	refused, err := http.NewRequest(http.MethodPost, gateway+"/v1/chat/completions",
		strings.NewReader(`{"model":"custom/one"}`))
	if err != nil {
		t.Fatal(err)
	}
	refused.Header.Set("Content-Type", "application/json")
	if response, err := client.Do(refused); err == nil {
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode == http.StatusOK {
			t.Fatalf("the node served new work while draining: %s", body)
		}
	}

	close(release)
	select {
	case result := <-results:
		if result.err != nil {
			t.Fatalf("in-flight response failed: %v\n%s", result.err, node.logs.String())
		}
		if result.status != http.StatusOK {
			t.Fatalf("in-flight status = %d\n%s", result.status, node.logs.String())
		}
		if result.body != firstFrame+secondFrame+terminalFrame {
			t.Fatalf("in-flight response was truncated:\n%q\n%s", result.body, node.logs.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("in-flight response never completed\n%s", node.logs.String())
	}

	// The process must exit cleanly, and the drain must not have been forced.
	select {
	case <-node.done:
		node.stopped = true
		if node.waitErr != nil {
			t.Fatalf("node exited with %v\n%s", node.waitErr, node.logs.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("node did not exit after the response completed\n%s", node.logs.String())
	}
	logs := node.logs.String()
	if !strings.Contains(logs, `"drained"`) || !strings.Contains(logs, `"forced":false`) {
		t.Errorf("the drain was not reported as unforced:\n%s", logs)
	}
}

func TestReadinessFollowsProviderConfiguration(t *testing.T) {
	bin := buildObservabilityBinary(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	journal := initObservabilityJournal(t, bin, dir, "-init-synthetic-journal")
	config := filepath.Join(dir, "config.json")
	client := &http.Client{Timeout: 10 * time.Second}

	const routable = `{"schema_version":1,"revision":"r1","providers":[{"id":"fx","transport":"synthetic-http","models":[{"id":"demo/chat","aliases":["alias"]}]}]}`
	const empty = `{"schema_version":1,"revision":"r0","providers":[]}`
	writeConfigFixture(t, config, empty)

	// A published snapshot with no routable provider is not ready.
	addrs := observabilityAddresses(t, 2)
	node := startObservabilityNode(t, bin,
		[]string{"-addr", addrs[0], "-synthetic-journal", journal, "-config", config, "-metrics-addr", addrs[1]},
		[]string{})
	gateway, metrics := "http://"+addrs[0], "http://"+addrs[1]
	waitObservabilityStatus(t, client, gateway+"/healthz", http.StatusOK, 5*time.Second)
	body, header := waitObservabilityStatus(t, client, gateway+"/readyz", http.StatusServiceUnavailable, 5*time.Second)
	if strings.TrimSpace(body) != `{"ready":false}` {
		t.Errorf("unready body = %q", body)
	}
	if header.Get("X-Go-Router-Readiness-Reason") == "" {
		t.Error("unready response carried no reason")
	}
	if scraped := waitObservabilityMetric(t, client, metrics, "go_router_ready 0", 5*time.Second); !hasSample(scraped, "go_router_ready 0") {
		t.Errorf("readiness metric = %s", scraped)
	}
	node.stop(t)

	// A routable provider configuration is ready, and a rejected reload keeps
	// serving the accepted snapshot.
	writeConfigFixture(t, config, routable)
	addrs = observabilityAddresses(t, 2)
	node = startObservabilityNode(t, bin,
		[]string{"-addr", addrs[0], "-synthetic-journal", journal, "-config", config, "-metrics-addr", addrs[1]},
		[]string{})
	gateway, metrics = "http://"+addrs[0], "http://"+addrs[1]
	waitObservabilityStatus(t, client, gateway+"/readyz", http.StatusOK, 5*time.Second)
	waitObservabilityMetric(t, client, metrics, "go_router_ready 1", 5*time.Second)

	writeConfigFixture(t, config, `{"revision":"broken",`)
	node.signal(t, syscall.SIGHUP)
	waitObservabilityMetric(t, client, metrics, `go_router_config_reloads_total{result="rejected"} 1`, 5*time.Second)
	if status, _, _, err := observabilityGet(t, client, gateway+"/readyz"); err != nil || status != http.StatusOK {
		t.Errorf("a rejected reload made the node unready: HTTP %d err %v", status, err)
	}
	node.stop(t)

	// An invalid provider configuration is refused at startup: the node never
	// claims readiness it cannot prove.
	writeConfigFixture(t, config, `{"revision":"broken",`)
	addrs = observabilityAddresses(t, 2)
	invalid := exec.Command(bin, "-addr", addrs[0], "-synthetic-journal", journal, "-config", config, "-metrics-addr", addrs[1])
	invalid.Env = []string{}
	if out, err := invalid.CombinedOutput(); err == nil || !strings.Contains(string(out), "invalid node configuration") {
		t.Errorf("invalid configuration was accepted: err %v out %s", err, out)
	}

	// Without any provider configuration the node is alive but never ready.
	addrs = observabilityAddresses(t, 2)
	node = startObservabilityNode(t, bin, []string{"-addr", addrs[0], "-metrics-addr", addrs[1]}, []string{})
	waitObservabilityStatus(t, client, "http://"+addrs[0]+"/healthz", http.StatusOK, 5*time.Second)
	waitObservabilityStatus(t, client, "http://"+addrs[0]+"/readyz", http.StatusServiceUnavailable, 5*time.Second)
	waitObservabilityMetric(t, client, "http://"+addrs[1], "go_router_ready 0", 5*time.Second)
	node.stop(t)
}

func TestMetricsListenerConfigurationIsRefused(t *testing.T) {
	bin := buildObservabilityBinary(t)
	addrs := observabilityAddresses(t, 1)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"public address", []string{"-addr", addrs[0], "-metrics-addr", "0.0.0.0:20199"}, "invalid metrics listener configuration"},
		{"hostname", []string{"-addr", addrs[0], "-metrics-addr", "localhost:20199"}, "invalid metrics listener configuration"},
		{"zero port", []string{"-addr", addrs[0], "-metrics-addr", "127.0.0.1:0"}, "invalid metrics listener configuration"},
		{"reused inference port", []string{"-addr", addrs[0], "-metrics-addr", addrs[0]}, "must not reuse the inference port"},
		{"pprof without listener", []string{"-addr", addrs[0], "-pprof"}, "pprof requires the metrics listener"},
		{"unbounded drain", []string{"-addr", addrs[0], "-drain-timeout", "0s"}, "drain timeout must be between 1s and 10m"},
	} {
		cmd := exec.Command(bin, tc.args...)
		cmd.Env = []string{}
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), tc.want) {
			t.Errorf("%s: err %v out %s, want %q", tc.name, err, out, tc.want)
		}
	}
}

func TestDrainDeadlineIsEnforcedAndReported(t *testing.T) {
	const credential = "fixture-key"
	const firstFrame = "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"one\"}}]}\n\n"

	bin := buildObservabilityBinary(t)
	dir := t.TempDir()
	journal := initObservabilityJournal(t, bin, dir, "-init-generic-chat-journal")

	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var once sync.Once
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, firstFrame)
		if flusher != nil {
			flusher.Flush()
		}
		once.Do(func() { close(started) })
		// Never finish: the drain deadline is the only thing that can end this.
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()

	trust, emptyTrust := writeObservabilityTrust(t, dir, upstream.Certificate())
	addrs := observabilityAddresses(t, 2)
	node := startObservabilityNode(t, bin,
		[]string{
			"-addr", addrs[0],
			"-generic-chat-provider", "custom",
			"-generic-chat-base-url", upstream.URL + "/v1",
			"-allow-private-upstreams",
			"-generic-chat-models", "one",
			"-generic-chat-journal", journal,
			"-metrics-addr", addrs[1],
			"-drain-timeout", "1s",
		},
		[]string{
			"GO_ROUTER_GENERIC_CHAT_KEY=" + credential,
			"SSL_CERT_FILE=" + trust,
			"SSL_CERT_DIR=" + emptyTrust,
		})

	client := &http.Client{Timeout: 30 * time.Second}
	gateway := "http://" + addrs[0]
	waitObservabilityStatus(t, client, gateway+"/readyz", http.StatusOK, 5*time.Second)

	done := make(chan struct{})
	go func() {
		defer close(done)
		request, err := http.NewRequest(http.MethodPost, gateway+"/v1/chat/completions",
			strings.NewReader(`{"model":"custom/one","stream":true}`))
		if err != nil {
			return
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			return
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatalf("the upstream never received the streaming request\n%s", node.logs.String())
	}

	node.signal(t, syscall.SIGTERM)
	select {
	case <-node.done:
		node.stopped = true
		if node.waitErr == nil {
			t.Fatalf("a forced drain exited cleanly\n%s", node.logs.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the drain deadline was not enforced\n%s", node.logs.String())
	}
	<-done
	logs := node.logs.String()
	if !strings.Contains(logs, `"drained"`) || !strings.Contains(logs, `"forced":true`) {
		t.Errorf("a forced drain was not reported:\n%s", logs)
	}
}
