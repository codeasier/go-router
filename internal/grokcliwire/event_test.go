package grokcliwire

import (
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestEvent(t *testing.T) {
	for _, v := range []struct {
		name, wire string
		s          State
	}{
		{"lf", "data: {\"type\":\"response.completed\"}\n\n", Completed},
		{"crlf", "event: response.done\r\ndata: {}\r\n\r\n", Completed},
		{"type-fail", "data: {\"type\":\"response.failed\"}\n\n", Failed},
		{"error", "event: error\ndata: {}\n\n", Failed},
		{"status", "data: {\"response\":\ndata: {\"status\":\"completed\"}}\n\n", Completed},
		{"status-fail", "data: {\"response\":{\"status\":\"failed\"}}\n\n", Failed},
		{"partial", "data: {\"type\":\"response.incomplete\"}\n\n", Other},
		{"name-and-type-are-aliases", "event: response.completed\ndata: {\"type\":\"response.done\"}\n\n", Completed},
		{"heartbeat", ": ping\r\n\r\n", Other},
		{"sentinel", "data: [DONE]\n\n", TransportDone},
	} {
		t.Run(v.name, func(t *testing.T) {
			ev, e := ObserveFrame([]byte(v.wire))
			if e != nil || ev.State != v.s || ev.InputTokens != nil || ev.OutputTokens != nil {
				t.Fatalf("event %#v / %v", ev, e)
			}
		})
	}
}
func TestUsage(t *testing.T) {
	ev, e := ObserveFrame([]byte("data: {\"type\":\"response.done\",\"response\":{\"usage\":{\"input_tokens\":0,\"output_tokens\":42}}}\n\n"))
	if e != nil || ev.InputTokens == nil || *ev.InputTokens != 0 || ev.OutputTokens == nil || *ev.OutputTokens != 42 {
		t.Fatalf("%#v %v", ev, e)
	}
	ev, e = ObserveFrame([]byte("data: {\"type\":\"response.done\",\"response\":{\"usage\":{\"input_tokens\":-1,\"output_tokens\":\"42\"}}}\n\n"))
	if e != nil || ev.InputTokens != nil || ev.OutputTokens != nil {
		t.Fatal(ev, e)
	}
}
func TestEventGuard(t *testing.T) {
	for _, wire := range []string{"data: {}\n", "data: {}\n\ndata: {}\n\n", "event: response.completed\ndata: {\"response\":{\"status\":\"failed\"}}\n\n", "data: []\n\n", "data: {\"type\":1,\"type\":2}\n\n", "data: \r{}\n\n", "data: {}{}\n\n"} {
		if _, e := ObserveFrame([]byte(wire)); !errors.Is(e, ErrInvalid) {
			t.Fatal(wire, e)
		}
	}
	if _, e := ObserveFrame([]byte(strings.Repeat(" ", MaxFrame+1))); !errors.Is(e, ErrLimit) {
		t.Fatal(e)
	}
}
func TestTerminalReference(t *testing.T) {
	data, err := os.ReadFile("testdata/events.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name     string
		Chunk    json.RawMessage
		Terminal bool
	}
	if err = json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) != 32 {
		t.Fatalf("wrong terminal case count: %d", len(cases))
	}
	for i, c := range cases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			s := ""
			if c.Name != "" {
				s = "event: " + c.Name + "\n"
			}
			s += "data: " + string(c.Chunk) + "\n\n"
			ev, err := ObserveFrame([]byte(s))
			if err != nil {
				t.Fatal(err)
			}
			if (ev.State == Completed || ev.State == Failed) != c.Terminal {
				t.Fatalf("state=%d reference=%t", ev.State, c.Terminal)
			}
		})
	}
}
func TestLossyUsageNotInvented(t *testing.T) {
	for _, n := range []string{"9007199254740991.3", "9007199254740992", "1.25", "9e21", "-1"} {
		frame := []byte("data: {\"type\":\"response.done\",\"response\":{\"usage\":{\"input_tokens\":" + n + "}}}\n\n")
		ev, err := ObserveFrame(frame)
		if err != nil || ev.InputTokens != nil {
			t.Fatalf("%s: %#v %v", n, ev, err)
		}
	}
}

// Run protocol contradictions separately from the reference's permissive
// event-name-precedence vectors. No such frame may expose usage or terminal
// state even if enough fields look like successful output.
func TestConflictingEventDiscriminators(t *testing.T) {
	events := []string{"response.completed", "response.done", "response.failed", "error", "response.incomplete", "response.output_text.delta", "response.in_progress", "response.created"}
	for _, name := range events {
		for _, typ := range events {
			if name == typ || (name == "response.completed" && typ == "response.done") || (name == "response.done" && typ == "response.completed") {
				continue
			}
			t.Run(name+"/"+typ, func(t *testing.T) {
				wire := "event: " + name + "\r\ndata: {\"type\":\"" + typ + "\"}\r\n\r\n"
				got, err := ObserveFrame([]byte(wire))
				if got != (Event{}) || !errors.Is(err, ErrInvalid) {
					t.Fatalf("contradiction returned %#v, %v", got, err)
				}
			})
		}
	}
}

func TestContradictoryStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []string
	}{
		{"response.completed", []string{"failed", "incomplete", "in_progress", "queued", "cancelled", "unknown"}},
		{"response.done", []string{"failed", "incomplete", "in_progress"}},
		{"response.failed", []string{"completed", "incomplete", "in_progress", "unknown"}},
		{"error", []string{"completed", "incomplete"}},
		{"response.incomplete", []string{"completed", "failed"}},
		{"response.output_text.delta", []string{"completed", "failed"}},
		{"response.created", []string{"completed", "failed"}},
		{"extension", []string{"completed", "failed"}},
	} {
		for _, status := range tc.statuses {
			for _, inSSE := range []bool{false, true} {
				t.Run(tc.name+"/"+status+"/sse="+strconv.FormatBool(inSSE), func(t *testing.T) {
					wire := "data: {\"type\":\"" + tc.name + "\",\"response\":{\"status\":\"" + status + "\",\"usage\":{\"input_tokens\":37}}}\n\n"
					if inSSE {
						wire = "event: " + tc.name + "\n" + wire
					}
					got, err := ObserveFrame([]byte(wire))
					if got != (Event{}) || !errors.Is(err, ErrInvalid) {
						t.Fatalf("contradiction returned %#v, %v", got, err)
					}
				})
			}
		}
	}
}
func TestMalformedTerminalDiscriminators(t *testing.T) {
	for i, wire := range []string{
		"event: response.failed\nevent: response.completed\ndata: {}\n\n",
		"event: response.completed\nevent: response.completed\ndata: {}\n\n",
		"event: response.completed\ndata: [DONE]\n\n",
		"event: response.completed\n\n",
		"event: \ndata: {\"type\":\"response.completed\"}\n\n",
		"event: response.completed\ndata: {\"type\":null}\n\n",
		"event: response.completed\ndata: {\"type\":4}\n\n",
		"event: response.completed\ndata: {\"type\":\"\"}\n\n",
		"event: response.completed\ndata: {\"response\":\"completed\"}\n\n",
		"event: response.completed\ndata: {\"response\":{\"status\":null}}\n\n",
		"event: response.completed\ndata: {\"response\":{\"status\":7}}\n\n",
		"event: response.completed\ndata: {\"response\":{\"status\":\"\"}}\n\n",
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			got, err := ObserveFrame([]byte(wire))
			if got != (Event{}) || !errors.Is(err, ErrInvalid) {
				t.Fatalf("malformed frame returned %#v, %v", got, err)
			}
		})
	}
}
