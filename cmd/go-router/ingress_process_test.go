//go:build linux

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	processIngressKeyOne = "process-ingress-fixture-key-0123456789"
	processIngressKeyTwo = "process-ingress-fixture-key-9876543210"
)

func ingressRequest(t *testing.T, client *http.Client, method, url, key, body string) (int, string, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw), resp.Header
}

// runIngressExpectingFailure starts the binary and returns its combined output
// and error, so a refusal can be asserted without a running node.
func runIngressExpectingFailure(t *testing.T, bin string, args, env []string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireIngressRefusal(t *testing.T, status int, body string, header http.Header) string {
	t.Helper()
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401: %s", status, body)
	}
	if header.Get("WWW-Authenticate") != "Bearer" || header.Get("Cache-Control") != "no-store" {
		t.Fatalf("refusal headers = %v", header)
	}
	id := header.Get("X-Request-ID")
	if len(id) != 32 {
		t.Fatalf("X-Request-ID = %q, want a 32-character identifier", id)
	}
	var envelope struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatalf("unreadable envelope %q: %v", body, err)
	}
	if envelope.Error["message"] != "unauthorized" || envelope.Error["request_id"] != id {
		t.Fatalf("envelope = %v, want request_id %q", envelope.Error, id)
	}
	for _, secret := range []string{processIngressKeyOne, processIngressKeyTwo, "/v1/"} {
		if strings.Contains(body, secret) {
			t.Fatalf("refusal echoed %q: %s", secret, body)
		}
	}
	return id
}

// The shipped binary refuses an unauthenticated inference request with a fixed
// envelope that carries the request identifier, keeps the probes open, serves
// every configured key and never writes a key to its logs.
func TestIngressAuthenticationProcess(t *testing.T) {
	bin := buildObservabilityBinary(t)
	client := &http.Client{Timeout: 10 * time.Second}
	addrs := observabilityAddresses(t, 1)
	node := startObservabilityNode(t, bin,
		[]string{"-addr", addrs[0]},
		[]string{"GO_ROUTER_INGRESS_KEYS=" + processIngressKeyOne + "," + processIngressKeyTwo})
	gateway := "http://" + addrs[0]
	waitObservabilityStatus(t, client, gateway+"/healthz", http.StatusOK, 5*time.Second)

	// Probes stay reachable without a credential.
	if status, _, _ := ingressRequest(t, client, "GET", gateway+"/healthz", "", ""); status != http.StatusOK {
		t.Fatalf("liveness = %d", status)
	}
	if status, _, _ := ingressRequest(t, client, "GET", gateway+"/readyz", "", ""); status != http.StatusServiceUnavailable {
		t.Fatalf("readiness without provider configuration = %d, want 503", status)
	}

	status, body, header := ingressRequest(t, client, "GET", gateway+"/v1/models", "", "")
	requireIngressRefusal(t, status, body, header)

	// A query credential is not a credential.
	status, body, header = ingressRequest(t, client, "GET", gateway+"/v1/models?api_key="+processIngressKeyOne, "", "")
	requireIngressRefusal(t, status, body, header)

	// Every configured key is accepted, which is what makes rotation possible.
	for _, key := range []string{processIngressKeyOne, processIngressKeyTwo} {
		status, body, _ = ingressRequest(t, client, "GET", gateway+"/v1/models", key, "")
		if status != http.StatusOK || !strings.Contains(body, `"object":"list"`) {
			t.Fatalf("authorized request with a configured key = %d %s", status, body)
		}
	}
	status, body, header = ingressRequest(t, client, "GET", gateway+"/v1/models", strings.Repeat("z", 40), "")
	requireIngressRefusal(t, status, body, header)

	node.stop(t)
	if logs := node.logs.String(); strings.Contains(logs, processIngressKeyOne) || strings.Contains(logs, processIngressKeyTwo) {
		t.Fatalf("logs disclosed an ingress key:\n%s", logs)
	}
}

// A refused inference request must not reach handler state: no dispatch intent
// is recorded for it, and the authorized request that follows records exactly
// one.
func TestIngressRefusalRecordsNoIntent(t *testing.T) {
	bin := buildObservabilityBinary(t)
	dir := t.TempDir()
	journal := initObservabilityJournal(t, bin, dir, "-init-synthetic-journal")
	config := filepath.Join(dir, "config.json")
	writeConfigFixture(t, config, `{"schema_version":1,"revision":"r1","providers":[{"id":"fx","transport":"synthetic-http","models":[{"id":"demo/chat","aliases":["alias"]}]}]}`)

	client := &http.Client{Timeout: 10 * time.Second}
	addrs := observabilityAddresses(t, 1)
	node := startObservabilityNode(t, bin,
		[]string{"-addr", addrs[0], "-config", config, "-synthetic-journal", journal},
		[]string{"GO_ROUTER_INGRESS_KEYS=" + processIngressKeyOne})
	gateway := "http://" + addrs[0]
	waitObservabilityStatus(t, client, gateway+"/readyz", http.StatusOK, 5*time.Second)

	const chat = `{"model":%s,"messages":[{"role":"user","content":"ingress-fixture"}]}`
	status, body, header := ingressRequest(t, client, "POST", gateway+"/v1/chat/completions", "", `{"model":"demo/chat","messages":[{"role":"user","content":"ingress-fixture"}]}`)
	requireIngressRefusal(t, status, body, header)
	data, err := os.ReadFile(filepath.Join(journal, "dispatch-intents.v1"))
	if err != nil {
		t.Fatal(err)
	}
	if rows := journalIntentLines(t, data); len(rows) != 1 {
		t.Fatalf("journal rows after a refusal = %d, want only the header", len(rows))
	}

	// The published model ID is whatever the catalog exposes, not a guess.
	status, body, _ = ingressRequest(t, client, "GET", gateway+"/v1/models", processIngressKeyOne, "")
	if status != http.StatusOK {
		t.Fatalf("authorized model listing = %d %s", status, body)
	}
	var listing struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &listing); err != nil || len(listing.Data) == 0 {
		t.Fatalf("model listing %q: %v", body, err)
	}
	chatBody := strings.Replace(chat, "%s", `"`+listing.Data[0].ID+`"`, 1)

	status, body, _ = ingressRequest(t, client, "POST", gateway+"/v1/chat/completions", processIngressKeyOne, chatBody)
	if status != http.StatusOK {
		t.Fatalf("authorized chat = %d %s", status, body)
	}
	data, err = os.ReadFile(filepath.Join(journal, "dispatch-intents.v1"))
	if err != nil {
		t.Fatal(err)
	}
	if rows := journalIntentLines(t, data); len(rows) != 2 {
		t.Fatalf("journal rows after an authorized request = %d, want header plus one intent", len(rows))
	}
	node.stop(t)
}

// A malformed key set stops the node before it binds anything, and the
// diagnostic never contains the key.
func TestIngressConfigurationIsRefusedWithoutEcho(t *testing.T) {
	bin := buildObservabilityBinary(t)
	for name, env := range map[string]string{
		"short":     "GO_ROUTER_INGRESS_KEYS=short",
		"empty":     "GO_ROUTER_INGRESS_KEYS=",
		"duplicate": "GO_ROUTER_INGRESS_KEYS=" + processIngressKeyOne + "," + processIngressKeyOne,
	} {
		t.Run(name, func(t *testing.T) {
			addrs := observabilityAddresses(t, 1)
			out, err := runIngressExpectingFailure(t, bin, []string{"-addr", addrs[0]}, []string{env})
			if err == nil {
				t.Fatal("an invalid key set started the node")
			}
			if strings.Contains(out, processIngressKeyOne) || strings.Contains(out, "short") {
				t.Fatalf("diagnostic echoed configuration: %s", out)
			}
			if !strings.Contains(out, "invalid ingress authentication configuration") {
				t.Fatalf("unexpected diagnostic: %s", out)
			}
		})
	}
}

// A service-key file must be owner-only; a readable one stops the node.
func TestIngressKeyFilePermissionsAreEnforced(t *testing.T) {
	bin := buildObservabilityBinary(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "keys")
	if err := os.WriteFile(path, []byte(processIngressKeyOne+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	addrs := observabilityAddresses(t, 1)
	node := startObservabilityNode(t, bin, []string{"-addr", addrs[0]}, []string{"GO_ROUTER_INGRESS_KEYS_FILE=" + path})
	gateway := "http://" + addrs[0]
	waitObservabilityStatus(t, client, gateway+"/healthz", http.StatusOK, 5*time.Second)
	if status, _, _ := ingressRequest(t, client, "GET", gateway+"/v1/models", processIngressKeyOne, ""); status != http.StatusOK {
		t.Fatalf("key from a private file = %d, want 200", status)
	}
	status, body, header := ingressRequest(t, client, "GET", gateway+"/v1/models", "", "")
	requireIngressRefusal(t, status, body, header)
	node.stop(t)

	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	addrs = observabilityAddresses(t, 1)
	if out, err := runIngressExpectingFailure(t, bin, []string{"-addr", addrs[0]}, []string{"GO_ROUTER_INGRESS_KEYS_FILE=" + path}); err == nil {
		t.Fatalf("a readable key file started the node: %s", out)
	}
}

// Without keys the node keeps its previous behaviour, and it says so when the
// listener is not loopback.
func TestUnauthenticatedListenerWarnsOnANonLoopbackBind(t *testing.T) {
	bin := buildObservabilityBinary(t)
	client := &http.Client{Timeout: 10 * time.Second}

	addrs := observabilityAddresses(t, 1)
	loopback := startObservabilityNode(t, bin, []string{"-addr", addrs[0]}, []string{})
	waitObservabilityStatus(t, client, "http://"+addrs[0]+"/healthz", http.StatusOK, 5*time.Second)
	if status, _, _ := ingressRequest(t, client, "GET", "http://"+addrs[0]+"/v1/models", "", ""); status != http.StatusOK {
		t.Fatalf("unauthenticated loopback listener = %d, want 200", status)
	}
	loopback.stop(t)
	if strings.Contains(loopback.logs.String(), "ingress authentication is not configured") {
		t.Fatalf("a loopback listener warned:\n%s", loopback.logs.String())
	}

	addrs = observabilityAddresses(t, 1)
	public := startObservabilityNode(t, bin, []string{"-addr", "0.0.0.0:" + strings.TrimPrefix(addrs[0], "127.0.0.1:")}, []string{})
	waitObservabilityStatus(t, client, "http://"+addrs[0]+"/healthz", http.StatusOK, 5*time.Second)
	public.stop(t)
	if !strings.Contains(public.logs.String(), "ingress authentication is not configured") {
		t.Fatalf("a public listener did not warn:\n%s", public.logs.String())
	}
}
