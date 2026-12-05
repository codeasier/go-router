package minimaxflight

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/codeasier/go-router/internal/observability"
)

const envelopeRequestID = "0123456789abcdef0123456789abcdef"

func identified() context.Context {
	return observability.WithRequestID(context.Background(), envelopeRequestID)
}

func decodeError(t *testing.T, body []byte) map[string]string {
	t.Helper()
	var envelope struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("unreadable envelope %q: %v", body, err)
	}
	return envelope.Error
}

func TestWriteFailureCarriesTheRequestID(t *testing.T) {
	w := httptest.NewRecorder()
	writeFailure(w, identified(), http.StatusTooManyRequests, "rate_limit_error", "usage limit reached")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d", w.Code)
	}
	var envelope struct {
		Type  string            `json:"type"`
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unreadable envelope %q: %v", w.Body.String(), err)
	}
	if envelope.Type != "error" || envelope.Error["type"] != "rate_limit_error" || envelope.Error["message"] != "usage limit reached" {
		t.Fatalf("envelope = %#v", envelope)
	}
	if envelope.Error["request_id"] != envelopeRequestID {
		t.Fatalf("request_id = %q", envelope.Error["request_id"])
	}

	// The kind-only wrapper keeps its two-member error object.
	bare := httptest.NewRecorder()
	failure(bare, context.Background(), http.StatusBadGateway, "upstream_refused")
	if got, want := bare.Body.String(), "{\"error\":{\"type\":\"upstream_refused\"},\"type\":\"error\"}\n"; got != want {
		t.Fatalf("unidentified body = %q, want %q", got, want)
	}
}
