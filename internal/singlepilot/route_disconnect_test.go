package singlepilot

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

type captureJournal struct {
	mu       sync.Mutex
	intents  []attemptlog.Intent
	outcomes []attemptlog.Outcome
}

func (c *captureJournal) RecordIntent(in attemptlog.Intent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.intents = append(c.intents, in)
	return nil
}

func (c *captureJournal) RecordOutcome(_ string, o attemptlog.Outcome) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outcomes = append(c.outcomes, o)
	return nil
}

func (c *captureJournal) snapshot() ([]attemptlog.Intent, []attemptlog.Outcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]attemptlog.Intent(nil), c.intents...), append([]attemptlog.Outcome(nil), c.outcomes...)
}

type trackedBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *trackedBody) Close() error {
	b.closes.Add(1)
	return nil
}

func TestClientDisconnectClosesTheUpstreamBody(t *testing.T) {
	reader, writer := io.Pipe()
	body := &trackedBody{Reader: reader}
	log := &captureJournal{}
	var upstreamCtx context.Context
	h, err := routes("custom", []string{"a"}, "https://provider.invalid/v1/", "fixture", log,
		roundTripFunc(func(r *http.Request) (*http.Response, error) {
			upstreamCtx = r.Context()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       body,
			}, nil
		}), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	release := make(chan struct{})
	go func() {
		_, _ = writer.Write([]byte(streamChunk))
		<-release
		_ = writer.CloseWithError(io.ErrUnexpectedEOF)
	}()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"custom/a","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	first := make([]byte, len(streamChunk))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("first frame: %v", err)
	}
	if string(first) != streamChunk {
		t.Fatalf("first frame = %q", first)
	}
	resp.Body.Close()
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, outcomes := log.snapshot()
		if len(outcomes) == 1 && body.closes.Load() == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	intents, outcomes := log.snapshot()
	if len(intents) != 1 || len(outcomes) != 1 {
		t.Fatalf("intents %d outcomes %d", len(intents), len(outcomes))
	}
	if outcomes[0].Execution != attemptlog.Unknown || outcomes[0].Complete {
		t.Fatalf("outcome = %+v, want an incomplete UNKNOWN attempt", outcomes[0])
	}
	if got := body.closes.Load(); got != 1 {
		t.Fatalf("upstream body closes = %d, want exactly 1", got)
	}
	if upstreamCtx == nil || upstreamCtx.Err() == nil {
		t.Fatal("client disconnect did not reach the upstream request context")
	}
}
