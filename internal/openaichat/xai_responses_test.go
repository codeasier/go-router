package openaichat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
)

func sameResponseDoc(t *testing.T, raw []byte, want json.RawMessage) {
	t.Helper()
	var got, exp any
	if json.Unmarshal(raw, &got) != nil || json.Unmarshal(want, &exp) != nil || !reflect.DeepEqual(got, exp) {
		t.Fatalf("got %s\nwant %s", raw, want)
	}
}
func TestXAIResponsesPinnedSource(t *testing.T) {
	raw, err := os.ReadFile("testdata/xai-responses/reference.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Requests []struct {
			Input, Body                     json.RawMessage
			URL, Method, Accept, WireAccept string
		}
		JSON []struct {
			Input, Output json.RawMessage
			Declared      []string
		}
		Streams []struct {
			Name       string
			EventsFrom *int `json:"events_from"`
			Declared   []string
			Chunks     []json.RawMessage
			Events     []struct {
				Event string
				Data  json.RawMessage
			}
		}
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Requests) != 12 || len(v.JSON) != 5 || len(v.Streams) != 10 {
		t.Fatal("missing fixed-source vectors")
	}
	for i, c := range v.Requests {
		t.Run(fmt.Sprintf("request/%d", i), func(t *testing.T) {
			g, err := ParseXAIResponses(c.Input)
			if err != nil {
				t.Fatal(err)
			}
			p, err := PrepareXAIResponses("grok-4.7", g, []string{c.Accept})
			if err != nil {
				t.Fatal(err)
			}
			r, err := p.NewRequest(t.Context(), "fixture-only-key")
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			if r.URL.String() != c.URL || r.Method != c.Method || r.Header.Get("Accept") != c.WireAccept || r.Header.Get("Authorization") != "Bearer fixture-only-key" {
				t.Fatal("different outbound")
			}
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			sameResponseDoc(t, b, c.Body)
		})
	}
	for i, c := range v.JSON {
		t.Run(fmt.Sprintf("json/%d", i), func(t *testing.T) {
			b, e := responseJSON(c.Input, 1700000000, strings.Join(c.Declared, ""))
			if e != nil {
				t.Fatal(e)
			}
			sameResponseDoc(t, b, c.Output)
		})
	}
	for i, c := range v.Streams {
		name := c.Name
		if name == "" {
			name = fmt.Sprint(i)
		}
		t.Run("sse/"+name, func(t *testing.T) {
			if c.EventsFrom != nil {
				if j := *c.EventsFrom; j < 0 || j >= i || len(c.Events) != 0 {
					t.Fatal("invalid event reference")
				}
				c.Events = v.Streams[*c.EventsFrom].Events
			}
			if len(c.Events) == 0 {
				t.Fatal("missing event oracle")
			}
			s := textStream{created: 1700000000, budget: maxResponse, declared: strings.Join(c.Declared, "")}
			j := 0
			sink := func(frame []byte) error {
				if j >= len(c.Events) {
					t.Fatal("extra event")
				}
				ev := c.Events[j]
				j++
				prefix := []byte("event: " + ev.Event + "\ndata: ")
				if !bytes.HasPrefix(frame, prefix) || !bytes.HasSuffix(frame, []byte("\n\n")) {
					t.Fatalf("wrong frame: %s", frame)
				}
				sameResponseDoc(t, frame[len(prefix):], ev.Data)
				return nil
			}
			for _, v := range c.Chunks {
				if e := s.consume(v, sink); e != nil {
					t.Fatal(e)
				}
			}
			if e := s.consume([]byte("[DONE]"), sink); e != nil {
				t.Fatal(e)
			}
			if j != len(c.Events) {
				t.Fatal("missing events")
			}
		})
	}
}
func TestXAIResponsesStrictSubsets(t *testing.T) {
	for _, input := range []string{`{"model":"xai/m","input":"a","input":"b"}`, `{"model":"xai/m","input":"","stream":false}`, `{"model":"xai/m","input":"a","store":true}`, `{"model":"xai/m","input":"a","tools":[]}`, `{"model":"xai/m","input":"a","stream":null}`, `{"model":"xai/m","input":"a","previous_response_id":"id"}`, `{"model":"xai/m","input":[{"role":"user","role":"assistant","content":"a"}]}`, `{"model":"xai/m","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.invalid"}]}]}`, `{"model":"xai/m","input":"\ud800"}`, `{"model":"xai/m","input":"a","max_output_tokens":-1}`, strings.Repeat(" ", maxRequest+1)} {
		if _, e := ParseXAIResponses([]byte(input)); e == nil {
			t.Fatalf("accepted %q", input[:min(160, len(input))])
		}
	}
	stop := func(data string) error {
		s := textStream{created: 99, budget: 64 << 10}
		return s.consume([]byte(data), func([]byte) error { return nil })
	}
	for _, data := range []string{`[DONE]`, `{"object":"chat.completion.chunk","choices":[{"delta":{"tool_calls":[{"index":0}]}}]}`, `{"object":"chat.completion.chunk","choices":[{"delta":{"reasoning_content":"x"}}]}`, `{"object":"chat.completion.chunk","choices":[{"delta":{"content":"<think>x"}}]}`, `{"object":"chat.completion.chunk","choices":[{"delta":{"content":"a","content":"b"}}]}`, `{"object":"chat.completion.chunk","choices":[],"usage":{}}`} {
		if stop(data) == nil {
			t.Fatalf("accepted %s", data)
		}
	}
	// No entrypoint for a response.success on EOF, truncation or budget failure.
	s := textStream{created: 99, budget: 8}
	if s.consume([]byte(`{"object":"chat.completion.chunk","choices":[{"delta":{"content":"hello"}}]}`), func([]byte) error { t.Fatal("over-budget frame written"); return nil }) == nil {
		t.Fatal("accepted over-budget frame")
	}
}
