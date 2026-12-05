package singlepilot

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

const streamChunk = `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"upstream"}}]}` + "\n\n"

func streamRoutes(t *testing.T, upstream string, calls *int) http.Handler {
	t.Helper()
	h, err := routes("custom", []string{"a"}, "https://provider.invalid/v1/", "fixture",
		journalFunc(func(attemptlog.Intent) error { return nil }),
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			*calls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(upstream)),
			}, nil
		}), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func streamRequest() *http.Request {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"custom/a","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestInterruptedChatStreamEndsWithAnErrorEvent(t *testing.T) {
	calls := 0
	w := httptest.NewRecorder()
	streamRoutes(t, streamChunk, &calls).ServeHTTP(w, streamRequest())
	body := w.Body.String()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" || calls != 1 {
		t.Fatalf("status %d media %q calls %d", w.Code, w.Header().Get("Content-Type"), calls)
	}
	if !strings.HasPrefix(body, streamChunk) {
		t.Fatalf("committed frame lost: %q", body)
	}
	want := "event: error\ndata: " + `{"error":{"code":"incomplete_upstream_stream","message":"upstream stream did not complete"}}` + "\n\n"
	if !strings.HasSuffix(body, want) {
		t.Fatalf("body = %q, want suffix %q", body, want)
	}
	if strings.Contains(body, "[DONE]") {
		t.Fatal("interrupted stream fabricated a terminal frame")
	}
}

func TestUpstreamStreamErrorBecomesAnIdentifiedErrorEvent(t *testing.T) {
	for _, tc := range []struct{ name, frame, code, message string }{
		{"named event", "event: error\ndata: {\"error\":{\"message\":\"sensitive-upstream-detail\"}}\n\n", "upstream_error", "upstream reported an error during the stream"},
		{"error payload", "data: {\"error\":{\"message\":\"sensitive-upstream-detail\"}}\n\n", "upstream_error", "upstream reported an error during the stream"},
		{"invalid frame", "id: 7\ndata: {\"object\":\"chat.completion.chunk\"}\n\n", "incomplete_upstream_stream", "upstream stream did not complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			w := httptest.NewRecorder()
			streamRoutes(t, streamChunk+tc.frame, &calls).ServeHTTP(w, streamRequest())
			body := w.Body.String()
			want := "event: error\ndata: " + `{"error":{"code":"` + tc.code + `","message":"` + tc.message + `"}}` + "\n\n"
			if w.Code != http.StatusOK || calls != 1 || !strings.HasSuffix(body, want) {
				t.Fatalf("status %d calls %d body %q, want suffix %q", w.Code, calls, body, want)
			}
			if strings.Contains(body, "sensitive-upstream-detail") || strings.Contains(body, "[DONE]") {
				t.Fatalf("upstream metadata or fabricated terminal frame leaked: %q", body)
			}
		})
	}
}

func TestStreamErrorEventCarriesTheRequestID(t *testing.T) {
	calls := 0
	identifiedRecorder := httptest.NewRecorder()
	streamRoutes(t, streamChunk, &calls).ServeHTTP(identifiedRecorder, streamRequest().WithContext(identified()))
	want := "event: error\ndata: " + `{"error":{"code":"incomplete_upstream_stream","message":"upstream stream did not complete","request_id":"` + envelopeRequestID + `"}}` + "\n\n"
	if !strings.HasSuffix(identifiedRecorder.Body.String(), want) {
		t.Fatalf("identified body = %q, want suffix %q", identifiedRecorder.Body.String(), want)
	}
	bare := httptest.NewRecorder()
	streamRoutes(t, streamChunk, &calls).ServeHTTP(bare, streamRequest())
	if strings.Contains(bare.Body.String(), "request_id") {
		t.Fatalf("uninstrumented body gained an identifier: %q", bare.Body.String())
	}
}

type notifyRecorder struct {
	*httptest.ResponseRecorder
	once  sync.Once
	wrote chan struct{}
}

func (n *notifyRecorder) Write(b []byte) (int, error) {
	n.once.Do(func() { close(n.wrote) })
	return n.ResponseRecorder.Write(b)
}

func TestCancelledClientWritesNoErrorEvent(t *testing.T) {
	reader, writer := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	h, err := routes("custom", []string{"a"}, "https://provider.invalid/v1/", "fixture",
		journalFunc(func(attemptlog.Intent) error { return nil }),
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       reader,
			}, nil
		}), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	rec := &notifyRecorder{ResponseRecorder: httptest.NewRecorder(), wrote: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(rec, streamRequest().WithContext(ctx))
		close(done)
	}()
	go func() {
		_, _ = writer.Write([]byte(streamChunk))
		<-ctx.Done()
		_ = writer.CloseWithError(context.Canceled)
	}()
	<-rec.wrote
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after the client cancelled")
	}
	body := rec.Body.String()
	if calls != 1 || !strings.Contains(body, "upstream") || strings.Contains(body, "event: error") || strings.Contains(body, "[DONE]") {
		t.Fatalf("cancelled stream body = %q (calls %d)", body, calls)
	}
}

func TestNonStreamFailureKeepsItsJSONEnvelope(t *testing.T) {
	calls := 0
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"custom/a"}`))
	req.Header.Set("Content-Type", "application/json")
	streamRoutes(t, `{"object":"chat.completion","choices":[]}`, &calls).ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway || calls != 1 || strings.Contains(w.Body.String(), "event: error") {
		t.Fatalf("status %d calls %d body %q", w.Code, calls, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `{"error":{"message":"invalid upstream response"}}`) {
		t.Fatalf("JSON refusal changed shape: %q", w.Body.String())
	}
}
