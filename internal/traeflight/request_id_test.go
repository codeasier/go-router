package traeflight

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

func TestFailCarriesTheRequestID(t *testing.T) {
	w := httptest.NewRecorder()
	fail(w, identified(), http.StatusBadGateway)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", w.Code)
	}
	want := `{"error":{"type":"api_error","message":"Trae request not completed","request_id":"` + envelopeRequestID + `"}}`
	if got := w.Body.String(); got != want {
		t.Fatalf("body = %s, want %s", got, want)
	}
	bare := httptest.NewRecorder()
	fail(bare, context.Background(), http.StatusBadGateway)
	if got, want := bare.Body.String(), `{"error":{"type":"api_error","message":"Trae request not completed"}}`; got != want {
		t.Fatalf("unidentified body = %s, want %s", got, want)
	}
}
