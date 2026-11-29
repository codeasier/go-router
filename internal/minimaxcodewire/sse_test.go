package minimaxcodewire

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFramedStream(t *testing.T) {
	const start = "event: message_start\r\ndata: {\"type\":\"message_start\",\r\ndata: \"message\":{\"type\":\"message\",\"usage\":{\"input_tokens\":2}}}\r\n\r\n"
	const delta = "event: message_delta\ndata:{\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\n"
	const stop = "data: {\"type\":\"message_stop\"}\n\n"
	wire := ": hello\r\n\r\n" + start + delta + stop
	var out bytes.Buffer
	u, e := ScanSSE(context.Background(), io.NopCloser(strings.NewReader(wire)), len(wire), func(f []byte) error { _, e := out.Write(f); return e })
	p, n, ok := u.Totals()
	if e != nil || !ok || p != 2 || n != 7 || out.String() != wire {
		t.Fatal("framing or usage lost", e)
	}
	for _, bad := range []string{start + delta, start + delta + strings.TrimSuffix(stop, "\n"), start + "event: message_stop\ndata: {\"type\":\"ping\"}\n\n", start + "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"private-marker\"}}\n\n", strings.Repeat("x", 65<<10) + "\n\n"} {
		var out bytes.Buffer
		_, e := ScanSSE(context.Background(), io.NopCloser(strings.NewReader(bad)), len(bad), func(f []byte) error { _, e := out.Write(f); return e })
		if e == nil || strings.Contains(e.Error(), "private-marker") || strings.Contains(out.String(), "private-marker") {
			t.Fatal("invalid stream accepted or error leaked")
		}
	}
	if _, e := ScanSSE(context.Background(), io.NopCloser(strings.NewReader(wire)), len(wire)-1, nil); e == nil {
		t.Fatal("budget")
	}
	expected := errors.New("downstream closed")
	if _, e := ScanSSE(context.Background(), io.NopCloser(strings.NewReader(wire)), len(wire), func([]byte) error { return expected }); !errors.Is(e, expected) {
		t.Fatal("downstream error lost")
	}
}

type blockingBody struct {
	active chan struct{}
	done   chan struct{}
	closes atomic.Int32
}

func (b *blockingBody) Read([]byte) (int, error) {
	close(b.active)
	<-b.done
	return 0, io.ErrClosedPipe
}
func (b *blockingBody) Close() error {
	if b.closes.Add(1) == 1 {
		close(b.done)
	}
	return nil
}
func TestDisconnectClosesExactlyOnce(t *testing.T) {
	b := &blockingBody{active: make(chan struct{}), done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, e := ScanSSE(ctx, b, 4096, nil); result <- e }()
	select {
	case <-b.active:
	case <-time.After(2 * time.Second):
		t.Fatal("reader did not start")
	}
	cancel()
	select {
	case e := <-result:
		if !errors.Is(e, context.Canceled) || b.closes.Load() != 1 {
			t.Fatal(e, b.closes.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked on cancel")
	}
}

type countingReadCloser struct {
	io.Reader
	closes atomic.Int32
}

func (b *countingReadCloser) Close() error {
	b.closes.Add(1)
	return nil
}

func TestForwardCancellationClosesExactlyOnce(t *testing.T) {
	const start = "data: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"usage\":{\"input_tokens\":2}}}\n\n"
	const delta = "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\n"
	const terminal = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	const wire = start + delta + terminal
	for _, c := range []struct {
		name     string
		cancelAt string
		frames   int
	}{
		{name: "first_frame", cancelAt: start, frames: 1},
		{name: "terminal_frame", cancelAt: terminal, frames: 3},
		{name: "successful_completion", frames: 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			b := &countingReadCloser{Reader: strings.NewReader(wire)}
			var sent int
			u, err := ScanSSE(ctx, b, len(wire), func(frame []byte) error {
				sent++
				if string(frame) == c.cancelAt {
					cancel()
				}
				return nil
			})
			if c.cancelAt != "" {
				if !errors.Is(err, context.Canceled) || u != (Usage{}) {
					t.Fatalf("want canceled without usage, got %v, %+v", err, u)
				}
			} else if p, total, ok := u.Totals(); err != nil || !ok || p != 2 || total != 7 {
				t.Fatalf("success lost usage, err=%v prompt=%d total=%d", err, p, total)
			}
			if sent != c.frames || b.closes.Load() != 1 {
				t.Fatalf("unexpected frame count %d or close count %d", sent, b.closes.Load())
			}
		})
	}
}
