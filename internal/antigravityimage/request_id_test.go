package antigravityimage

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
	reject(w, identified(), http.StatusBadGateway)
	if w.Code != http.StatusBadGateway || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status = %d, headers = %v", w.Code, w.Header())
	}
	want := `{"error":{"message":"image request could not be completed","request_id":"` + envelopeRequestID + `"}}`
	if got := w.Body.String(); got != want {
		t.Fatalf("body = %s, want %s", got, want)
	}
	bare := httptest.NewRecorder()
	reject(bare, context.Background(), http.StatusBadGateway)
	if got, want := bare.Body.String(), `{"error":{"message":"image request could not be completed"}}`; got != want {
		t.Fatalf("unidentified body = %s, want %s", got, want)
	}
}
