//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	adminStoreNodeID     = "admin-store-node"
	adminStoreReadKey    = "integration-admin-store-read-key-0001"
	adminStoreWriteKey   = "integration-admin-store-write-key-0002"
	adminStoreServiceKey = "integration-admin-store-service-key-003"

	adminStoreConnection = `{"id":"c1","provider":"volce","auth_type":"api_key","credential_ref":"9router:providerConnections:c1","metadata":{"region":"cn"},"models":[{"model":"doubao-pro","upstream_model":"doubao-pro-32k","enabled":true}]}`
)

type adminStoreNode struct {
	data, admin string
	stop        func()
}

func buildAdminStoreBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "go-router")
	build := exec.CommandContext(t.Context(), filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-buildvcs=false", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build go-router: %v\n%s", err, out)
	}
	return bin
}

func startAdminStoreNode(t *testing.T, bin string, client *http.Client, db string, serviceKeys bool) adminStoreNode {
	t.Helper()
	data, admin := managementConfigAddresses(t)
	args := []string{"-addr", data, "-admin-addr", admin, "-node-id", adminStoreNodeID}
	if db != "" {
		args = append(args, "-admin-store", db)
	}
	cmd := exec.Command(bin, args...)
	// Do not inherit provider credentials, proxy settings, or other ambient config.
	env := []string{
		"GO_ROUTER_MANAGEMENT_KEY=" + adminStoreReadKey,
		"GO_ROUTER_MANAGEMENT_WRITE_KEY=" + adminStoreWriteKey,
	}
	if serviceKeys {
		env = append(env, "GO_ROUTER_MANAGEMENT_SERVICE_KEYS="+adminStoreServiceKey)
	}
	cmd.Env = env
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
				t.Errorf("stop %s: %v\n%s", adminStoreNodeID, waitErr, logs.String())
			}
		case <-time.After(12 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Errorf("stop %s: shutdown timed out", adminStoreNodeID)
		}
	}
	t.Cleanup(stop)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	for {
		code, _, err := managementConfigRequest(ctx, client, http.MethodGet, "http://"+admin+managementConfigStatusPath, adminStoreReadKey, "")
		if err == nil && code == http.StatusOK {
			return adminStoreNode{data: "http://" + data, admin: "http://" + admin, stop: stop}
		}
		select {
		case <-done:
			stopped = true
			t.Fatalf("exited before the management listener was ready: %v\n%s", waitErr, logs.String())
		case <-ctx.Done():
			t.Fatalf("management listener not ready: HTTP %d (err=%v)\n%s", code, err, logs.String())
		case <-tick.C:
		}
	}
}

func adminStoreRequest(t *testing.T, client *http.Client, method, url, key, body string) (int, []byte) {
	t.Helper()
	code, data, err := managementConfigRequest(t.Context(), client, method, url, key, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return code, data
}

func TestAdminStoreAPI(t *testing.T) {
	bin := buildAdminStoreBinary(t)
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}
	defer client.CloseIdleConnections()

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "admin.db")
	node := startAdminStoreNode(t, bin, client, db, true)

	// A service key is recognized and holds no management capability at all.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, managementConfigStatusPath, ""},
		{http.MethodGet, "/admin/v1/connections", ""},
		{http.MethodGet, "/admin/v1/connections/c1", ""},
		{http.MethodPost, "/admin/v1/connections", adminStoreConnection},
		{http.MethodPut, "/admin/v1/connections/c1", adminStoreConnection},
		{http.MethodDelete, "/admin/v1/connections/c1", ""},
		{http.MethodGet, "/admin/v1/providers", ""},
		{http.MethodGet, "/admin/v1/usage/summary?since=2026-12-01T00:00:00Z", ""},
	} {
		code, data := adminStoreRequest(t, client, tc.method, node.admin+tc.path, adminStoreServiceKey, tc.body)
		if code != http.StatusForbidden || strings.TrimSpace(string(data)) != "forbidden" {
			t.Errorf("service key %s %s: HTTP %d %s", tc.method, tc.path, code, data)
		}
	}

	// A read key reads and cannot mutate.
	if code, data := adminStoreRequest(t, client, http.MethodGet, node.admin+"/admin/v1/connections", adminStoreReadKey, ""); code != http.StatusOK ||
		!strings.Contains(string(data), `"connections":[]`) {
		t.Fatalf("read key list: HTTP %d %s", code, data)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/admin/v1/connections", adminStoreConnection},
		{http.MethodPut, "/admin/v1/connections/c1", adminStoreConnection},
		{http.MethodDelete, "/admin/v1/connections/c1", ""},
	} {
		if code, data := adminStoreRequest(t, client, tc.method, node.admin+tc.path, adminStoreReadKey, tc.body); code != http.StatusForbidden {
			t.Errorf("read key %s %s: HTTP %d %s", tc.method, tc.path, code, data)
		}
	}
	if code, data := adminStoreRequest(t, client, http.MethodGet, node.admin+"/admin/v1/providers", adminStoreReadKey, ""); code != http.StatusOK ||
		!strings.Contains(string(data), `"providers":[]`) {
		t.Errorf("read key providers: HTTP %d %s", code, data)
	}
	code, usage := adminStoreRequest(t, client, http.MethodGet, node.admin+"/admin/v1/usage/summary?since=2026-12-01T00:00:00Z&group_by=connection", adminStoreReadKey, "")
	if code != http.StatusOK {
		t.Fatalf("read key usage summary: HTTP %d %s", code, usage)
	}
	var summary struct {
		GroupBy   string `json:"group_by"`
		Truncated bool   `json:"truncated"`
		Groups    []struct {
			Key             string   `json:"key"`
			UnknownCounters []string `json:"unknown_counters"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(usage, &summary); err != nil || summary.GroupBy != "connection" || summary.Truncated || len(summary.Groups) != 0 {
		t.Fatalf("usage summary = %s (err=%v)", usage, err)
	}

	// Only the write key mutates, and the response carries no secret material.
	code, created := adminStoreRequest(t, client, http.MethodPost, node.admin+"/admin/v1/connections", adminStoreWriteKey, adminStoreConnection)
	if code != http.StatusCreated {
		t.Fatalf("write key create: HTTP %d %s", code, created)
	}
	for _, field := range []string{"secret", "secret_alg", "secret_key_id", "secret_ciphertext", "ciphertext", "key_id"} {
		if strings.Contains(string(created), `"`+field+`"`) {
			t.Errorf("create response carries %q: %s", field, created)
		}
	}
	if !strings.Contains(string(created), `"credential_ref":"9router:providerConnections:c1"`) ||
		!strings.Contains(string(created), `"sealed_secret_present":false`) {
		t.Errorf("create response lost the opaque reference: %s", created)
	}
	if code, data := adminStoreRequest(t, client, http.MethodPost, node.admin+"/admin/v1/connections", adminStoreWriteKey, adminStoreConnection); code != http.StatusConflict {
		t.Errorf("duplicate create: HTTP %d %s", code, data)
	}

	// The inference listener never serves an admin path.
	if code, data := adminStoreRequest(t, client, http.MethodGet, node.data+"/admin/v1/connections", adminStoreWriteKey, ""); code != http.StatusNotFound {
		t.Errorf("inference listener served an admin path: HTTP %d %s", code, data)
	}
	// An unknown bearer is unauthorized, and no response echoes a key.
	code, unknown := adminStoreRequest(t, client, http.MethodGet, node.admin+"/admin/v1/connections", "unknown-bearer-that-is-long-enough-000", "")
	if code != http.StatusUnauthorized || strings.Contains(string(unknown), adminStoreReadKey) {
		t.Errorf("unknown bearer: HTTP %d %s", code, unknown)
	}

	// The store survives a restart: the connection is still there, still
	// secret-free, and still only mutable with the write key.
	node.stop()
	restarted := startAdminStoreNode(t, bin, client, db, true)
	code, persisted := adminStoreRequest(t, client, http.MethodGet, restarted.admin+"/admin/v1/connections/c1", adminStoreReadKey, "")
	if code != http.StatusOK || !strings.Contains(string(persisted), `"id":"c1"`) {
		t.Fatalf("persisted connection: HTTP %d %s", code, persisted)
	}
	if code, data := adminStoreRequest(t, client, http.MethodDelete, restarted.admin+"/admin/v1/connections/c1", adminStoreReadKey, ""); code != http.StatusForbidden {
		t.Errorf("read key delete after restart: HTTP %d %s", code, data)
	}
	if code, data := adminStoreRequest(t, client, http.MethodDelete, restarted.admin+"/admin/v1/connections/c1", adminStoreWriteKey, ""); code != http.StatusNoContent {
		t.Fatalf("write key delete: HTTP %d %s", code, data)
	}
	if code, data := adminStoreRequest(t, client, http.MethodGet, restarted.admin+"/admin/v1/connections/c1", adminStoreReadKey, ""); code != http.StatusNotFound {
		t.Errorf("read after delete: HTTP %d %s", code, data)
	}
	restarted.stop()

	// Without -admin-store the listener is unchanged: no admin path exists.
	plain := startAdminStoreNode(t, bin, client, "", true)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/admin/v1/connections", ""},
		{http.MethodPost, "/admin/v1/connections", adminStoreConnection},
		{http.MethodGet, "/admin/v1/providers", ""},
		{http.MethodGet, "/admin/v1/usage/summary?since=2026-12-01T00:00:00Z", ""},
	} {
		if code, data := adminStoreRequest(t, client, tc.method, plain.admin+tc.path, adminStoreWriteKey, tc.body); code != http.StatusNotFound {
			t.Errorf("%s %s without -admin-store: HTTP %d %s", tc.method, tc.path, code, data)
		}
	}
	if code, data := adminStoreRequest(t, client, http.MethodGet, plain.admin+managementConfigStatusPath, adminStoreReadKey, ""); code != http.StatusOK {
		t.Errorf("status without -admin-store: HTTP %d %s", code, data)
	}
	plain.stop()
}

func TestAdminStoreRejectsInvalidServiceKeyConfiguration(t *testing.T) {
	bin := buildAdminStoreBinary(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, serviceKeys := range map[string]string{
		"malformed service key":       "short",
		"service key equals read key": adminStoreReadKey,
		"empty entry":                 adminStoreReadKey + ",",
	} {
		cmd := exec.Command(bin, "-addr", "127.0.0.1:0", "-admin-addr", "127.0.0.1:0", "-node-id", adminStoreNodeID,
			"-admin-store", filepath.Join(dir, "rejected.db"))
		cmd.Env = []string{
			"GO_ROUTER_MANAGEMENT_KEY=" + adminStoreReadKey,
			"GO_ROUTER_MANAGEMENT_WRITE_KEY=" + adminStoreWriteKey,
			"GO_ROUTER_MANAGEMENT_SERVICE_KEYS=" + serviceKeys,
		}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("%s: gateway started", name)
			continue
		}
		if strings.Contains(string(out), adminStoreReadKey) || strings.Contains(string(out), adminStoreWriteKey) ||
			strings.Contains(string(out), adminStoreServiceKey) {
			t.Errorf("%s: startup output echoed a key: %s", name, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "rejected.db")); err == nil {
		t.Error("a rejected configuration created the admin store")
	}
}
