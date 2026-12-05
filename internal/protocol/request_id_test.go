package protocol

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

func TestConversionFailureCarriesTheRequestID(t *testing.T) {
	w := httptest.NewRecorder()
	conversionFailure(w, identified(), http.StatusBadRequest)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", w.Code)
	}
	want := `{"error":{"type":"invalid_request_error","message":"protocol conversion failed","request_id":"` + envelopeRequestID + `"}}`
	if got := w.Body.String(); got != want {
		t.Fatalf("body = %s, want %s", got, want)
	}
	bare := httptest.NewRecorder()
	conversionFailure(bare, context.Background(), http.StatusBadRequest)
	if got, want := bare.Body.String(), `{"error":{"type":"invalid_request_error","message":"protocol conversion failed"}}`; got != want {
		t.Fatalf("unidentified body = %s, want %s", got, want)
	}
}
