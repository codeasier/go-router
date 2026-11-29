package openaichat

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Offline golden cases from the native OpenAI translator in 9router 39a793a.
func TestNativeChatFilterGolden(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"do not forward message continuity blobs", `{"messages":[{"role":"assistant","content":"previous","encrypted_content":"synthetic-stash","reasoning_encrypted_content":"synthetic-reasoning","metadata":{"encrypted_content":"nested-semantic-value"}},{"role":"user","content":"next"}]}`, `{"messages":[{"role":"assistant","content":"previous","metadata":{"encrypted_content":"nested-semantic-value"}},{"role":"user","content":"next"}]}`},
		{"blocks", `{"messages":[{"role":"user","content":" \ufeff "},{"role":"user","content":[{"type":"thinking","thinking":"hidden"},{"type":"redacted_thinking","data":"hidden"},{"type":"text","signature":"sig","cache_control":{"type":"ephemeral"},"text":"ok"},{"type":"image_url","image_url":{"url":"sample"},"other":10000000000000000001}]}]}`, `{"messages":[{"role":"user","content":[{"type":"text","text":"ok"},{"type":"image_url","image_url":{"url":"sample"},"other":10000000000000000001}]}]}`},
		{"drop empty arrays and keep tool", `{"messages":[{"role":"user","content":[{"type":"text","text":""},{"type":"unknown"}]},{"role":"tool","content":"  ","tool_call_id":"a"}]}`, `{"messages":[{"role":"tool","content":"  ","tool_call_id":"a"}]}`},
		{"hybrid calls", `{"messages":[],"tools":[{"name":"a","input_schema":{"type":"object"}},{"functionDeclarations":[{"name":"b","description":"d"},{"name":"c","parameters":{"type":"array"}}]}],"tool_choice":{"type":"any"}}`, `{"messages":[],"tools":[{"type":"function","function":{"name":"a","description":"","parameters":{"type":"object"}}},{"type":"function","function":{"name":"b","description":"d","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"c","description":"","parameters":{"type":"array"}}}],"tool_choice":"required"}`},
		{"no messages leaves hybrid tools alone", `{"tools":[{"name":"a","description":"d"}],"tool_choice":{"type":"tool","name":"a"}}`, `{"tools":[{"name":"a","description":"d"}],"tool_choice":{"type":"tool","name":"a"}}`},
		{"choice", `{"messages":[],"tool_choice":{"type":"tool","name":"a"}}`, `{"messages":[],"tool_choice":{"type":"function","function":{"name":"a"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f map[string]json.RawMessage
			_ = json.Unmarshal([]byte(tc.in), &f)
			if err := completeNativeChatFilter(f); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(f)
			var got, want any
			if !decodeNative(b, &got) || !decodeNative([]byte(tc.want), &want) || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %s want %s", b, tc.want)
			}
		})
	}
}
