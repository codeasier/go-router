package singlepilot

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

func TestRejectCarriesTheRequestID(t *testing.T) {
	w := httptest.NewRecorder()
	reject(w, identified(), http.StatusBadGateway, "invalid upstream response")
	if w.Code != http.StatusBadGateway || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status = %d, headers = %v", w.Code, w.Header())
	}
	detail := decodeError(t, w.Body.Bytes())
	if detail["message"] != "invalid upstream response" || detail["request_id"] != envelopeRequestID {
		t.Fatalf("envelope = %v", detail)
	}
	bare := httptest.NewRecorder()
	reject(bare, context.Background(), http.StatusBadGateway, "invalid upstream response")
	if got, want := bare.Body.String(), "{\"error\":{\"message\":\"invalid upstream response\"}}\n"; got != want {
		t.Fatalf("unidentified body = %q, want %q", got, want)
	}
}
