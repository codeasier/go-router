//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

func TestGenericResponsesStockExecutable(t *testing.T) {
	limit := 32
	if raw, set := os.LookupEnv("GO_ROUTER_ACCEPTANCE_CONCURRENCY"); set {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 2048 {
			t.Fatal("acceptance concurrency must be 1-2048")
		}
	}
	const key = "synthetic-responses-credential"
	const reply = `{"id":"resp_fixture","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture-answer"}]}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`
	const created = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_fixture\",\"object\":\"response\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "go-router")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	journal := filepath.Join(tmp, "journal")
	if err := os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, "-init-provider-journal", journal).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	var calls atomic.Int32
	entered, canceled := make(chan struct{}, limit), make(chan struct{}, limit)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		body, err := io.ReadAll(r.Body)
		var fields map[string]json.RawMessage
		if err != nil || json.Unmarshal(body, &fields) != nil || fields["input"] == nil || fields["messages"] != nil || string(fields["model"]) != `"fixture"` || r.URL.RequestURI() != "/custom/v2/responses" || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("Cookie") != "" || r.Header.Get("X-Tenant") != "bound-connection" {
			t.Error("wrong native Responses request or connection binding")
			w.WriteHeader(400)
			return
		}
		data, err := os.ReadFile(filepath.Join(journal, "dispatch-intents.v1"))
		if err != nil || len(journalIntentLines(t, data)) < int(n)+1 || bytes.Contains(data, []byte(key)) {
			t.Error("request reached upstream without its durable intent")
		}
		if bytes.Contains(body, []byte("reject-fixture")) {
			w.WriteHeader(429)
			io.WriteString(w, `{"error":"private diagnostic"}`)
			return
		}
		if bytes.Contains(body, []byte("truncated-fixture")) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"response"`)
			return
		}
		if bytes.Contains(body, []byte("hold-fixture")) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, created)
			w.(http.Flusher).Flush()
			entered <- struct{}{}
			select {
			case <-r.Context().Done():
				canceled <- struct{}{}
			case <-time.After(30 * time.Second):
				t.Error("held upstream was not canceled")
			}
			return
		}
		if string(fields["stream"]) == "true" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, created+"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"fixture-answer\",\"output_index\":0,\"content_index\":0}\n\n"+
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":"+reply+"}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	defer origin.Close()
	cert := filepath.Join(tmp, "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{"SSL_CERT_FILE=" + cert, "SSL_CERT_DIR=" + tmp, "GO_ROUTER_GENERIC_CHAT_KEY=" + key, `GO_ROUTER_GENERIC_CHAT_HEADERS_JSON={"X-Tenant":"bound-connection"}`}
	args := []string{"-generic-chat-provider", "custom", "-generic-chat-models", "fixture", "-generic-chat-base-url", origin.URL + "/custom/v2", "-generic-chat-protocol", "responses", "-generic-chat-journal", journal, "-chat-max-in-flight", strconv.Itoa(limit), "-allow-private-upstreams"}
	for _, extra := range [][]string{{"-generic-chat-protocol", ""}, {"-generic-chat-protocol", "auto"}, {"-generic-chat-protocol", "messages"}, {"-chat-max-in-flight", "0"}, {"-chat-max-in-flight", "16385"}} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		cmd := exec.CommandContext(ctx, bin, append(append([]string{"-addr", "127.0.0.1:20199"}, args...), extra...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		timedOut := ctx.Err() != nil
		cancel()
		if err == nil || timedOut || bytes.Contains(out, []byte(key)) || calls.Load() != 0 {
			t.Fatal("invalid startup did not fail before dispatch")
		}
	}
	base, stop := startVolceCoexist(t, bin, args, env)
	defer stop()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 20 * time.Second}
	defer client.CloseIdleConnections()
	do := func(ctx context.Context, path, body string) (*http.Response, error) {
		r, err := http.NewRequestWithContext(ctx, "POST", base+path, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Cookie", "ingress-only")
		r.Header.Set("X-Tenant", "untrusted-client")
		return client.Do(r)
	}
	request := func(ctx context.Context, path, body string) *http.Response {
		t.Helper()
		resp, err := do(ctx, path, body)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			input := `"messages":[{"role":"user","content":"question"}],"max_tokens":64`
			if path == "/v1/responses" {
				input = `"input":"question"`
			}
			resp := request(t.Context(), path, fmt.Sprintf(`{"model":"custom/fixture","stream":%v,%s}`, stream, input))
			data, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != 200 || !bytes.Contains(data, []byte("fixture-answer")) || !bytes.Contains(data, []byte("usage")) {
				t.Fatalf("%s: HTTP %d %s (%v)", path, resp.StatusCode, data, err)
			}
		}
	}
	for _, failure := range []struct {
		input  string
		status int
	}{{"reject-fixture", 429}, {"truncated-fixture", 502}} {
		resp := request(t.Context(), "/v1/responses", fmt.Sprintf(`{"model":"custom/fixture","stream":false,"input":%q}`, failure.input))
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != failure.status {
			t.Fatal("incorrect failure response", resp.StatusCode)
		}
	}
	var bodies []io.ReadCloser
	var cancels []context.CancelFunc
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
		for _, body := range bodies {
			body.Close()
		}
	}()
	type heldResult struct {
		response *http.Response
		err      error
	}
	held := make(chan heldResult, limit)
	for i := 0; i < limit; i++ {
		ctx, cancel := context.WithCancel(t.Context())
		cancels = append(cancels, cancel)
		go func() {
			resp, err := do(ctx, "/v1/responses", `{"model":"custom/fixture","stream":true,"input":"hold-fixture"}`)
			held <- heldResult{resp, err}
		}()
	}
	for i := 0; i < limit; i++ {
		select {
		case result := <-held:
			if result.err != nil {
				t.Fatalf("held request: %v", result.err)
			}
			bodies = append(bodies, result.response.Body)
			if result.response.StatusCode != 200 {
				t.Fatal("configured admission bound rejected an available slot")
			}
		case <-time.After(20 * time.Second):
			t.Fatal("admitted streams did not start")
		}
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("missing held upstream")
		}
	}
	before := calls.Load()
	resp := request(t.Context(), "/v1/responses", `{"model":"custom/fixture","stream":false,"input":"over-capacity"}`)
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 503 || calls.Load() != before || !bytes.Contains(data, []byte("capacity")) {
		t.Fatal("overload dispatched or failed to reject")
	}
	for _, cancel := range cancels {
		cancel()
	}
	for _, body := range bodies {
		body.Close()
	}
	for i := 0; i < limit; i++ {
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("cancellation did not close upstream")
		}
	}
	stop()
	data, err := os.ReadFile(filepath.Join(journal, "dispatch-intents.v1"))
	if err != nil || len(journalIntentLines(t, data)) != limit+9 || bytes.Count(data, []byte("\n")) != 2*(limit+8)+1 || calls.Load() != int32(limit+8) || bytes.Contains(data, []byte(key)) {
		t.Fatal("wrong intent/dispatch count or credential in journal")
	}
	recovered, err := attemptlog.Open(journal)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	counts := map[attemptlog.Execution]int{}
	for _, row := range journalIntentLines(t, data)[1:] {
		_, raw, _ := bytes.Cut(row, []byte("\t"))
		var in attemptlog.Record
		if json.Unmarshal(raw, &in) != nil {
			t.Fatal("invalid intent")
		}
		final, found, err := recovered.Lookup(in.Intent.AttemptID)
		if err != nil || !found || final.Outcome == nil || final.Intent != in.Intent {
			t.Fatal("missing recovered outcome", err)
		}
		counts[final.Execution()]++
		if final.Execution() == attemptlog.Executed && (!final.Outcome.Complete || final.Outcome.Usage == nil || final.Outcome.Usage.InputTokens == nil || *final.Outcome.Usage.InputTokens != 2) {
			t.Fatal("lost validated completion/usage")
		}
		if final.Execution() == attemptlog.Unknown && (final.Outcome.Complete || final.Outcome.Usage != nil) {
			t.Fatal("invented outcome after interruption or rejection")
		}
		if err := recovered.RecordIntent(in.Intent); !errors.Is(err, attemptlog.ErrDuplicate) {
			t.Fatal("recovered intent authorized a replay")
		}
	}
	if counts[attemptlog.Executed] != 6 || counts[attemptlog.Unknown] != limit+2 {
		t.Fatal("wrong durable outcome counts", counts)
	}
	recovered.Close()
	_, stopRestarted := startVolceCoexist(t, bin, args, env)
	stopRestarted()
	if calls.Load() != int32(limit+8) {
		t.Fatal("restart replayed a stored attempt")
	}
}
