package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/apierr"
	"github.com/codeasier/go-router/internal/observability"
)

// A handler's own error envelope carries the identifier the listener middleware
// allocated, so a client can correlate a failure with the access log and the
// metrics without reading a header. An uninstrumented handler still has none,
// and its body must not gain an empty member.
func TestHandlerErrorEnvelopeCarriesTheRequestID(t *testing.T) {
	metrics := observability.NewMetrics()
	readiness := observability.NewReadiness()
	readiness.Set(true, "")
	opts := ListenerOptions{Metrics: metrics, Readiness: readiness, Drain: &observability.Drain{}}

	routes := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(apierr.Object(r.Context(), apierr.Pair("message", "invalid upstream response")))
	})

	local, err := NewLocalProviderWithOptions("127.0.0.1:20128", routes, opts)
	if err != nil {
		t.Fatal(err)
	}
	request := func(handler http.Handler) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		r.Host = "127.0.0.1:20128"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	decode := func(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
		t.Helper()
		var envelope struct {
			Error map[string]string `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("unreadable envelope %q: %v", w.Body.String(), err)
		}
		return envelope.Error
	}

	w := request(local.Handler())
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	id := w.Header().Get("X-Request-ID")
	if len(id) != 32 {
		t.Fatalf("X-Request-ID = %q, want a 32-character identifier", id)
	}
	detail := decode(t, w)
	if detail["message"] != "invalid upstream response" || detail["request_id"] != id {
		t.Fatalf("envelope = %v, header id = %q", detail, id)
	}

	bare := request(routes)
	if bare.Header().Get("X-Request-ID") != "" {
		t.Fatalf("uninstrumented handler allocated an identifier: %q", bare.Header().Get("X-Request-ID"))
	}
	if _, present := decode(t, bare)["request_id"]; present {
		t.Fatalf("uninstrumented envelope gained a member: %s", bare.Body.String())
	}
}
