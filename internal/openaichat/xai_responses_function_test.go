package openaichat

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestXAIResponsesFunctionRejectsBeforeDispatch(t *testing.T) {
	decl := `{"type":"function","name":"weather"}`
	call := `{"type":"function_call","call_id":"call_a","id":"fc_call_a","name":"weather","arguments":"{}"}`
	result := `{"type":"function_call_output","call_id":"call_a","output":"ok"}`
	for name, extra := range map[string]string{
		"parallel": `"input":"hi","tools":[` + decl + "," + decl + `]`, "named-choice": `"input":"hi","tools":[` + decl + `],"tool_choice":{"type":"function","name":"weather"}`,
		"unknown-choice": `"input":"hi","tools":[` + decl + `],"tool_choice":"guess"`, "unspecified-tools": `"input":"hi","tool_choice":"required"`,
		"hosted": `"input":"hi","tools":[{"type":"web_search"}]`, "custom": `"input":"hi","tools":[{"type":"custom","name":"weather"}]`,
		"duplicated-name":    `"input":"hi","tools":[{"type":"function","name":"a","name":"b"}]`,
		"unsupported-schema": `"input":"hi","tools":[{"type":"function","name":"a","parameters":{"type":"object","properties":{"x":{"$ref":"https://invalid.example/schema"}}}}]`,
		"duplicate-schema":   `"input":"hi","tools":[{"type":"function","name":"a","parameters":{"type":"object","properties":{"a":{"type":"string"},"a":{"type":"boolean"}}}}]`,
		"unmatched-output":   `"input":[` + result + `]`, "unmatched-call": `"input":[` + call + `]`, "different-id": `"input":[` + call + "," + strings.ReplaceAll(result, "call_a", "call_b") + `]`,
		"reused-id": `"input":[` + call + "," + result + "," + call + "," + result + `]`, "unequal-item-id": `"input":[` + strings.Replace(call, "fc_call_a", "fc_x", 1) + "," + result + `]`,
		"invalid-previous-args": `"input":[` + strings.Replace(call, `"{}"`, `"{"`, 1) + "," + result + `]`,
		"non-string-output":     `"input":[` + call + "," + strings.Replace(result, `"ok"`, `{}`, 1) + `]`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, e := ParseXAIResponses([]byte(`{"model":"xai/grok-4.7",` + extra + `}`)); e == nil {
				t.Fatal("accepted outside subset")
			}
		})
	}
}

func TestXAIResponsesFunctionInvalidReply(t *testing.T) {
	const c = `{"id":"call_a","type":"function","function":{"name":"weather","arguments":"{}"}}`
	doc := func(call, reason string) []byte {
		return []byte(`{"object":"chat.completion","choices":[{"message":{"role":"assistant","content":null,"tool_calls":[` + call + `]},"finish_reason":"` + reason + `"}]}`)
	}
	for _, row := range []struct{ name, call, finish, decl string }{
		{"unsolicited", c, "tool_calls", ""}, {"unknown", c, "tool_calls", "other"}, {"truncated", c, "length", "weather"},
		{"parallel", c + "," + c, "tool_calls", "weather"}, {"arguments", strings.Replace(c, `"{}"`, `"[]"`, 1), "tool_calls", "weather"},
		{"id", strings.Replace(c, "call_a", "call/a", 1), "tool_calls", "weather"}, {"wrong-kind", strings.Replace(c, `"type":"function"`, `"type":"custom"`, 1), "tool_calls", "weather"},
	} {
		t.Run(row.name, func(t *testing.T) {
			if _, e := responseJSON(doc(row.call, row.finish), 1, row.decl); e == nil {
				t.Fatal("accepted invalid reply")
			}
		})
	}
}

func TestXAIResponsesFunctionIncompleteStream(t *testing.T) {
	start := `{"index":0,"id":"call_a","function":{"name":"weather","arguments":"{"}}`
	c := func(call, finish string) string {
		return `{"object":"chat.completion.chunk","choices":[{"delta":{"tool_calls":[` + call + `]},"finish_reason":` + finish + `}]}`
	}
	text := `{"object":"chat.completion.chunk","choices":[{"delta":{"content":"hi"}}]}`
	for name, frames := range map[string][]string{
		"missing-finish": {c(start, "null"), "[DONE]"}, "unclosed-json": {c(start, `"tool_calls"`)}, "id-changes": {c(start, "null"), c(`{"index":0,"id":"call_b"}`, "null")},
		"name-changes": {c(start, "null"), c(`{"index":0,"function":{"name":"different"}}`, "null")},
		"missing-name": {c(`{"index":0,"id":"call_a"}`, `"tool_calls"`)}, "early-args": {c(`{"index":0,"function":{"arguments":"{}"}}`, "null")},
		"non-zero-index": {c(strings.Replace(start, `"index":0`, `"index":1`, 1), "null")}, "parallel": {c(start+","+start, "null")}, "mixed-text": {c(start, "null"), text},
		"mixed-call": {text, c(start, "null")}, "wrong-finish": {c(start, `"stop"`)},
		"null-index":   {c(start, "null"), c(`{"index":null,"function":{"arguments":"}"}}`, `"tool_calls"`)},
		"wrong-index":  {c(start, "null"), c(`{"index":"0","function":{"arguments":"}"}}`, `"tool_calls"`)},
		"wrong-id":     {c(start, "null"), c(`{"index":0,"id":false}`, "null")},
		"wrong-type":   {c(start, "null"), c(`{"index":0,"type":[]}`, "null")},
		"wrong-fn":     {c(start, "null"), c(`{"index":0,"function":23}`, "null")},
		"wrong-name":   {c(start, "null"), c(`{"index":0,"function":{"name":[]}}`, "null")},
		"wrong-args":   {c(start, "null"), c(`{"index":0,"function":{"arguments":{}}}`, "null")},
		"invalid-role": {c(start, "null"), `{"object":"chat.completion.chunk","choices":[{"delta":{"role":"tool"}}]}`},
		"wrong-role":   {c(start, "null"), `{"object":"chat.completion.chunk","choices":[{"delta":{"role":true}}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := textStream{created: 1, budget: maxResponse, declared: "weather"}
			failed := false
			for _, frame := range frames {
				if e := s.consume([]byte(frame), func(out []byte) error {
					if strings.Contains(string(out), `"type":"response.completed"`) {
						t.Fatal("false success")
					}
					return nil
				}); e != nil {
					failed = true
					break
				}
			}
			if !failed {
				t.Fatal("no failure")
			}
		})
	}
	s := textStream{budget: maxResponse, declared: "weather"}
	for _, x := range []string{start, `{"index":0,"function":{"arguments":` + string(mustFunctionQuoted(strings.Repeat("a", 65536))) + `}}`} {
		e := s.consume([]byte(c(x, "null")), func([]byte) error { return nil })
		if x == start && e != nil {
			t.Fatal(e)
		}
		if x != start && e == nil {
			t.Fatal("unbounded arguments")
		}
	}
}

func mustFunctionQuoted(v string) []byte { b, _ := json.Marshal(v); return b }
