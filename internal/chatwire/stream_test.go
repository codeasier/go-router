package chatwire

import (
	"bufio"
	"strings"
	"testing"
)

func readEvent(t *testing.T, raw string, typed bool) (Event, bool, int) {
	t.Helper()
	remaining := 1 << 20
	r := bufio.NewReader(strings.NewReader(raw))
	var (
		e  Event
		ok bool
	)
	if typed {
		e, ok = NextTypedEvent(r, &remaining)
	} else {
		e, ok = NextEvent(r, &remaining)
	}
	return e, ok, remaining
}

func TestNextEventAcceptsDataCommentsAndErrorEvents(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		data    string
		hasData bool
		errName string
		isError bool
	}{
		{"comment only", ": note\n\n", "", false, "", false},
		{"single data line", "data: {\"a\":1}\n\n", `{"a":1}`, true, "", false},
		{"multi-line data", "data: one\ndata: two\n\n", "one\ntwo", true, "", false},
		{"crlf", "data: x\r\n\r\n", "x", true, "", false},
		{"named error event", "event: error\ndata: {}\n\n", "{}", true, "error", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, ok, _ := readEvent(t, tc.raw, false)
			if !ok || e.HasData != tc.hasData || string(e.Data) != tc.data || e.Name != tc.errName || e.Error != tc.isError {
				t.Fatalf("event = %+v ok = %v", e, ok)
			}
			if string(e.Raw) != tc.raw {
				t.Fatalf("raw = %q, want %q", e.Raw, tc.raw)
			}
		})
	}
}

func TestNextEventRefusesEveryOtherField(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"id field", "id: 7\ndata: {}\n\n"},
		{"retry field", "retry: 100\n\n"},
		{"unknown field", "foo: bar\n\n"},
		{"named non-error event", "event: message\ndata: {}\n\n"},
		{"repeated event field", "event: error\nevent: error\n\n"},
		{"empty event name", "event:\ndata: {}\n\n"},
		{"unterminated frame", "data: {}\n"},
		{"unterminated comment", ": note\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if e, ok, _ := readEvent(t, tc.raw, false); ok {
				t.Fatalf("accepted %q as %+v", tc.raw, e)
			}
		})
	}
}

func TestNextTypedEventPermitsNamedEvents(t *testing.T) {
	e, ok, _ := readEvent(t, "event: message\ndata: {}\n\n", true)
	if !ok || e.Name != "message" || e.Error || string(e.Data) != "{}" {
		t.Fatalf("typed event = %+v ok = %v", e, ok)
	}
	if _, ok, _ := readEvent(t, "id: 7\ndata: {}\n\n", true); ok {
		t.Fatal("typed reader accepted an id field")
	}
	if _, ok, _ := readEvent(t, "event: error\nevent: error\n\n", true); ok {
		t.Fatal("typed reader accepted a repeated event field")
	}
}

func TestNextEventBoundsFramesAndRemainingBytes(t *testing.T) {
	oversized := "data: " + strings.Repeat("a", MaxEvent) + "\n\n"
	if e, ok, _ := readEvent(t, oversized, false); ok {
		t.Fatalf("accepted an oversized frame as %+v", e)
	}
	remaining := len("data: x\n\n") - 1
	r := bufio.NewReader(strings.NewReader("data: x\n\n"))
	if _, ok := NextEvent(r, &remaining); ok {
		t.Fatal("accepted a frame larger than the remaining budget")
	}
	remaining = 1 << 20
	r = bufio.NewReader(strings.NewReader("data: x\n\n"))
	if _, ok := NextEvent(r, &remaining); !ok {
		t.Fatal("refused a frame inside the budget")
	}
	if remaining != 1<<20-len("data: x\n\n") {
		t.Fatalf("remaining = %d, want %d", remaining, 1<<20-len("data: x\n\n"))
	}
}
