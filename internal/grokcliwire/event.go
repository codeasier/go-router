package grokcliwire

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"unicode/utf8"
)

// State describes one native Responses SSE frame; TransportDone is a framing
// sentinel, not proof the model completed. No client-facing text is invented.
type State uint8

const (
	Other State = iota
	Completed
	Failed
	TransportDone
)

type Event struct {
	State State
	// Only actually observed, nonnegative, safe-integer counters are returned.
	// For example an absent usage is distinguishable from a genuine zero.
	InputTokens, OutputTokens *uint64
}

const MaxFrame = 64 << 10

// ObserveFrame inspects one complete LF/CRLF SSE frame, not a stream of
// concatenated frames. Consumers keep an explicit Completed/Failed state; an
// EOF or bare [DONE] alone must not be reported as a successful model response.
func ObserveFrame(frame []byte) (Event, error) {
	if len(frame) > MaxFrame {
		return Event{}, ErrLimit
	}
	if !utf8.Valid(frame) {
		return Event{}, ErrInvalid
	}
	end := len(frame)
	var name string
	var payload []byte
	hasData, hasName, closed := false, false, false
	for pos := 0; pos < end; {
		off := bytes.IndexByte(frame[pos:], '\n')
		if off < 0 {
			return Event{}, ErrInvalid
		}
		line := bytes.TrimSuffix(frame[pos:pos+off], []byte{'\r'})
		pos += off + 1
		if bytes.ContainsRune(line, '\r') {
			return Event{}, ErrInvalid
		}
		if len(line) == 0 {
			if pos != end {
				return Event{}, ErrInvalid
			}
			closed = true
			break
		}
		field, value, _ := bytes.Cut(line, []byte{':'})
		value = bytes.TrimPrefix(value, []byte{' '})
		switch string(field) {
		case "event":
			if hasName || len(value) == 0 {
				return Event{}, ErrInvalid
			}
			hasName = true
			name = string(value)
		case "data":
			if hasData {
				payload = append(payload, '\n')
			}
			payload = append(payload, value...)
			hasData = true
		}
	}
	if !closed {
		return Event{}, ErrInvalid
	}
	if !hasData {
		if hasName {
			return Event{}, ErrInvalid
		}
		return Event{}, nil
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		if hasName {
			return Event{}, ErrInvalid
		}
		return Event{State: TransportDone}, nil
	}
	if !validEscapes(payload) {
		return Event{}, ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	v, e := readValue(dec, 0)
	if e != nil {
		return Event{}, e
	}
	if _, e := dec.Token(); e != io.EOF {
		return Event{}, ErrInvalid
	}
	body := fields(v)
	if body == nil {
		return Event{}, ErrInvalid
	}
	bodyType, ok := optionalString(body, "type")
	if !ok {
		return Event{}, ErrInvalid
	}
	// With two discriminators, a mismatched frame is ambiguous and cannot
	// certify completion. The two spellings of a success event are aliases;
	// otherwise require exact equality (including nonterminal events).
	if name != "" && bodyType != "" && name != bodyType &&
		!(completedEvent(name) && completedEvent(bodyType)) {
		return Event{}, ErrInvalid
	}
	if name == "" {
		name = bodyType
	}

	resp := fields(body["response"])
	if raw, exists := body["response"]; exists && raw != nil && resp == nil {
		return Event{}, ErrInvalid
	}
	status, ok := optionalString(resp, "status")
	if !ok {
		return Event{}, ErrInvalid
	}
	s := Other
	switch {
	case completedEvent(name):
		if status != "" && status != "completed" {
			return Event{}, ErrInvalid
		}
		s = Completed
	case name == "response.failed" || name == "error":
		if status != "" && status != "failed" {
			return Event{}, ErrInvalid
		}
		s = Failed
	case name == "":
		// A status-only terminal is legitimate; do not elevate a named
		// progress, incomplete or unknown event to completed/failed.
		switch status {
		case "completed":
			s = Completed
		case "failed":
			s = Failed
		}
	case status == "completed" || status == "failed":
		return Event{}, ErrInvalid
	}
	ev := Event{State: s}
	if s == Completed {
		u := fields(resp["usage"])
		ev.InputTokens = observedCount(u["input_tokens"])
		ev.OutputTokens = observedCount(u["output_tokens"])
	}
	return ev, nil
}
func completedEvent(name string) bool {
	return name == "response.completed" || name == "response.done"
}

func optionalString(o obj, field string) (string, bool) {
	v, present := o[field]
	if !present {
		return "", true
	}
	s, ok := v.(string)
	return s, ok && s != ""
}

func observedCount(v any) *uint64 {
	orig, ok := v.(number)
	if !ok {
		return nil
	}
	n, err := strconv.ParseUint(orig.literal, 10, 53)
	if err != nil {
		return nil
	}
	return &n
}
