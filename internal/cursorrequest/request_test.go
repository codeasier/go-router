package cursorrequest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var chosen = Selection{"cursor", "cursor", "picked-model"}

const good = `{"model":"picked-model","messages":[{"role":"user","content":"hi"}],"stream":true}`

func TestPinnedRunFrames(t *testing.T) {
	b, e := os.ReadFile("testdata/requests.json")
	if e != nil {
		t.Fatal(e)
	}
	var rows []struct {
		Name, ID, Hex string
		Body          json.RawMessage
	}
	if json.Unmarshal(b, &rows) != nil || len(rows) != 5 {
		t.Fatal("invalid oracle")
	}
	for _, tc := range rows {
		t.Run(tc.Name, func(t *testing.T) {
			m, e := project(chosen, tc.Body)
			if e != nil {
				t.Fatal(e)
			}
			got, e := runFrame(m, chosen.Model, tc.ID)
			if e != nil || hex.EncodeToString(got) != tc.Hex {
				t.Fatalf("Run differs from oracle: %v", e)
			}
		})
	}
}

func envelope(flag byte, p []byte) []byte {
	out := binary.BigEndian.AppendUint32([]byte{flag}, uint32(len(p)))
	return append(out, p...)
}
func fixture(t *testing.T, s string) []byte {
	t.Helper()
	v, e := hex.DecodeString(s)
	if e != nil {
		t.Fatal(e)
	}
	return v
}

// These plain protobuf examples are deliberately independent of request.go's field().
const textA = "00000000070a050a030a0141"
const textB = "00000000070a050a030a0142"
const terminal = "00000000040a027200"

// This is our own TLS listener with HTTP/2 negotiated, not Cursor. Confirm the
// selected typed body actually crosses a socket and both response chunks come
// back through RunText, with no intermediate JSON replacing protocol bytes.
func TestHTTP2TextSession(t *testing.T) {
	var calls atomic.Int32
	var idPattern = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.ProtoMajor != 2 || r.Method != "POST" || r.URL.Path != "/fixture" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected transport")
		}
		b, e := io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
			return
		}
		id := idPattern.Find(b)
		if len(id) == 0 {
			t.Error("missing v4 message id")
			return
		}
		var rows []struct{ Hex string }
		raw, e := os.ReadFile("testdata/requests.json")
		if e != nil {
			t.Error(e)
			return
		}
		if e = json.Unmarshal(raw, &rows); e != nil {
			t.Error(e)
			return
		}
		stable := bytes.ReplaceAll(b, id, []byte("00000000-0000-4000-8000-000000000001"))
		if hex.EncodeToString(stable) != rows[0].Hex {
			t.Error("outbound body differs from fixed reference")
			return
		}
		w.WriteHeader(200)
		for _, part := range []string{textA, textB, terminal} {
			v, _ := hex.DecodeString(part)
			w.Write(v)
			w.(http.Flusher).Flush()
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	var got []string
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	e := RunText(ctx, chosen, []byte(good), func(ctx context.Context, p []byte) (io.ReadCloser, error) {
		req, e := http.NewRequestWithContext(ctx, "POST", server.URL+"/fixture", bytes.NewReader(p))
		if e != nil {
			return nil, e
		}
		resp, e := server.Client().Do(req)
		if e != nil {
			return nil, e
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			return nil, ErrSession
		}
		return resp.Body, nil
	}, func(s string) error { got = append(got, s); return nil })
	if e != nil || strings.Join(got, ",") != "A,B" || calls.Load() != 1 {
		t.Fatalf("got %v %v calls %d", got, e, calls.Load())
	}
}

func TestDeniedBeforeOpen(t *testing.T) {
	cases := map[string]string{
		"unknown control": strings.Replace(good, `"stream":true`, `"endpoint":"elsewhere"`, 1),
		"duplicate":       strings.Replace(good, `"model":`, `"model":"other","model":`, 1),
		"selector-case":   strings.Replace(good, "model", "MODEL", 1), "tool-schema": strings.Replace(good, `"stream":true`, `"tools":[]`, 1),
		"wrong-model": strings.Replace(good, "picked-model", "other", 1),
		"structured":  strings.Replace(good, `"hi"`, `[]`, 1), "empty-text": strings.Replace(good, "hi", "", 1),
		"message-extension":  strings.Replace(good, `"role":`, `"tool_calls":[],"role":`, 1),
		"trailing-assistant": strings.Replace(good, "user", "assistant", 1), "empty-history": `{"model":"picked-model","messages":[]}`,
		"null-stream": strings.Replace(good, "true", "null", 1), "trailing-document": good + "{}",
		"too-many": `{"model":"picked-model","messages":[` + strings.Repeat(`{"role":"user","content":"a"},`, maxMessages) + `{"role":"user","content":"a"}]}`,
		"size":     strings.Repeat(" ", maxBody+1), "invalid-utf8": strings.Replace(good, "hi", "\xff", 1),
	}
	run := func(s Selection, b []byte) error {
		return RunText(context.Background(), s, b, func(context.Context, []byte) (io.ReadCloser, error) {
			t.Fatal("invalid request opened session")
			return nil, nil
		}, func(string) error { return nil })
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if e := run(chosen, []byte(input)); e != ErrRequest {
				t.Fatal(e)
			}
		})
	}
	for _, s := range []Selection{{}, {"cursor", "wrong", "picked-model"}, {"wrong", "cursor", "picked-model"}, {"cursor", "cursor", "auto"}, {"cursor", "cursor", "default"}} {
		if e := run(s, []byte(strings.Replace(good, "picked-model", s.Model, 1))); e != ErrRequest {
			t.Fatal(e)
		}
	}
}

type response struct {
	io.Reader
	closed int
}

func (r *response) Close() error { r.closed++; return nil }

func TestResponseStates(t *testing.T) {
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	_, _ = z.Write(fixture(t, textA)[5:])
	_ = z.Close()
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	a, end := fixture(t, textA), fixture(t, terminal)
	for _, x := range []struct {
		name string
		raw  []byte
		text string
		ok   bool
	}{
		{"plain", join(a, end), "A", true}, {"gzip", join(envelope(1, zipped.Bytes()), end), "A", true},
		{"terminal-only", end, "", false}, {"unknown", envelope(0, []byte{18, 0}), "", false},
		{"no-terminal", a, "A", false}, {"empty", nil, "", false}, {"server-action", join(a, envelope(0, []byte{18, 0}), end), "A", false},
		{"kv", envelope(0, []byte{34, 0}), "", false}, {"thinking", envelope(0, []byte{10, 2, 34, 0}), "", false},
		{"split-event", join(a, envelope(0, []byte{10, 4, 114, 0, 114, 0})), "A", false},
		{"trailer-then-data", join(envelope(2, []byte("{}")), a, end), "", false}, {"truncated", a[:len(a)-1], "", false},
		{"terminal-payload", join(a, envelope(0, []byte{10, 3, 114, 1, 0})), "A", false},
		{"bad-utf8", envelope(0, []byte{10, 5, 10, 3, 10, 1, 255}), "", false}, {"size", []byte{0, 1, 0, 0, 0}, "", false},
		{"frame-count", bytes.Repeat(envelope(0, []byte{10, 4, 10, 2, 10, 0}), maxEvents+1), "", false},
	} {
		t.Run(x.name, func(t *testing.T) {
			in := &response{Reader: bytes.NewReader(x.raw)}
			var got strings.Builder
			err := RunText(context.Background(), chosen, []byte(good), func(context.Context, []byte) (io.ReadCloser, error) { return in, nil }, func(s string) error { got.WriteString(s); return nil })
			if (err == nil) != x.ok || (!x.ok && err != ErrReply) || got.String() != x.text || in.closed != 1 {
				t.Fatalf("error=%v, text=%q, closed=%d", err, got.String(), in.closed)
			}
		})
	}
}

func TestCancellationAndErrors(t *testing.T) {
	t.Run("cancel-before-open", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		e := RunText(ctx, chosen, []byte(good), func(context.Context, []byte) (io.ReadCloser, error) { t.Fatal("unexpected open"); return nil, nil }, func(string) error { return nil })
		if e != context.Canceled {
			t.Fatal(e)
		}
	})
	t.Run("cancel-during-reply", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rd, wr := io.Pipe()
		defer wr.Close()
		started := make(chan struct{})
		result := make(chan error, 1)
		go func() {
			result <- RunText(ctx, chosen, []byte(good), func(context.Context, []byte) (io.ReadCloser, error) { close(started); return rd, nil }, func(string) error { return nil })
		}()
		<-started
		cancel()
		select {
		case err := <-result:
			if err != context.Canceled {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("read remained stuck")
		}
	})
	t.Run("transport-error", func(t *testing.T) {
		r := &response{Reader: strings.NewReader("")}
		e := RunText(context.Background(), chosen, []byte(good), func(context.Context, []byte) (io.ReadCloser, error) { return r, errors.New("private upstream detail") }, func(string) error { return nil })
		if e != ErrSession || r.closed != 1 {
			t.Fatal(e, r.closed)
		}
	})
	t.Run("caller-stops", func(t *testing.T) {
		r := &response{Reader: bytes.NewReader(fixture(t, textA))}
		stop := errors.New("receiver stopped")
		e := RunText(context.Background(), chosen, []byte(good), func(context.Context, []byte) (io.ReadCloser, error) { return r, nil }, func(string) error { return stop })
		if e != stop || r.closed != 1 {
			t.Fatal(e, r.closed)
		}
	})
}
