package openaichat

import (
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/catalog"
)

func TestOriginalResponsesUsage(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		known bool
	}{
		{`{"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}`, true},
		{`{"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`, true},
		{`{"usage":{"input_tokens":2,"output_tokens":1}}`, false},
		{`{"usage":{"input_tokens":null,"output_tokens":1,"total_tokens":3}}`, false},
		{`{"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3,"estimated":true}}`, false},
		{`{"usage":{"input_tokens":2,"input_tokens":2,"output_tokens":1,"total_tokens":3}}`, false},
		{`{"usage":{"input_tokens":2,"Input_tokens":2,"output_tokens":1,"total_tokens":3}}`, false},
		{`{"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":4}}`, false},
		{`{"usage":{"input_tokens":9223372036854775807,"output_tokens":1,"total_tokens":9223372036854775807}}`, false},
	} {
		u := observedUsage(catalog.ProtocolResponses, []byte(tc.raw))
		if (u != nil) != tc.known {
			t.Fatal("wrong original usage classification", tc.raw, u)
		}
		frame := `event: response.completed` + "\n" + `data: {"type":"response.completed","response":` + tc.raw + "}\n\n"
		if u := observedAggregateUsage(catalog.ProtocolResponses, []byte(frame), true); (u != nil) != tc.known {
			t.Fatal("wrong SSE usage classification", u)
		}
	}
	// An earlier progress counter never replaces a missing terminal counter.
	created := "data: " + `{"type":"response.created","response":{"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}` + "\n\n"
	terminal := "data: " + `{"type":"response.completed","response":{}}` + "\n\n"
	if u := observedAggregateUsage(catalog.ProtocolResponses, []byte(created+terminal), true); u != nil {
		t.Fatal("progress counter became final usage")
	}
	if u := observedUsage(catalog.ProtocolResponses, []byte(strings.ReplaceAll(`{"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`, "usage", "Usage"))); u != nil {
		t.Fatal("case folded usage")
	}
}
