package embeddingflight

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

func TestFailureCarriesTheRequestID(t *testing.T) {
	w := httptest.NewRecorder()
	failure(w, identified(), http.StatusNotFound, "unknown route")
	if w.Code != http.StatusNotFound || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status = %d, headers = %v", w.Code, w.Header())
	}
	detail := decodeError(t, w.Body.Bytes())
	if detail["message"] != "unknown route" || detail["request_id"] != envelopeRequestID {
		t.Fatalf("envelope = %v", detail)
	}
	bare := httptest.NewRecorder()
	failure(bare, context.Background(), http.StatusNotFound, "unknown route")
	if got, want := bare.Body.String(), "{\"error\":{\"message\":\"unknown route\"}}\n"; got != want {
		t.Fatalf("unidentified body = %q, want %q", got, want)
	}
}
