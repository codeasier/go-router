//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

const (
	managementConfigStatusPath   = "/admin/v1/status"
	managementConfigPath         = "/admin/v1/config"
	managementConfigValidatePath = "/admin/v1/config/validate"
)

func TestSyntheticManagementConfigPush(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "go-router")
	build := exec.CommandContext(t.Context(), filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-buildvcs=false", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build go-router: %v\n%s", err, out)
	}
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}
	defer client.CloseIdleConnections()

	t.Run("managed-volce-model-policy", func(t *testing.T) {
		const base = `{"schema_version":1,"revision":"base","providers":[{"id":"volceapi","transport":"volce-chat","credential_ref":"local-volceapi","models":[{"id":"fixture-a"},{"id":"fixture-b"}]}]}`
		const update = `{"schema_version":1,"revision":"policy","providers":[{"id":"volceapi","transport":"volce-chat","credential_ref":"local-volceapi","models":[{"id":"fixture-a","protocol":"responses","thinking":"high","drop_summary":true,"context_window":65536,"max_output_tokens":8192},{"id":"fixture-b","protocol":"messages"}]}]}`
		n := newManagementConfigFixture(t, "policy-node", base)
		n.managedVolce = true
		urls, stop := n.start(t, bin, client, true)
		request := func(method, endpoint, key, body string, code int, expected ...string) []byte {
			t.Helper()
			got, data, err := managementConfigRequest(t.Context(), client, method, endpoint, key, body, expected...)
			if err != nil || got != code {
				t.Fatalf("%s %s: got %d, want %d, body=%s, err=%v", method, endpoint, got, code, data, err)
			}
			return data
		}
		journalPath := filepath.Join(n.journal, "dispatch-intents.v1")
		before, err := os.ReadFile(journalPath)
		if err != nil {
			t.Fatal(err)
		}
		catalog := func(u managementConfigURLs, want []string) {
			t.Helper()
			body := request(http.MethodGet, u.data+"/v1/models", "", "", 200)
			var result struct {
				Data []struct {
					ID, Protocol    string
					ContextWindow   int `json:"context_window"`
					MaxOutputTokens int `json:"max_output_tokens"`
				}
			}
			if err := json.Unmarshal(body, &result); err != nil || len(result.Data) != 2 {
				t.Fatalf("invalid catalog: %s, err=%v", body, err)
			}
			for i, protocol := range want {
				m := result.Data[i]
				if m.ID != "volceapi/fixture-"+[]string{"a", "b"}[i] || m.Protocol != protocol ||
					(protocol == "responses" && (m.ContextWindow != 65536 || m.MaxOutputTokens != 8192)) {
					t.Fatalf("did not publish effective model policy: %+v", m)
				}
			}
		}
		catalog(urls, []string{"chat", "chat"})
		request(http.MethodPost, urls.admin+managementConfigValidatePath, n.writeKey, strings.Replace(update, `"responses"`, `"chat"`, 1), 400)
		request(http.MethodPost, urls.admin+managementConfigValidatePath, n.writeKey, update, 200)
		catalog(urls, []string{"chat", "chat"})
		applied := request(http.MethodPut, urls.admin+managementConfigPath, n.writeKey, update, 200, "base")
		assertManagementConfigStatus(t, "publish model policy", applied, n.id, managementConfigDocument{revision: "policy", body: update})
		catalog(urls, []string{"responses", "messages"})
		request(http.MethodPost, urls.data+"/v1/chat/completions", "", `{"model":"volceapi/fixture-a"}`, 404)
		request(http.MethodPost, urls.data+"/v1/responses", "", `{"model":"volceapi/fixture-b","input":"fixture"}`, 404)
		stop()
		restarted, _ := n.start(t, bin, client, true)
		catalog(restarted, []string{"responses", "messages"})
		after, err := os.ReadFile(journalPath)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("validation, application or a mismatched request dispatched to the provider")
		}
	})

	t.Run("two-node-lifecycle", func(t *testing.T) {
		baseA := syntheticManagementDocument("a-base", "original-a")
		baseB := syntheticManagementDocument("b-base", "original-b")
		next := syntheticManagementDocument("rollout", "updated")
		rollback := syntheticManagementDocument("rollback", baseA.model)
		a := newManagementConfigFixture(t, "node-a", baseA.body)
		b := newManagementConfigFixture(t, "node-b", baseB.body)
		aHTTP, stopA := a.start(t, bin, client, true)
		bHTTP, stopB := b.start(t, bin, client, true)
		expect := func(step, method, url, key, body string, code int, expected ...string) []byte {
			t.Helper()
			status, data, err := managementConfigRequest(t.Context(), client, method, url, key, body, expected...)
			if err != nil || status != code {
				t.Fatalf("%s: %s %s got HTTP %d, want %d (err=%v, body=%q)", step, method, url, status, code, err, data)
			}
			return data
		}
		state := func(step string, n managementConfigFixture, urls managementConfigURLs, want managementConfigDocument) {
			t.Helper()
			status := expect(step, http.MethodGet, urls.admin+managementConfigStatusPath, n.readKey, "", http.StatusOK)
			assertManagementConfigStatus(t, step, status, n.id, want)
			// The same alias resolves to a different real synthetic completion for
			// each routing generation. Status alone could pass without installing it.
			const chat = `{"model":"fixture/active","messages":[{"role":"user","content":"local fixture"}]}`
			data := expect(step, http.MethodPost, urls.data+"/v1/chat/completions", "", chat, http.StatusOK)
			var completion struct {
				Object string `json:"object"`
				Model  string `json:"model"`
			}
			if err := json.Unmarshal(data, &completion); err != nil || completion.Object != "chat.completion" || completion.Model != want.model {
				t.Fatalf("%s (%s): Chat did not use model %q: %s (err=%v)", step, n.id, want.model, data, err)
			}
		}
		put := func(step string, urls managementConfigURLs, key, expected, doc string, code int) []byte {
			t.Helper()
			return expect(step, http.MethodPut, urls.admin+managementConfigPath, key, doc, code, expected)
		}
		state("startup", a, aHTTP, baseA)
		state("startup", b, bHTTP, baseB)
		for _, row := range []struct {
			node managementConfigFixture
			urls managementConfigURLs
			doc  managementConfigDocument
		}{{a, aHTTP, baseA}, {b, bHTTP, baseB}} {
			status := expect("write key can read status", http.MethodGet, row.urls.admin+managementConfigStatusPath, row.node.writeKey, "", http.StatusOK)
			assertManagementConfigStatus(t, "write-key status", status, row.node.id, row.doc)
		}

		validated := expect("validate raw config", http.MethodPost, aHTTP.admin+managementConfigValidatePath, a.writeKey, next.body, http.StatusOK)
		var validation struct {
			Revision string `json:"revision"`
			Digest   string `json:"digest"`
		}
		if err := json.Unmarshal(validated, &validation); err != nil || validation.Revision != next.revision || validation.Digest != configDigest(next.body) {
			t.Fatalf("validation identity did not describe the exact candidate bytes: %s (err=%v)", validated, err)
		}
		state("validation alone did not activate", a, aHTTP, baseA)
		// Valid metadata for the node-config schema, but unusable in synthetic mode.
		invalid := strings.Replace(next.body, `"synthetic-http"`, `"chat"`, 1)
		expect("validate rejects unsupported routing", http.MethodPost, aHTTP.admin+managementConfigValidatePath, a.writeKey, invalid, http.StatusBadRequest)
		put("push rejects unsupported routing", aHTTP, a.writeKey, baseA.revision, invalid, http.StatusBadRequest)
		expect("read key cannot validate", http.MethodPost, aHTTP.admin+managementConfigValidatePath, a.readKey, next.body, http.StatusForbidden)
		put("read key cannot push", aHTTP, a.readKey, baseA.revision, next.body, http.StatusForbidden)
		state("rejected candidates did not activate", a, aHTTP, baseA)

		applied := put("push node A", aHTTP, a.writeKey, baseA.revision, next.body, http.StatusOK)
		assertManagementConfigStatus(t, "PUT", applied, a.id, next)
		state("node A applied", a, aHTTP, next)
		state("node B unaffected by A's push", b, bHTTP, baseB)
		put("stale expected revision on B", bHTTP, b.writeKey, baseA.revision, next.body, http.StatusConflict)
		state("node B retained its own revision after conflict", b, bHTTP, baseB)
		applied = put("retry node B with its current revision", bHTTP, b.writeKey, baseB.revision, next.body, http.StatusOK)
		assertManagementConfigStatus(t, "PUT", applied, b.id, next)
		state("node B applied", b, bHTTP, next)

		applied = put("exact replay with stale expectation", aHTTP, a.writeKey, baseA.revision, next.body, http.StatusOK)
		assertManagementConfigStatus(t, "replay", applied, a.id, next)
		// A semantic comparison or re-marshalling would miss this revision reuse.
		put("cannot rebind active revision", aHTTP, a.writeKey, next.revision, next.body+"\n", http.StatusConflict)
		put("cannot rebind retired revision", aHTTP, a.writeKey, next.revision, baseA.body+"\n", http.StatusConflict)
		state("replay and conflicts left the applied snapshot intact", a, aHTTP, next)
		applied = put("rollback under a new revision", aHTTP, a.writeKey, next.revision, rollback.body, http.StatusOK)
		assertManagementConfigStatus(t, "rollback PUT", applied, a.id, rollback)
		state("A restored its old route under the rollback revision", a, aHTTP, rollback)
		state("B stayed on the rollout after A rolled back", b, bHTTP, next)
		for _, pair := range []struct{ path, want string }{{a.config, rollback.body}, {b.config, next.body}} {
			data, err := os.ReadFile(pair.path)
			if err != nil || string(data) != pair.want {
				t.Fatalf("persisted artifact did not retain exact bytes: %v", err)
			}
		}

		stopA()
		stopB()
		aHTTP, _ = a.start(t, bin, client, true)
		bHTTP, _ = b.start(t, bin, client, true)
		state("restart retained the rollback", a, aHTTP, rollback)
		state("restart retained the updated route", b, bHTTP, next)
	})

	t.Run("write-opt-in", func(t *testing.T) {
		base := syntheticManagementDocument("base", "original")
		n := newManagementConfigFixture(t, "guard-node", base.body)
		for _, name := range []string{"no-synthetic", "no-config", "no-management-listener", "no-write-key", "same-read-and-write-key"} {
			t.Run(name, func(t *testing.T) {
				n := n
				data, admin := managementConfigAddresses(t)
				switch name {
				case "no-synthetic":
					n.journal = ""
				case "no-config":
					n.config = ""
				case "no-management-listener":
					admin = ""
				case "no-write-key":
					n.writeKey = ""
				case "same-read-and-write-key":
					n.writeKey = n.readKey
				}
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, bin, n.args(data, admin, true)...)
				cmd.Env = n.env()
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() <= 0 {
					t.Fatalf("expected gateway startup to reject %s: %v\n%s", name, err, out)
				}
			})
		}

		urls, _ := n.start(t, bin, client, false)
		next := syntheticManagementDocument("not-opted-in", "updated")
		for _, r := range []struct{ method, path string }{
			{http.MethodPost, managementConfigValidatePath},
			{http.MethodPut, managementConfigPath},
		} {
			code, data, err := managementConfigRequest(t.Context(), client, r.method, urls.admin+r.path, n.writeKey, next.body, base.revision)
			if err != nil || code != http.StatusNotFound {
				t.Fatalf("%s %s without opt-in: got HTTP %d (err=%v, body=%q)", r.method, r.path, code, err, data)
			}
		}
		code, data, err := managementConfigRequest(t.Context(), client, http.MethodGet, urls.admin+managementConfigStatusPath, n.readKey, "")
		if err != nil || code != http.StatusOK {
			t.Fatalf("read-only status: HTTP %d (err=%v, body=%q)", code, err, data)
		}
		assertManagementConfigStatus(t, "read-only status", data, n.id, base)
	})
}

type managementConfigDocument struct{ revision, model, body string }

func syntheticManagementDocument(revision, model string) managementConfigDocument {
	body := fmt.Sprintf(` {
  "schema_version": 1,
  "revision": %q,
  "providers": [{"id":"fixture","transport":"synthetic-http","models":[{"id":%q,"aliases":["active"]}]}]
}
`, revision, model)
	return managementConfigDocument{revision: revision, model: model, body: body}
}

func assertManagementConfigStatus(t *testing.T, step string, body []byte, nodeID string, doc managementConfigDocument) {
	t.Helper()
	var status struct {
		NodeID   string `json:"node_id"`
		Ready    bool   `json:"ready"`
		Revision string `json:"applied_revision"`
		Digest   string `json:"applied_digest"`
	}
	if err := json.Unmarshal(body, &status); err != nil || status.NodeID != nodeID || !status.Ready || status.Revision != doc.revision || status.Digest != configDigest(doc.body) {
		t.Fatalf("%s: want ready %s at %s (%s), got %s (err=%v)", step, nodeID, doc.revision, configDigest(doc.body), body, err)
	}
}

type managementConfigFixture struct {
	id, config, journal, readKey, writeKey string
	managedVolce                           bool
}
type managementConfigURLs struct{ data, admin string }

func newManagementConfigFixture(t *testing.T, id, initial string) managementConfigFixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	n := managementConfigFixture{
		id: id, config: filepath.Join(dir, "config.json"), journal: filepath.Join(dir, "journal"),
		readKey: "integration-fixture-read-key-for-" + id, writeKey: "integration-fixture-write-key-for-" + id,
	}
	if err := os.Mkdir(n.journal, 0700); err != nil {
		t.Fatal(err)
	}
	j, err := attemptlog.Create(n.journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	writeConfigFixture(t, n.config, initial)
	return n
}

func (n managementConfigFixture) args(data, admin string, write bool) []string {
	args := []string{"-addr", data}
	if admin != "" {
		args = append(args, "-admin-addr", admin, "-node-id", n.id)
	}
	if n.config != "" {
		args = append(args, "-config", n.config)
	}
	if n.managedVolce {
		args = append(args, "-managed-volce-chat", "-generic-chat-journal", n.journal)
	} else if n.journal != "" {
		args = append(args, "-synthetic-journal", n.journal)
	}
	if write {
		args = append(args, "-management-config-write")
	}
	return args
}

func (n managementConfigFixture) env() []string {
	// Do not inherit provider credentials, proxy settings, or other ambient config.
	env := []string{"GO_ROUTER_MANAGEMENT_KEY=" + n.readKey}
	if n.writeKey != "" {
		env = append(env, "GO_ROUTER_MANAGEMENT_WRITE_KEY="+n.writeKey)
	}
	if n.managedVolce {
		env = append(env, "GO_ROUTER_VOLCE_CHAT_KEY=integration-fixture-native-key")
	}
	return env
}

func managementConfigAddresses(t *testing.T) (string, string) {
	t.Helper()
	var addrs [2]string
	for i := range addrs {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		// Hold both reservations until we have distinct ports for the child.
		defer ln.Close()
		addrs[i] = ln.Addr().String()
	}
	return addrs[0], addrs[1]
}

func (n managementConfigFixture) start(t *testing.T, bin string, client *http.Client, write bool) (managementConfigURLs, func()) {
	t.Helper()
	data, admin := managementConfigAddresses(t)
	urls := managementConfigURLs{data: "http://" + data, admin: "http://" + admin}
	cmd := exec.Command(bin, n.args(data, admin, write)...)
	cmd.Env = n.env()
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
			if waitErr != nil {
				t.Errorf("stop %s: %v\n%s", n.id, waitErr, logs.String())
			}
		case <-time.After(12 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Errorf("stop %s: shutdown timed out", n.id)
		}
	}
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	for {
		ready, _, dataErr := managementConfigRequest(ctx, client, http.MethodGet, urls.data+"/readyz", "", "")
		if dataErr == nil && ready == http.StatusOK {
			// Any HTTP response means the separate listener is bound. The test
			// assertions below check authorization and the actual status body.
			if _, _, err := managementConfigRequest(ctx, client, http.MethodGet, urls.admin+managementConfigStatusPath, n.readKey, ""); err == nil {
				return urls, stop
			}
		}
		select {
		case <-done:
			stopped = true
			t.Fatalf("%s exited before both listeners were ready: %v\n%s", n.id, waitErr, logs.String())
		case <-ctx.Done():
			t.Fatalf("%s did not expose both listeners: /readyz HTTP %d (err=%v)", n.id, ready, dataErr)
		case <-tick.C:
		}
	}
}

func managementConfigRequest(ctx context.Context, client *http.Client, method, url, key, body string, expected ...string) (int, []byte, error) {
	r, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodPut && len(expected) == 1 {
		r.Header.Set("X-Go-Router-Expected-Revision", expected[0])
	}
	resp, err := client.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	return resp.StatusCode, data, err
}
