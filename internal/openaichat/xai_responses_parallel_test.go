package openaichat

import (
	"encoding/json"
	"io"
	"os"
	"testing"
)

func TestXAIResponsesParallelToolCallsPinned(t *testing.T) {
	raw, err := os.ReadFile("testdata/xai-responses/parallel-tool-calls.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Input, Body                     json.RawMessage
		URL, Method, Accept, WireAccept string
	}
	if json.Unmarshal(raw, &cases) != nil || len(cases) != 5 {
		t.Fatal("wrong fixed-source vectors")
	}
	for _, c := range cases {
		in, err := ParseXAIResponses(c.Input)
		if err != nil {
			t.Fatal(err)
		}
		out, err := PrepareXAIResponses("grok-4.7", in, []string{c.Accept})
		if err != nil {
			t.Fatal(err)
		}
		r, err := out.NewRequest(t.Context(), "fixture-only-key")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil || r.Method != c.Method || r.URL.String() != c.URL ||
			r.Header.Get("Accept") != c.WireAccept || r.Header.Get("Authorization") != "Bearer fixture-only-key" {
			t.Fatal("unexpected wire delivery contract", err)
		}
		sameResponseDoc(t, body, c.Body)
	}
}

func TestXAIResponsesRejectOtherParallelToolCallsBeforePreparation(t *testing.T) {
	const base = `{"model":"xai/grok-4.7","input":"plain",`
	for _, suffix := range []string{
		`"parallel_tool_calls":true`, `"parallel_tool_calls":null`, `"parallel_tool_calls":"false"`,
		`"parallel_tool_calls":0`, `"parallel_tool_calls":[]`, `"parallel_tool_calls":{}`,
		`"Parallel_Tool_Calls":false`,
		`"parallel_tool_calls":false,"parallel_tool_calls":false`,
		`"parallel_tool_calls":false,"parallel_tool_call\u0073":false`,
		`"parallel_tool_calls":false,"tools":[]`,
		`"parallel_tool_calls":false,"tool_choice":"auto"`,
		`"parallel_tool_calls":false,"tools":[{"type":"function","name":"a"},{"type":"function","name":"b"}]`,
		`"parallel_tool_calls":false,"tools":[{"type":"web_search","name":"search"}]`,
	} {
		if p, err := ParseXAIResponses([]byte(base + suffix + "}")); p != nil || err != ErrRequest {
			t.Fatalf("unexpected admission: %s", suffix)
		}
	}
	// Plain JSON whitespace must not change the boolean type.
	if p, err := ParseXAIResponses([]byte(base + "\"parallel_tool_calls\": \tfalse\n}")); p == nil || err != nil {
		t.Fatal("explicit false with legal JSON whitespace rejected")
	}
}
