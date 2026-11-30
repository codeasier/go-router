package openaichat

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

const opaqueText = "synthetic-field-not-for-output"

func xaiDeltaFixture(delta, finish string) []byte {
	return []byte(`{"id":"sample","object":"chat.completion.chunk","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}`)
}

func TestXAIResponsesOpaqueDeltaMatchesTextControl(t *testing.T) {
	const trailer = `{"id":"sample","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
	run := func(deltas ...[]byte) []byte {
		t.Helper()
		s := textStream{created: 99, budget: maxResponse}
		var out bytes.Buffer
		sink := func(b []byte) error { _, e := out.Write(b); return e }
		for _, raw := range append(deltas, xaiDeltaFixture(`{}`, `"stop"`), []byte(trailer), []byte("[DONE]")) {
			if err := s.consume(raw, sink); err != nil {
				t.Fatal("valid fixture failed", err)
			}
		}
		return out.Bytes()
	}
	control := run(xaiDeltaFixture(`{"role":"assistant","content":"Hi"}`, "null"), xaiDeltaFixture(`{"content":"!"}`, "null"))
	withOpaque := run(
		xaiDeltaFixture(`{"role":"assistant","reasoning_content":"`+opaqueText+`","content":null}`, "null"),
		xaiDeltaFixture(`{"role":"assistant","content":"Hi","reasoning_content":"`+opaqueText+`"}`, "null"),
		xaiDeltaFixture(`{"reasoning_content":"`+opaqueText+`"}`, "null"),
		xaiDeltaFixture(`{"content":"!"}`, "null"),
	)
	if !bytes.Equal(control, withOpaque) || !bytes.Contains(withOpaque, []byte("response.completed")) ||
		!bytes.Contains(withOpaque, []byte(`"total_tokens":10`)) || bytes.Contains(withOpaque, []byte(opaqueText)) ||
		bytes.Contains(withOpaque, []byte("reasoning_summary")) {
		t.Fatal("opaque delta affected public events, usage, or confidentiality")
	}
}

func TestXAIResponsesOpaqueOnlyCannotComplete(t *testing.T) {
	s := textStream{created: 99, budget: maxResponse}
	sink := func([]byte) error {
		t.Fatal("opened client stream without public output")
		return nil
	}
	if e := s.consume(xaiDeltaFixture(`{"reasoning_content":"`+opaqueText+`"}`, "null"), sink); e != nil ||
		s.started || s.seq != 0 || s.budget != maxResponse {
		t.Fatal("an opaque-only chunk was not silent", e)
	}
	if e := s.consume(xaiDeltaFixture(`{}`, `"stop"`), sink); e != ErrIncompleteSSE {
		t.Fatal("finish without public output", e)
	}
	if e := s.consume([]byte("[DONE]"), sink); e != ErrIncompleteSSE {
		t.Fatal("sentinel without usable terminal", e)
	}
}

func TestXAIResponsesOpaqueFieldStillRejectsInvalidShapes(t *testing.T) {
	for _, d := range []string{
		`{"reasoning_content":{}}`, `{"reasoning_content":[]}`, `{"reasoning_content":false}`, `{"reasoning_content":42}`,
		`{"reasoning_content":"x","reasoning_content":""}`, `{"reasoning_content":"\ud800"}`,
		`{"reasoning":"x"}`, `{"reasoning_details":"x"}`, `{"Reasoning_Content":"x"}`,
		`{"reasoning_content":"x","tool_calls":[{"index":0}]}`,
	} {
		s := textStream{created: 99, budget: maxResponse}
		if e := s.consume(xaiDeltaFixture(d, "null"), func([]byte) error { t.Fatal("invalid output"); return nil }); e != ErrInvalidResponse {
			t.Fatal("invalid shape accepted", e)
		}
	}
	s := textStream{created: 99, budget: maxResponse, declared: "weather"}
	if e := s.consume(xaiDeltaFixture(`{"reasoning_content":"`+opaqueText+`"}`, "null"), func([]byte) error {
		t.Fatal("changed declared function lane")
		return nil
	}); e != ErrInvalidResponse {
		t.Fatal("function-lane admission changed", e)
	}
}

func TestXAIResponsesOpaqueInputConsumesWireBudget(t *testing.T) {
	parsed, e := ParseXAIResponses([]byte(`{"model":"xai/grok-4.7","input":"hello","stream":true}`))
	if e != nil {
		t.Fatal(e)
	}
	p, e := PrepareXAIResponses("grok-4.7", parsed, nil)
	if e != nil {
		t.Fatal(e)
	}
	data := func(size int) string {
		return "data: " + string(xaiDeltaFixture(`{"reasoning_content":"`+opaqueText+strings.Repeat("x", size)+`"}`, "null")) + "\n\n"
	}
	validSuffix := "data: " + string(xaiDeltaFixture(`{"content":"visible"}`, `"stop"`)) + "\n\ndata: [DONE]\n\n"
	for _, c := range []struct{ size, repeat int }{{32, 1}, {64 << 10, 1}, {32 << 10, 33}} {
		t.Run(fmt.Sprintf("size-%d-repeat-%d", c.size, c.repeat), func(t *testing.T) {
			wire := strings.Repeat(data(c.size), c.repeat) + validSuffix
			var out bytes.Buffer
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}
			_, e := p.DecodeMedia(context.Background(), resp, func(_ string, b []byte) error { _, err := out.Write(b); return err })
			if c.size == 32 {
				if e != nil || !bytes.Contains(out.Bytes(), []byte("response.completed")) || !bytes.Contains(out.Bytes(), []byte("visible")) {
					t.Fatal("bounded positive control failed", e)
				}
			} else if e == nil || out.Len() != 0 {
				t.Fatal("discarded fields bypassed input budget", e)
			}
			if strings.Contains(fmt.Sprint(e), opaqueText) || bytes.Contains(out.Bytes(), []byte(opaqueText)) {
				t.Fatal("opaque content appeared in response or error")
			}
		})
	}
}
