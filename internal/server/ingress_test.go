package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/ingress"
	"github.com/codeasier/go-router/internal/observability"
)

const (
	ingressKeyOne = "server-ingress-fixture-key-0123456789ab"
	ingressKeyTwo = "server-ingress-fixture-key-cdef0123456789"
)

// Ingress authentication applies to inference routes only, sits inside
// instrumentation (so a refusal is identified and counted) and inside the drain
// gate (so a drain refuses work before any key is examined).
func TestIngressAuthenticationOnInferenceListeners(t *testing.T) {
	auth, err := ingress.New([]string{ingressKeyOne, ingressKeyTwo})
	if err != nil {
		t.Fatal(err)
	}
	metrics := observability.NewMetrics()
	readiness := observability.NewReadiness()
	readiness.Set(true, "")
	drain := &observability.Drain{}
	opts := ListenerOptions{Metrics: metrics, Readiness: readiness, Drain: drain, Auth: auth}

	called := 0
	routes := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("served"))
	})
	local, err := NewLocalProviderWithOptions("127.0.0.1:20128", routes, opts)
	if err != nil {
		t.Fatal(err)
	}
	bare := NewWithOptions("127.0.0.1:20128", opts)

	request := func(handler http.Handler, method, target, host, key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, strings.NewReader(`{"model":"m"}`))
		if host != "" {
			r.Host = host
		}
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	for name, tc := range map[string]struct {
		handler      http.Handler
		method, path string
	}{
		"local": {local.Handler(), "POST", "/v1/chat/completions"},
		"bare":  {bare.Handler(), "GET", "/v1/models"},
	} {
		t.Run(name, func(t *testing.T) {
			handler, method, path := tc.handler, tc.method, tc.path
			// An inference route without a key is refused, and the refusal is
			// identified because authentication runs inside instrumentation.
			w := request(handler, method, path, "127.0.0.1:20128", "")
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", w.Code)
			}
			if w.Header().Get("WWW-Authenticate") != "Bearer" || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("refusal headers = %v", w.Header())
			}
			id := w.Header().Get("X-Request-ID")
			if len(id) != 32 {
				t.Fatalf("X-Request-ID = %q, want a 32-character identifier", id)
			}
			var envelope struct {
				Error map[string]string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("unreadable envelope %q: %v", w.Body.String(), err)
			}
			if envelope.Error["message"] != "unauthorized" || envelope.Error["request_id"] != id {
				t.Fatalf("envelope = %v", envelope.Error)
			}
			if strings.Contains(w.Body.String(), ingressKeyOne) || strings.Contains(w.Body.String(), path) {
				t.Fatalf("refusal echoed configuration: %s", w.Body.String())
			}

			// A model listing is an inference route too.
			if w := request(handler, "GET", "/v1/models", "127.0.0.1:20128", ""); w.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated model listing = %d, want 401", w.Code)
			}

			// Probes stay reachable without a credential.
			if w := request(handler, "GET", "/healthz", "127.0.0.1:20128", ""); w.Code != http.StatusOK {
				t.Fatalf("liveness = %d, want 200", w.Code)
			}
			if w := request(handler, "GET", "/readyz", "127.0.0.1:20128", ""); w.Code != http.StatusOK {
				t.Fatalf("readiness = %d, want 200", w.Code)
			}

			// Every configured key is accepted, including during rotation.
			for _, key := range []string{ingressKeyOne, ingressKeyTwo} {
				w := request(handler, method, path, "127.0.0.1:20128", key)
				if w.Code != http.StatusOK {
					t.Fatalf("authorized request with a configured key = %d", w.Code)
				}
			}
			if w := request(handler, method, path, "127.0.0.1:20128", strings.Repeat("z", 40)); w.Code != http.StatusUnauthorized {
				t.Fatalf("unknown key = %d, want 401", w.Code)
			}
		})
	}

	if called == 0 {
		t.Fatal("an authorized request never reached the route handler")
	}

	// The locality check still runs before authentication: a foreign Host is
	// refused as a locality failure, not as an authentication challenge.
	w := request(local.Handler(), "POST", "/v1/chat/completions", "evil.example", ingressKeyOne)
	if w.Code != http.StatusForbidden || w.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("foreign Host = %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	w = request(local.Handler(), "POST", "/v1/chat/completions", "127.0.0.1:20128", ingressKeyOne)
	if w.Code != http.StatusOK {
		t.Fatalf("authorized local request = %d", w.Code)
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Host = "127.0.0.1:20128"
	r.Header.Set("Authorization", "Bearer "+ingressKeyOne)
	r.Header.Set("Origin", "https://evil.example")
	w = httptest.NewRecorder()
	local.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin request = %d, want 403", w.Code)
	}

	// A drain refuses work before any key is examined.
	drain.Start()
	w = request(local.Handler(), "POST", "/v1/chat/completions", "127.0.0.1:20128", ingressKeyOne)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "draining") {
		t.Fatalf("draining request = %d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("WWW-Authenticate") != "" {
		t.Fatal("a drain refusal issued an authentication challenge")
	}
}

// Without keys the listener keeps its previous behaviour exactly.
func TestIngressAuthenticationIsOptIn(t *testing.T) {
	called := 0
	routes := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	})
	local, err := NewLocalProviderWithOptions("127.0.0.1:20128", routes, ListenerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Host = "127.0.0.1:20128"
	w := httptest.NewRecorder()
	local.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK || called != 1 {
		t.Fatalf("unauthenticated listener changed: %d %d", w.Code, called)
	}
	bare := NewWithOptions("127.0.0.1:20128", ListenerOptions{})
	w = httptest.NewRecorder()
	bare.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/v1/models", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"object":"list"`) {
		t.Fatalf("bare listener changed: %d %s", w.Code, w.Body.String())
	}
}
