package codexwire

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func evt(s, p string) string { return "event: " + s + "\ndata: " + p + "\n\n" }

const created = `{"type":"response.created","response":{"id":"resp_1","created_at":42}}`
const complete = `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":7,"output_tokens":4,"total_tokens":11}}}`

func read(t *testing.T, input string, emit func(Event) error) (Result, error) {
	t.Helper()
	return Read(context.Background(), io.NopCloser(strings.NewReader(input)), emit)
}
func TestPinnedAggregation(t *testing.T) {
	f, e := os.Open("testdata/response.jsonl")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	n := 0
	for s.Scan() {
		var v struct {
			Name, Wire string
			Want       json.RawMessage
		}
		if e := json.Unmarshal(s.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		for _, crlf := range []bool{false, true} {
			t.Run(v.Name, func(t *testing.T) {
				p := v.Wire
				if crlf {
					p = strings.ReplaceAll(p, "\n", "\r\n")
				}
				r, e := read(t, p, nil)
				if e != nil {
					t.Fatal(e)
				}
				raw, _ := json.Marshal(r)
				a, _ := parseObject(raw)
				b, _ := parseObject(v.Want)
				if !reflect.DeepEqual(a, b) {
					t.Errorf("got %s want %s", raw, v.Want)
				}
			})
			n++
		}
	}
	if s.Err() != nil || n != 8 {
		t.Errorf("fixtures=%d, err=%v", n, s.Err())
	}
}
func TestReadForwardingAndStops(t *testing.T) {
	p := evt("response.created", created) + evt("response.output_text.delta", `{"type":"response.output_text.delta","delta":"z"}`) + evt("response.completed", complete) + evt("error", `{"type":"error"}`)
	var got []string
	var held [][]byte
	r, e := read(t, p, func(v Event) error { got = append(got, v.Type); held = append(held, v.Data); return nil })
	if e != nil || r.Usage == nil || r.Usage.Total == nil || *r.Usage.Total != 11 || strings.Join(got, ",") != "response.created,response.output_text.delta,response.completed" || string(held[0]) != created || string(held[2]) != complete {
		t.Error("lost streaming semantics", e, got)
	}
	errStop := errors.New("client canceled emission")
	_, e = read(t, p, func(v Event) error { return errStop })
	if e != errStop {
		t.Error("destination stop not respected")
	}
}
func TestErrorsNeverProduceSuccess(t *testing.T) {
	cases := []struct {
		name, p string
		want    error
	}{
		{"premature", evt("response.created", created), ErrIncomplete}, {"done-alone", "data: [DONE]\n\n", ErrIncomplete},
		{"failed", evt("response.failed", `{"type":"response.failed","response":{"error":{"message":"sensitive fixture"}}}`), ErrProvider},
		{"incomplete", evt("response.incomplete", `{"type":"response.incomplete"}`), ErrProvider},
		{"anonymous-completed", evt("response.completed", `{"type":"response.completed","response":{}}`), ErrResponse},
		{"conflict", evt("response.failed", complete), ErrResponse}, {"duplicate", evt("response.completed", `{"type":"response.created","type":"response.completed"}`), ErrResponse},
		{"bad-usage", evt("response.completed", strings.ReplaceAll(complete, "7", "-7")), ErrResponse},
		{"huge-index", evt("response.output_item.done", `{"output_index":999999999,"item":{}}`), ErrResponse},
		{"bad-json", "data: not json\n\n", ErrResponse}, {"oversize", "data: " + strings.Repeat("a", maxBody+1) + "\n\n", ErrResponse},
	}
	for _, v := range cases {
		t.Run(v.name, func(t *testing.T) {
			r, e := read(t, v.p, nil)
			if !errors.Is(e, v.want) || r.ID != "" || strings.Contains(e.Error(), "sensitive") {
				t.Errorf("result=%v err=%v", r, e)
			}
		})
	}
}

type closeCounter struct {
	*io.PipeReader
	calls atomic.Int32
}

func (r *closeCounter) Close() error { r.calls.Add(1); return r.PipeReader.Close() }
func TestCancelInterruptsBlockedRead(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	body := &closeCounter{PipeReader: r}
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	go func() { _, e := Read(ctx, body, nil); ch <- e }()
	if _, e := w.Write([]byte(": accepted\n")); e != nil {
		t.Fatal(e)
	}
	cancel()
	select {
	case e := <-ch:
		if !errors.Is(e, context.Canceled) || body.calls.Load() != 1 {
			t.Fatalf("error=%v closes=%d", e, body.calls.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("blocked read did not stop")
	}
}

func TestAggregateUsagePresence(t *testing.T) {
	for _, tt := range []struct{ name, field, want string }{
		{"omitted", "", `null`},
		{"null", `,"usage":null`, `null`},
		{"empty", `,"usage":{}`, `{}`},
		{"partial", `,"usage":{"input_tokens":2,"output_tokens":3}`, `{"input_tokens":2,"output_tokens":3}`},
		{"partial-zero", `,"usage":{"output_tokens":0}`, `{"output_tokens":0}`},
		{"all-zero", `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}`, `{"input_tokens":0,"output_tokens":0,"total_tokens":0}`},
		{"uncoerced-total", `,"usage":{"total_tokens":7}`, `{"total_tokens":7}`},
		{"cache-and-reasoning-details", `,"usage":{"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":3}}`, `{"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":3}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := `{"type":"response.completed","response":{"id":"resp_1","status":"completed"` + tt.field + `}}`
			r, e := read(t, evt("response.completed", p), nil)
			if e != nil {
				t.Fatal(e)
			}
			b, e := json.Marshal(r.Usage)
			if e != nil || string(b) != tt.want {
				t.Fatalf("usage = %s, want %s: %v", b, tt.want, e)
			}
		})
	}
	for _, v := range []string{`{"input_tokens":null}`, `{"output_tokens":-1}`, `{"total_tokens":"0"}`, `{"total_tokens":1.5}`, `{"total_tokens":9223372036854775808}`} {
		p := `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":` + v + `}}`
		if r, e := read(t, evt("response.completed", p), nil); e != ErrResponse || r.ID != "" {
			t.Errorf("usage %s: %+v, %v", v, r, e)
		}
	}
}

func TestOnlySeparatorCommitsTerminalEvent(t *testing.T) {
	for _, tt := range []struct{ name, payloadSuffix string }{
		{"no-newline", ""}, {"one-LF", "\n"}, {"one-CRLF", "\r\n"}, {"bare-CR-at-EOF", "\n\r"}, {"comment-without-separator", "\n: comment\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := evt("response.created", created) + "event: response.completed\ndata: " + complete + tt.payloadSuffix
			delivered := 0
			r, e := read(t, p, func(evt Event) error {
				if evt.Type == "response.completed" {
					delivered++
				}
				return nil
			})
			if e != ErrIncomplete || r.ID != "" || delivered != 0 {
				t.Fatalf("result=%+v, err=%v, terminal deliveries=%d", r, e, delivered)
			}
		})
	}
}

func TestTerminalEmitCancelsContext(t *testing.T) {
	for _, waitClose := range []bool{false, true} {
		t.Run(map[bool]string{false: "no-wait", true: "overlap-close"}[waitClose], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r, w := io.Pipe()
			defer w.Close()
			body := &signalingClose{PipeReader: r, closed: make(chan struct{})}
			write := make(chan error, 1)
			go func() {
				_, e := w.Write([]byte(evt("response.created", created) + evt("response.completed", complete)))
				write <- e
			}()
			count := 0
			res, e := Read(ctx, body, func(e Event) error {
				if e.Type == "response.completed" {
					count++
					cancel()
					if waitClose {
						select {
						case <-body.closed:
						case <-time.After(time.Second):
							return errors.New("body did not close on cancellation")
						}
					}
				}
				return nil
			})
			<-write
			if e != context.Canceled || res.ID != "" || count != 1 || body.calls.Load() != 1 {
				t.Fatalf("result=%+v, err=%v, delivered=%d, closes=%d", res, e, count, body.calls.Load())
			}
		})
	}
}

type signalingClose struct {
	*io.PipeReader
	closed chan struct{}
	calls  atomic.Int32
}

func (r *signalingClose) Close() error {
	e := r.PipeReader.Close()
	if r.calls.Add(1) == 1 {
		close(r.closed)
	}
	return e
}

func TestTerminalCoherence(t *testing.T) {
	for _, tt := range []struct {
		name, event, data string
		want              error
	}{
		{"created-cannot-complete", "response.created", `{"type":"response.created","response":{"id":"resp_1","status":"completed"}}`, ErrResponse},
		{"unknown-cannot-complete", "response.future_event", `{"type":"response.future_event","response":{"id":"resp_1","status":"completed"}}`, ErrResponse},
		{"nonterminal-status", "response.done", `{"type":"response.done","response":{"id":"resp_1","status":"in_progress"}}`, ErrResponse},
		{"unknown-status", "response.completed", `{"type":"response.completed","response":{"id":"resp_1","status":"future_success"}}`, ErrResponse},
		{"numeric-type-and-status", "response.done", `{"type":4,"response":{"id":"resp_1","status":19}}`, ErrResponse},
		{"numeric-type", "response.done", `{"type":4,"response":{"id":"resp_1"}}`, ErrResponse},
		{"null-type", "response.done", `{"type":null,"response":{"id":"resp_1"}}`, ErrResponse},
		{"empty-type", "response.done", `{"type":"","response":{"id":"resp_1"}}`, ErrResponse},
		{"numeric-status", "response.done", `{"type":"response.done","response":{"id":"resp_1","status":19}}`, ErrResponse},
		{"null-status", "response.completed", `{"type":"response.completed","response":{"id":"resp_1","status":null}}`, ErrResponse},
		{"empty-status", "response.completed", `{"type":"response.completed","response":{"id":"resp_1","status":""}}`, ErrResponse},
		{"bad-id-type", "response.completed", `{"response":{"id":73,"status":"completed"}}`, ErrResponse},
		{"missing-id-with-prior-id", "response.completed", `{"response":{"status":"completed"}}`, ErrResponse},
		{"different-id", "response.completed", `{"response":{"id":"resp_other","status":"completed"}}`, ErrResponse},
		{"completed-error", "response.completed", `{"type":"response.completed","response":{"id":"resp_1","status":"completed","error":{"message":"private fixture"}}}`, ErrProvider},
		{"done-error", "response.done", `{"type":"response.done","response":{"id":"resp_1","error":"private fixture"}}`, ErrProvider},
		{"top-level-error", "response.completed", `{"type":"response.completed","response":{"id":"resp_1","status":"completed"},"error":{"message":"private fixture"}}`, ErrProvider},
		{"failed-status", "response.done", `{"type":"response.done","response":{"id":"resp_1","status":"failed"}}`, ErrProvider},
		{"incomplete-status", "response.completed", `{"response":{"id":"resp_1","status":"incomplete"}}`, ErrProvider},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := []string{}
			r, e := read(t, evt("response.created", created)+evt(tt.event, tt.data), func(v Event) error { got = append(got, v.Type); return nil })
			if !errors.Is(e, tt.want) || r.ID != "" || !reflect.DeepEqual(got, []string{"response.created"}) {
				t.Fatalf("result=%+v error=%v events=%v", r, e, got)
			}
			if strings.Contains(e.Error(), "private fixture") {
				t.Fatal("upstream error text escaped")
			}
		})
	}
}

func TestCoherentTerminalForms(t *testing.T) {
	for _, tt := range []struct{ name, header, data string }{
		{"explicit-null", "response.completed", `{"type":"response.completed","response":{"id":"resp_1","status":"completed","error":null},"error":null}`},
		{"statusless-reference-done", "response.done", `{"type":"response.done","response":{"id":"resp_1"}}`},
		{"event-only", "response.done", `{"response":{"id":"resp_1"}}`},
		{"body-type-only", "", `{"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wire := "data: " + tt.data + "\n\n"
			if tt.header != "" {
				wire = evt(tt.header, tt.data)
			}
			got := []Event{}
			r, e := read(t, wire, func(v Event) error { got = append(got, v); return nil })
			if e != nil || r.ID != "resp_1" || r.Status != "completed" || len(got) != 1 || string(got[0].Data) != tt.data {
				t.Fatalf("result=%+v error=%v events=%v", r, e, got)
			}
		})
	}
}
