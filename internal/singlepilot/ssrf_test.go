package singlepilot

import (
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/netpolicy"
)

// The upstream of a generic connection is operator-supplied, so a destination
// that is already known to be internal must fail before anything is opened —
// including when a strict proxy would resolve the upstream for us.
func TestGenericChatRefusesNonPublicUpstreamAtStartup(t *testing.T) {
	for _, base := range []string{
		"https://169.254.169.254/latest/meta-data",
		"https://100.100.100.200/latest/meta-data",
		"https://10.1.2.3:8443/v1",
		"https://192.168.0.5/v1",
		"https://[::1]:8443/v1",
		"https://127.0.0.1:8443/v1",
		"https://localhost:8443/v1",
		"https://peer.localhost/v1",
		"https://[fd00::1]/v1",
		"https://198.18.0.1/v1",
	} {
		t.Run(base, func(t *testing.T) {
			const key = "fixture-upstream-key"
			for _, options := range []ChatOptions{{}, {StrictProxy: &[]string{"http://127.0.0.1:3128"}[0]}} {
				writes := 0
				h, err := NewConfigured("custom", []string{"one"}, base, key, journalFunc(func(attemptlog.Intent) error {
					writes++
					return nil
				}), options)
				if h != nil || err == nil {
					t.Fatal("internal upstream accepted")
				}
				if !errors.Is(err, netpolicy.ErrBlocked) {
					t.Fatalf("refusal is not a destination refusal: %v", err)
				}
				if writes != 0 {
					t.Fatal("startup recorded an intent for a refused destination")
				}
				if strings.Contains(err.Error(), base) || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "127.0.0.1") {
					t.Fatalf("refusal echoed configuration: %q", err.Error())
				}
			}
			// The opt-in is explicit and only then permits the same destination.
			h, err := NewConfigured("custom", []string{"one"}, base, key, journalFunc(func(attemptlog.Intent) error {
				t.Fatal("unexpected startup journal write")
				return nil
			}), ChatOptions{AllowPrivateUpstream: true})
			if err != nil || h == nil {
				t.Fatalf("explicit opt-in refused the destination: %v", err)
			}
		})
	}
}

// A permitted name can still resolve to an internal address, so the transport
// itself must refuse: nothing is dialled, no upstream sees a request, and the
// attempt that was already durable is not retried or redirected.
func TestGenericChatTransportRefusesInternalDestinationAtDialTime(t *testing.T) {
	const reply = `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`
	var calls atomic.Int32
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	defer peer.Close()
	roots := peer.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	base := peer.URL + "/v1"

	run := func(policy netpolicy.Policy) (*httptest.ResponseRecorder, int) {
		c, err := Generic("custom", []string{"one"}, base, "fixture-upstream-key")
		if err != nil {
			t.Fatal(err)
		}
		tr := chatTransport(policy)
		defer tr.CloseIdleConnections()
		tr.TLSClientConfig = &tls.Config{RootCAs: roots}
		intents := 0
		h, err := connectionRoutes(journalFunc(func(attemptlog.Intent) error {
			intents++
			return nil
		}), tr, 3*time.Second, c)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"custom/one","messages":[{"role":"user","content":"fixture"}]}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w, intents
	}

	before := calls.Load()
	w, intents := run(netpolicy.Policy{})
	if w.Code != 502 || !strings.Contains(w.Body.String(), "invalid upstream") {
		t.Fatalf("internal destination was not refused: %d %s", w.Code, w.Body.String())
	}
	if calls.Load() != before {
		t.Fatal("a refused destination reached the upstream")
	}
	if intents != 1 {
		t.Fatalf("durable intents = %d, want exactly one with no retry", intents)
	}
	if strings.Contains(w.Body.String(), base) || strings.Contains(w.Body.String(), "fixture-upstream-key") {
		t.Fatalf("refusal disclosed configuration: %s", w.Body.String())
	}

	w, intents = run(netpolicy.Policy{AllowPrivate: true})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "ok") || intents != 1 || calls.Load() != before+1 {
		t.Fatalf("explicit opt-in did not reach the upstream: %d %s intents=%d calls=%d", w.Code, w.Body.String(), intents, calls.Load()-before)
	}
}

// The strict proxy hop is operator-selected and may legitimately be loopback,
// so no destination policy applies to dialling the proxy itself.
func TestStrictProxyHopIsNotSubjectToTheUpstreamPolicy(t *testing.T) {
	proxy := "http://127.0.0.1:3128"
	h, err := NewConfigured("custom", []string{"one"}, "https://api.example.com/v1", "fixture-upstream-key",
		journalFunc(func(attemptlog.Intent) error {
			t.Fatal("unexpected startup journal write")
			return nil
		}), ChatOptions{StrictProxy: &proxy})
	if err != nil || h == nil {
		t.Fatalf("loopback strict proxy refused: %v", err)
	}
}
