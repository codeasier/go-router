package main

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestOpenCodeGoPilotCLI(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("durable journal not available")
	}
	binary := filepath.Join(t.TempDir(), "router")
	if out, e := exec.Command("go", "build", "-buildvcs=false", "-o", binary, ".").CombinedOutput(); e != nil {
		t.Fatalf("build: %v %s", e, out)
	}
	dir := t.TempDir()
	if e := os.Chmod(dir, 0700); e != nil {
		t.Fatal(e)
	}
	if out, e := exec.Command(binary, "-init-generic-chat-journal", dir).CombinedOutput(); e != nil {
		t.Fatalf("init: %v %s", e, out)
	}
	const key = "oc-offline-fixture"
	const label = "acct-fixture-a"
	for _, tc := range []struct {
		name       string
		extra, env []string
		ok, listed bool
	}{
		{"key alone stays off", nil, []string{"GO_ROUTER_OPENCODE_GO_CHAT_KEY=" + key}, true, false},
		{"enabled", []string{"-opencode-go-chat-models", "kimi-k3,glm-5", "-opencode-go-chat-connection", label, "-generic-chat-journal", dir}, []string{"GO_ROUTER_OPENCODE_GO_CHAT_KEY=" + key}, true, true},
		{"explicit empty", []string{"-opencode-go-chat-models="}, nil, false, false},
		{"without connection", []string{"-opencode-go-chat-models", "glm-5", "-generic-chat-journal", dir}, nil, false, false},
		{"connection only", []string{"-opencode-go-chat-connection", label, "-generic-chat-journal", dir}, nil, false, false},
		{"missing key", []string{"-opencode-go-chat-models", "glm-5", "-opencode-go-chat-connection", label, "-generic-chat-journal", dir}, nil, false, false},
		{"no origin override", []string{"-generic-chat-provider", "opencode-go", "-generic-chat-base-url", "https://unused.invalid", "-generic-chat-models", "glm-5", "-generic-chat-journal", dir}, []string{"GO_ROUTER_GENERIC_CHAT_KEY=" + key}, false, false},
		{"reject unknown second model", []string{"-opencode-go-chat-models", "glm-5,omen-alpha", "-opencode-go-chat-connection", label, "-generic-chat-journal", dir}, []string{"GO_ROUTER_OPENCODE_GO_CHAT_KEY=" + key}, false, false},
		{"no shared generic proxy", []string{"-opencode-go-chat-models", "glm-5", "-opencode-go-chat-connection", label, "-generic-chat-journal", dir}, []string{"GO_ROUTER_OPENCODE_GO_CHAT_KEY=" + key, "GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL=https://unused.invalid"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, e := net.Listen("tcp4", "127.0.0.1:0")
			if e != nil {
				t.Fatal(e)
			}
			addr := l.Addr().String()
			l.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, append([]string{"-addr", addr}, tc.extra...)...)
			cmd.Env = append([]string{}, tc.env...)
			var logs bytes.Buffer
			cmd.Stderr = &logs
			cmd.Stdout = &logs
			if !tc.ok {
				if e := cmd.Run(); e == nil || ctx.Err() != nil || strings.Contains(logs.String(), "starting go-router") || strings.Contains(logs.String(), key) {
					t.Fatalf("did not reject before serving (%v)", e)
				}
				return
			}
			if e := cmd.Start(); e != nil {
				t.Fatal(e)
			}
			defer func() {
				cmd.Process.Kill()
				cmd.Wait()
				if strings.Contains(logs.String(), key) {
					t.Error("secret in process logs")
				}
			}()
			cl := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: time.Second}
			deadline := time.Now().Add(3 * time.Second)
			var resp *http.Response
			for {
				resp, e = cl.Get("http://" + addr + "/v1/models")
				if e == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal(e)
				}
				time.Sleep(10 * time.Millisecond)
			}
			var catalog struct {
				Data []struct {
					ID string `json:"id"`
				}
			}
			if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&catalog) != nil {
				resp.Body.Close()
				t.Fatal("invalid models")
			}
			resp.Body.Close()
			if !tc.listed {
				if len(catalog.Data) != 0 {
					t.Fatal("key alone activated route")
				}
				return
			}
			if len(catalog.Data) != 2 || catalog.Data[0].ID != "opencode-go/glm-5" || catalog.Data[1].ID != "opencode-go/kimi-k3" {
				t.Fatal("unexpected catalog")
			}
			req, e := http.NewRequest("POST", "http://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"opencode-go/glm-5","stream":false}`))
			if e != nil {
				t.Fatal(e)
			}
			// Reject duplicate native sessions in the real executable before any upstream call.
			req.Header.Set("Content-Type", "application/json")
			req.Header.Add("X-Opencode-Session", "one")
			req.Header.Add("X-Opencode-Session", "two")
			resp, e = cl.Do(req)
			if e != nil {
				t.Fatal(e)
			}
			b, e := io.ReadAll(resp.Body)
			resp.Body.Close()
			if e != nil || resp.StatusCode != 400 || !bytes.Contains(b, []byte("invalid Chat")) {
				t.Fatal("ambiguous native session reached dispatch")
			}
		})
	}
}
