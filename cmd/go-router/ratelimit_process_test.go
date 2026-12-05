//go:build linux

package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A configured inference rate limit refuses the request that exceeds it with a
// fixed, identified envelope, keeps the probes reachable, and never spends a
// probe's budget.
func TestRateLimitProcessRefusesTheExcessRequest(t *testing.T) {
	bin := buildObservabilityBinary(t)
	client := &http.Client{Timeout: 10 * time.Second}
	addrs := observabilityAddresses(t, 1)
	node := startObservabilityNode(t, bin,
		[]string{"-addr", addrs[0], "-ingress-rate-limit", "0.001", "-ingress-rate-burst", "1"},
		[]string{"HOME=" + t.TempDir()})
	gateway := "http://" + addrs[0]
	waitObservabilityStatus(t, client, gateway+"/healthz", http.StatusOK, 5*time.Second)

	// Probes are exempt: they must not spend the single token.
	for i := 0; i < 3; i++ {
		if status, _, _ := ingressRequest(t, client, "GET", gateway+"/healthz", "", ""); status != http.StatusOK {
			t.Fatalf("liveness %d = %d", i, status)
		}
	}

	status, body, _ := ingressRequest(t, client, "GET", gateway+"/v1/models", "", "")
	if status != http.StatusOK || !strings.Contains(body, `"object":"list"`) {
		t.Fatalf("first inference request = %d %s", status, body)
	}

	status, body, header := ingressRequest(t, client, "GET", gateway+"/v1/models", "", "")
	if status != http.StatusTooManyRequests {
		t.Fatalf("second inference request = %d %s, want 429", status, body)
	}
	seconds, err := strconv.Atoi(header.Get("Retry-After"))
	if err != nil || seconds < 1 {
		t.Fatalf("Retry-After = %q", header.Get("Retry-After"))
	}
	if header.Get("Cache-Control") != "no-store" || header.Get("Content-Type") != "application/json" {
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
	if envelope.Error["message"] != "rate limit exceeded" || envelope.Error["request_id"] != id {
		t.Fatalf("envelope = %v, want request_id %q", envelope.Error, id)
	}
	if strings.Contains(body, "/v1/models") {
		t.Fatalf("refusal echoed the path: %s", body)
	}

	// A probe still answers while the listener sheds load.
	if status, _, _ := ingressRequest(t, client, "GET", gateway+"/healthz", "", ""); status != http.StatusOK {
		t.Fatalf("liveness while limited = %d", status)
	}
	node.stop(t)
}

// A malformed rate limit configuration stops the node before it binds anything,
// and the diagnostic carries no configured value.
func TestRateLimitProcessRefusesAMalformedConfiguration(t *testing.T) {
	bin := buildObservabilityBinary(t)
	addrs := observabilityAddresses(t, 1)
	for name, args := range map[string][]string{
		"burst without a rate": {"-addr", addrs[0], "-ingress-rate-burst", "5"},
		"negative rate":        {"-addr", addrs[0], "-ingress-rate-limit", "-1"},
		"absurd burst":         {"-addr", addrs[0], "-ingress-rate-limit", "1", "-ingress-rate-burst", "100001"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runIngressExpectingFailure(t, bin, args, []string{"HOME=" + t.TempDir()})
			if err == nil {
				t.Fatalf("node started with a malformed rate limit:\n%s", out)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if len(lines) == 0 || lines[0] == "" {
				t.Fatalf("node refused without a diagnostic:\n%s", out)
			}
			for _, line := range lines {
				var record map[string]any
				if err := json.Unmarshal([]byte(line), &record); err != nil {
					t.Fatalf("unreadable log line %q: %v", line, err)
				}
				if record["msg"] != "invalid ingress rate limit configuration" {
					t.Fatalf("log line does not name the refusal: %q", line)
				}
				// The fixed diagnostic carries no configured value and no
				// error detail: only the timestamp, the level and the message.
				for key := range record {
					if key != "time" && key != "level" && key != "msg" {
						t.Fatalf("diagnostic carried %q: %q", key, line)
					}
				}
			}
		})
	}
}

// Without a rate limit the node serves every request, which is the behaviour a
// loopback pilot has always had.
func TestRateLimitProcessIsOptIn(t *testing.T) {
	bin := buildObservabilityBinary(t)
	client := &http.Client{Timeout: 10 * time.Second}
	addrs := observabilityAddresses(t, 1)
	node := startObservabilityNode(t, bin, []string{"-addr", addrs[0]}, []string{"HOME=" + t.TempDir()})
	gateway := "http://" + addrs[0]
	waitObservabilityStatus(t, client, gateway+"/healthz", http.StatusOK, 5*time.Second)
	for i := 0; i < 5; i++ {
		if status, _, _ := ingressRequest(t, client, "GET", gateway+"/v1/models", "", ""); status != http.StatusOK {
			t.Fatalf("request %d = %d, want 200 without a configured limit", i, status)
		}
	}
	node.stop(t)
}
