package codexflight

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
	writeFailure(w, identified(), http.StatusNotFound, "model_not_found", "Unknown Codex model")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d", w.Code)
	}
	detail := decodeError(t, w.Body.Bytes())
	if detail["message"] != "Unknown Codex model" || detail["code"] != "model_not_found" || detail["type"] != "invalid_request_error" {
		t.Fatalf("envelope = %v", detail)
	}
	if detail["request_id"] != envelopeRequestID {
		t.Fatalf("request_id = %q", detail["request_id"])
	}

	// The same payload is reused for a mid-stream response.failed frame.
	payload := failure(identified(), http.StatusBadGateway, "upstream_error", "Codex attempt did not produce a valid completion")
	inner, ok := payload["error"].(map[string]string)
	if !ok || inner["request_id"] != envelopeRequestID {
		t.Fatalf("mid-stream payload = %#v", payload)
	}

	bare := httptest.NewRecorder()
	writeFailure(bare, context.Background(), http.StatusNotFound, "model_not_found", "Unknown Codex model")
	if _, present := decodeError(t, bare.Body.Bytes())["request_id"]; present {
		t.Fatalf("unidentified envelope gained a member: %s", bare.Body.String())
	}
}
