//go:build linux

package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Exercise the actual stock executable; send only pre-dispatch requests here.
// Positive TLS relay is separately covered with a test-only dialer in singlepilot.
func TestXAIResponsesStockExecutable(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "go-router")
	if out, e := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", bin, ".").CombinedOutput(); e != nil {
		t.Fatalf("build: %s %v", out, e)
	}
	journal := filepath.Join(dir, "journal")
	if err := os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	if out, e := exec.Command(bin, "-init-provider-journal", journal).CombinedOutput(); e != nil {
		t.Fatalf("init: %s %v", out, e)
	}
	records := filepath.Join(journal, "dispatch-intents.v1")
	original, e := os.ReadFile(records)
	if e != nil {
		t.Fatal(e)
	}
	const cred = "synthetic-router-key"
	env := []string{"GO_ROUTER_XAI_CHAT_KEY=" + cred}
	for _, tc := range []struct {
		name string
		args []string
		env  []string
	}{
		{"missing-xai", []string{"-xai-responses", "-generic-chat-journal", journal}, env},
		{"missing-key", []string{"-xai-responses", "-xai-chat-models", "grok-4.7", "-generic-chat-journal", journal}, []string{}},
		{"public-listener", []string{"-addr", "0.0.0.0:62127", "-xai-responses", "-xai-chat-models", "grok-4.7", "-generic-chat-journal", journal}, env},
		{"mixed-embeddings", []string{"-xai-responses", "-xai-chat-models", "grok-4.7", "-generic-chat-journal", journal, "-embeddings-provider", "test"}, env},
		{"no-journal", []string{"-xai-responses", "-xai-chat-models", "grok-4.7"}, env},
	} {
		t.Run("startup/"+tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, tc.args...)
			cmd.Env = tc.env
			out, e := cmd.CombinedOutput()
			if e == nil || ctx.Err() != nil || strings.Contains(string(out), cred) {
				t.Fatal("invalid startup did not fail closed")
			}
		})
	}
	for _, on := range []bool{false, true} {
		name := "disabled"
		if on {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			l, e := net.Listen("tcp4", "127.0.0.1:0")
			if e != nil {
				t.Fatal(e)
			}
			addr := l.Addr().String()
			l.Close()
			args := []string{"-addr", addr, "-xai-chat-models", "grok-4.7", "-generic-chat-journal", journal}
			if on {
				args = append(args, "-xai-responses")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Env = env
			if e = cmd.Start(); e != nil {
				t.Fatal(e)
			}
			defer func() { cancel(); cmd.Wait() }()
			client := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: time.Second}
			base := "http://" + addr
			deadline := time.Now().Add(4 * time.Second)
			for {
				r, e := client.Get(base + "/readyz")
				if e == nil {
					r.Body.Close()
					if r.StatusCode == 200 {
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("not ready")
				}
				time.Sleep(10 * time.Millisecond)
			}
			for _, tc := range []struct {
				method, body, origin, host string
				code                       int
			}{
				{"GET", "", "", "", 405},
				{"POST", `{"model":"xai/not-listed","input":"X"}`, "", "", 404},
				{"POST", `{"model":"xai/not-listed","input":"X","parallel_tool_calls":false}`, "", "", 404},
				{"POST", `{"model":"xai/grok-4.7","input":"X","parallel_tool_calls":true}`, "", "", 400},
				{"POST", `{"model":"xai/grok-4.7","input":"X","parallel_tool_calls":null}`, "", "", 400},
				{"POST", `{"model":"xai/grok-4.7","input":"X","parallel_tool_calls":"false"}`, "", "", 400},
				{"POST", `{"model":"xai/grok-4.7","input":"X","parallel_tool_calls":false,"parallel_tool_calls":false}`, "", "", 400},
				{"POST", `{"model":"xai/grok-4.7","input":"X","tools":[]}`, "", "", 400},
				{"POST", `{"model":"xai/grok-4.7","input":[{"type":"function_call_output","call_id":"missing","output":"fixture"}]}`, "", "", 400},
				{"POST", `{"model":"xai/not-listed","input":"X","tools":[{"type":"function","name":"weather"}],"tool_choice":"required"}`, "", "", 404},
				{"POST", `{"model":"xai/grok-4.7","input":"X"}`, "http://untrusted.invalid", "", 403},
				{"POST", `{"model":"xai/grok-4.7","input":"X"}`, "", "foreign.invalid", 403},
			} {
				// Without the legacy text-Responses adapter the general
				// converter is available. Keep process tests pre-dispatch.
				if !on && tc.code == 400 {
					tc.body = `{"model":"xai/not-listed","input":"X"}`
				}
				req, _ := http.NewRequest(tc.method, base+"/v1/responses", strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				if tc.origin != "" {
					req.Header.Set("Origin", tc.origin)
				}
				if tc.host != "" {
					req.Host = tc.host
				}
				r, e := client.Do(req)
				if e != nil {
					t.Fatal(e)
				}
				b, e := io.ReadAll(r.Body)
				r.Body.Close()
				want := tc.code
				if !on && want != 403 && want != 405 {
					want = 404
				}
				if r.StatusCode != want || e != nil || strings.Contains(string(b), cred) {
					t.Fatalf("%s: %d want %d", tc.method, r.StatusCode, want)
				}
			}
		})
	}
	b, e := os.ReadFile(records)
	if e != nil || string(b) != string(original) {
		t.Fatal("pre-dispatch request recorded an intent")
	}
}
