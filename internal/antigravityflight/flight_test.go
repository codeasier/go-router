package antigravityflight

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/codeasier/go-router/internal/attemptlog"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const model = "gemini-pro-agent"
const query = `{"model":"gemini-pro-agent","messages":[{"role":"user","content":"private-query"}]}`
const first = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"一"}]}}]}}`
const final = `{"response":{"candidates":[{"content":{"parts":[{"text":"二"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4,"totalTokenCount":7}}}`

func sse(v string) string { return "data: " + v + "\n\n" }

type intentFunc func(attemptlog.Intent) error

func (f intentFunc) RecordIntent(in attemptlog.Intent) error        { return f(in) }
func (f intentFunc) RecordOutcome(string, attemptlog.Outcome) error { return nil }
func newHandler(model, connection string, record func(attemptlog.Intent) error, exchange Exchange) http.Handler {
	return handlerWithLog(model, connection, intentFunc(record), exchange)
}
func newJournal(t *testing.T) (string, *attemptlog.Journal) {
	t.Helper()
	d := t.TempDir()
	if e := os.Chmod(d, 0700); e != nil {
		t.Fatal(e)
	}
	j, e := attemptlog.Create(d)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = j.Close() })
	return d, j
}
func post(h http.Handler, q string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(q))
	r.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, r)
	return w
}
func TestReference(t *testing.T) {
	data, e := os.ReadFile("testdata/oracle.json")
	if e != nil {
		t.Fatal(e)
	}
	var rows []struct {
		Query, Contents, Frame json.RawMessage
		Text                   []string
		Finish                 string
		Usage                  *counts
	}
	if json.Unmarshal(data, &rows) != nil || len(rows) != 24 {
		t.Fatal("oracle")
	}
	for i, row := range rows {
		t.Run(fmt.Sprintf("%02d", i), func(t *testing.T) {
			if row.Query != nil {
				body, _, e := prepare(row.Query, model)
				var got struct{ Contents []content }
				var want []content
				if e != nil || json.Unmarshal(body, &got) != nil || json.Unmarshal(row.Contents, &want) != nil || !reflect.DeepEqual(got.Contents, want) {
					t.Fatalf("contents differ: %v %s", e, body)
				}
				return
			}
			f, e := readFrame(row.Frame)
			if e != nil || !reflect.DeepEqual(f.text, row.Text) || row.Finish != f.finish || !reflect.DeepEqual(f.usage, row.Usage) {
				t.Fatal("response differs", f, e)
			}
		})
	}
}
func TestHTTPToJournalToClient(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			d, j := newJournal(t)
			var calls atomic.Int32
			var bodyDigest [32]byte
			var capturedBody string
			h, e := New(model, "test-connection", j, func(ctx context.Context, m string, b []byte) (io.ReadCloser, error) {
				if !calls.CompareAndSwap(0, 1) || m != model {
					return nil, errors.New("wrong dispatch")
				}
				capturedBody = string(b)
				bodyDigest = sha256.Sum256(b)
				return io.NopCloser(strings.NewReader(sse(first) + sse(final))), nil
			})
			if e != nil {
				t.Fatal(e)
			}
			srv := httptest.NewServer(h)
			defer srv.Close()
			q := strings.TrimSuffix(query, "}") + fmt.Sprintf(`,"stream":%t}`, stream)
			res, e := srv.Client().Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(q))
			if e != nil {
				t.Fatal(e)
			}
			b, e := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != 200 || e != nil {
				t.Fatal(res.StatusCode, e, string(b))
			}
			var doc struct {
				ID      string
				Usage   *counts
				Choices []struct {
					Message struct{ Content string }
					Delta   map[string]string
					Finish  string `json:"finish_reason"`
				}
			}
			if !stream {
				if json.Unmarshal(b, &doc) != nil || doc.Choices[0].Message.Content != "一二" || doc.Choices[0].Finish != "stop" || doc.Usage == nil || doc.Usage.Total != 7 {
					t.Fatal(string(b))
				}
			} else {
				events := strings.Split(strings.TrimSpace(string(b)), "\n\n")
				if len(events) != 5 || events[4] != "data: [DONE]" {
					t.Fatal(string(b))
				}
				var seq []string
				for _, event := range events[:4] {
					doc.Choices = nil
					if json.Unmarshal([]byte(strings.TrimPrefix(event, "data: ")), &doc) != nil || len(doc.Choices) != 1 {
						t.Fatal(event)
					}
					c := doc.Choices[0]
					seq = append(seq, c.Delta["role"]+c.Delta["content"]+c.Finish)
				}
				if strings.Join(seq, "/") != "assistant/一/二/stop" || doc.Usage == nil || doc.Usage.Total != 7 {
					t.Fatal(seq, doc.Usage)
				}
			}
			if capturedBody != `{"contents":[{"role":"user","parts":[{"text":"private-query"}]}]}` || calls.Load() != 1 {
				t.Fatal("unexpected upstream body or attempts")
			}
			// A fresh journal (not just an in-memory counter) must recover this exact body digest.
			if e = j.Close(); e != nil {
				t.Fatal(e)
			}
			j2, e := attemptlog.Open(d)
			if e != nil {
				t.Fatal(e)
			}
			defer j2.Close()
			id := strings.TrimPrefix(doc.ID, "chatcmpl-")
			rec, ok, e := j2.Lookup(id)
			if !ok || e != nil || rec.Intent.BodyDigest != bodyDigest || rec.Intent.ConnectionID != "test-connection" {
				t.Fatal("durability", e)
			}
		})
	}
}
func TestFailClosedAndNoRetries(t *testing.T) {
	_, j := newJournal(t)
	var calls int
	h, _ := New(model, "conn", j, func(context.Context, string, []byte) (io.ReadCloser, error) {
		calls++
		return nil, errors.New("secret-upstream")
	})
	for _, q := range []string{strings.Replace(query, "private-query", `x","content":"secret`, 1), strings.Replace(query, "user", "system", 1), strings.Replace(query, model, "unbound", 1), strings.Replace(query, "private-query", `x","tool_calls":"secret`, 1), strings.Replace(query, `"model"`, `"Model"`, 1), strings.TrimSuffix(query, "}") + `,"stream":null}`} {
		if w := post(h, q); w.Code != 400 || calls != 0 {
			t.Fatal(q, w.Code, calls)
		}
	}
	if w := post(h, query); w.Code != 502 || strings.Contains(w.Body.String(), "secret") || calls != 1 {
		t.Fatal(w.Code, calls, w.Body)
	}
	_ = j.Close()
	if w := post(h, query); w.Code != 503 || calls != 1 {
		t.Fatal(w.Code, calls)
	}
}
func TestTruncatedAndUnsupported(t *testing.T) {
	for _, raw := range []string{"data: " + final, sse(first) + sse(`{"error":{"message":"never-expose-upstream"}}`), sse(strings.Replace(first, `"text":"一"`, `"thought":true,"text":"never-expose-upstream"`, 1)), sse(strings.Replace(final, `"finishReason":"STOP"`, `"finishReason":"STOP","finishReason":"INVALID"`, 1)), sse(strings.Repeat("!", 65536))} {
		_, j := newJournal(t)
		h, _ := New(model, "conn", j, func(context.Context, string, []byte) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(raw)), nil
		})
		for _, stream := range []bool{true, false} {
			q := strings.TrimSuffix(query, "}") + fmt.Sprintf(`,"stream":%t}`, stream)
			w := post(h, q)
			if (w.Code != 502 && !(w.Code == 200 && stream && strings.Contains(w.Body.String(), "event: error"))) || strings.Contains(w.Body.String(), "[DONE]") || strings.Contains(w.Body.String(), "never-expose-upstream") {
				t.Fatal(w.Code, w.Body)
			}
		}
	}
}

type notifyingBody struct {
	*io.PipeReader
	closed chan struct{}
	n      atomic.Int32
}

func (b *notifyingBody) Close() error {
	if b.n.Add(1) == 1 {
		close(b.closed)
	}
	return b.PipeReader.Close()
}
func TestCancelClosesBlockedRead(t *testing.T) {
	_, j := newJournal(t)
	pr, pw := io.Pipe()
	defer pw.Close()
	b := &notifyingBody{PipeReader: pr, closed: make(chan struct{})}
	started := make(chan struct{})
	done := make(chan struct{})
	h, _ := New(model, "conn", j, func(context.Context, string, []byte) (io.ReadCloser, error) { close(started); return b, nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", strings.NewReader(query))
	r.Header.Set("Content-Type", "application/json")
	go func() { h.ServeHTTP(httptest.NewRecorder(), r); close(done) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("exchange never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancel failed to unblock read")
	}
	if b.n.Load() != 1 {
		t.Fatal("unclosed/double closed")
	}
}
func TestPartialUsageNeverBecomesZeroOrStale(t *testing.T) {
	for _, f := range []string{`"usageMetadata":{"promptTokenCount":2}`, `"usageMetadata":{}`} {
		_, j := newJournal(t)
		a := strings.Replace(first, `"candidates"`, `"usageMetadata":{"candidatesTokenCount":0,"promptTokenCount":1,"totalTokenCount":1},"candidates"`, 1)
		b := strings.Replace(final, `"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4,"totalTokenCount":7}`, f, 1)
		h, _ := New(model, "conn", j, func(context.Context, string, []byte) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(sse(a) + sse(b))), nil
		})
		w := post(h, query)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"usage":null`) {
			t.Fatal(w.Code, w.Body)
		}
	}
	for _, u := range []string{
		`{"promptTokenCount":"3"}`,
		`{"totalTokenCount":-1}`,
		`{"candidatesTokenCount":null}`,
		`{"promptTokenCount":1,"totalTokenCount":0,"candidatesTokenCount":0}`,
		`{"promptTokenCount":5,"totalTokenCount":2}`,
		`{"candidatesTokenCount":5,"totalTokenCount":2}`,
		`{"promptTokenCount":9223372036854775807,"candidatesTokenCount":1}`,
	} {
		if _, e := usage([]byte(u)); e == nil {
			t.Fatal(u)
		}
	}
}

func TestFlightDeadlineAtJournalBarrier(t *testing.T) {
	for _, disconnected := range []bool{false, true} {
		t.Run(fmt.Sprintf("client_disconnected=%t", disconnected), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var recorded int
				h := newHandler(model, "conn", func(attemptlog.Intent) error {
					recorded++
					if disconnected {
						cancel()
					}
					// Synctest advances the real handler's 30s deadline
					// without wall-clock delay or replacing its timeout.
					time.Sleep(31 * time.Second)
					return nil
				}, func(context.Context, string, []byte) (io.ReadCloser, error) {
					t.Fatal("dispatched after journal exceeded deadline")
					return nil, nil
				})
				r := httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", strings.NewReader(query))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				w.Code = 0 // Distinguish no status/write from a sent 200.
				h.ServeHTTP(w, r)
				if recorded != 1 {
					t.Fatalf("recorded %d intents, want exactly one", recorded)
				}
				if disconnected {
					if w.Code != 0 || w.Body.Len() != 0 || len(w.Header()) != 0 {
						t.Fatal("wrote to disconnected client", w.Code, w.Body)
					}
				} else if ctx.Err() != nil || w.Code != http.StatusServiceUnavailable || !json.Valid(w.Body.Bytes()) {
					t.Fatal("live client did not get an explicit 503 JSON error", ctx.Err(), w.Code, w.Body)
				}
			})
		})
	}
}
