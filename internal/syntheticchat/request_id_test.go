package syntheticchat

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

func TestWriteErrorCarriesTheRequestID(t *testing.T) {
	w := httptest.NewRecorder()
	writeError(w, identified(), http.StatusNotFound, "model_not_found", "Unknown synthetic model")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d", w.Code)
	}
	detail := decodeError(t, w.Body.Bytes())
	if detail["code"] != "model_not_found" || detail["type"] != "synthetic_chat_error" || detail["message"] != "Unknown synthetic model" {
		t.Fatalf("envelope = %v", detail)
	}
	if detail["request_id"] != envelopeRequestID {
		t.Fatalf("request_id = %q", detail["request_id"])
	}
	bare := httptest.NewRecorder()
	writeError(bare, context.Background(), http.StatusNotFound, "model_not_found", "Unknown synthetic model")
	if _, present := decodeError(t, bare.Body.Bytes())["request_id"]; present {
		t.Fatalf("unidentified envelope gained a member: %s", bare.Body.String())
	}
}
