package codexwire

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestPrepareUpstreamChat(t *testing.T) {
	raw := []byte(`{
		"model":"untrusted-model","stream":false,"session_id":"client-session","parallel_tool_calls":true,
		"service_tier":"fast","reasoning_effort":"high","max_completion_tokens":9,
		"tools":[{"type":"function","function":{"name":" lookup ","parameters":{"type":"object","pattern":"\\p{L}"},"strict":false}}],
		"messages":[
			{"role":"developer","content":[{"type":"text","text":"first"},{"type":"text","text":"second"}]},
			{"role":"system","content":"ignored"},
			{"role":"user","content":[{"type":"text","text":""},{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,eA==","detail":"high"}}]},
			{"role":"assistant","content":"","reasoning_content":"summary","encrypted_content":"opaque","tool_calls":[{"id":"call.a","function":{"name":" lookup ","arguments":{"z":9007199254740993,"a":2}}}]},
			{"role":"tool","tool_call_id":"call.a","content":[{"type":"text","text":"found "},{"z":1,"a":2}]}
		]}`)
	got, err := PrepareUpstream(raw, lane, selected, UpstreamOptions{Format: FormatChat})
	if err != nil || got.Format != FormatChat || got.ClientStreams || got.Lite || got.Compact || got.SessionID != refScope(lane, "client-session") {
		t.Fatalf("wrong Chat envelope: %+v, %v", got, err)
	}
	b, err := parseObject(got.Body)
	if err != nil {
		t.Fatal(err)
	}
	cacheKey := b["prompt_cache_key"]
	delete(b, "prompt_cache_key")
	want, err := parseObject([]byte(`{
		"model":"gpt-6.2-astra","stream":true,"store":false,"instructions":"first\nsecond",
		"service_tier":"priority","parallel_tool_calls":true,"reasoning":{"effort":"high","summary":"auto"},
		"include":["reasoning.encrypted_content"],
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}},"strict":false}],
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,eA==","detail":"high"}]},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"summary"}],"encrypted_content":"opaque"},
			{"type":"function_call","call_id":"calla","name":"lookup","arguments":"{\"z\":9007199254740993,\"a\":2}"},
			{"type":"function_call_output","call_id":"calla","output":"found {\"z\":1,\"a\":2}"}
		]}`))
	if err != nil || cacheKey != got.SessionID || !reflect.DeepEqual(b, want) {
		t.Fatalf("unexpected Chat body %s, err=%v", got.Body, err)
	}
}

func TestPrepareUpstreamTransport(t *testing.T) {
	const raw = `{"model":"untrusted","stream":true,"input":[
		{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"lookup"}]},
		{"role":"system","id":"msg_prefix","content":"keep"},
		{"role":"user","content":[{"type":"image_url","image_url":"https://example.invalid/image.png"}]},
		{"type":"item_reference","id":"rs_old"}],"parallel_tool_calls":true,"reasoning_effort":"minimal",
		"_autoCodexWebSearch":true,"_compact":true}`
	for _, tc := range []struct {
		name                       string
		aliasLite, search, compact bool
	}{
		{name: "native-lite", aliasLite: true},
		{name: "parallel-alias", compact: true},
		{name: "hosted-search", aliasLite: true, search: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := PrepareUpstream([]byte(raw), lane, Model{Upstream: "gpt-6.2-sol", Lite: tc.aliasLite}, UpstreamOptions{
				Compact: tc.compact, AutoWebSearch: tc.search, BaseModelLite: true, ReasoningLevels: []string{"low", "medium", "high", "xhigh", "max"},
			})
			lite := tc.aliasLite && !tc.search
			if err != nil || p.Lite != lite || p.Compact != tc.compact || p.ClientStreams == tc.compact || p.Format != FormatResponses {
				t.Fatalf("unexpected envelope: %+v, %v", p, err)
			}
			b, err := parseObject(p.Body)
			if err != nil || b["model"] != "gpt-6.2-sol" || b["parallel_tool_calls"] != !lite || object(b["reasoning"])["effort"] != "low" {
				t.Fatalf("unexpected body: %s, %v", p.Body, err)
			}
			items := arr(b["input"])
			if lite {
				if len(items) != 3 || object(items[0])["type"] != "additional_tools" || b["tools"] != nil || object(items[1])["id"] != "msg_prefix" {
					t.Fatalf("expected native Lite prefix: %s", p.Body)
				}
				items = items[1:]
			}
			if len(items) != 2 || object(items[0])["role"] != "developer" || (!lite && object(items[0])["id"] != nil) {
				t.Fatalf("expected filtered history: %s", p.Body)
			}
			if !lite && (len(arr(b["tools"])) == 0 || searchIn(arr(b["tools"])) != tc.search || object(b["reasoning"])["context"] != nil) {
				t.Fatalf("expected ordinary Responses tools: %s", p.Body)
			}
			image := object(arr(object(items[1])["content"])[0])
			if image["type"] != "input_image" || image["image_url"] != "https://example.invalid/image.png" || image["detail"] != "auto" {
				t.Fatalf("unexpected image: %s", p.Body)
			}
		})
	}
}

func TestPrepareUpstreamScopedSession(t *testing.T) {
	headers := http.Header{"X-Session-Id": {" header "}, "X-Client-Request-Id": {"discard"}}
	p, err := PrepareUpstream([]byte(`{"prompt_cache_key":"explicit-cache","session_id":"body"}`), lane, selected, UpstreamOptions{Headers: headers})
	b, _ := parseObject(p.Body)
	if err != nil || p.SessionID != refScope(lane, "header") || b["prompt_cache_key"] != refScope(lane, "explicit-cache") {
		t.Fatalf("unexpected explicit session/cache: %+v, %v", p, err)
	}
	prepare := func(s Scope, assistant, reqID, workspace string) string {
		t.Helper()
		raw := []byte(`{"input":[{"role":"assistant","content":"` + assistant + `"}]}`)
		p, err := PrepareUpstream(raw, s, selected, UpstreamOptions{WorkspaceID: workspace, Headers: http.Header{"X-Client-Request-Id": {reqID}}})
		if err != nil {
			t.Fatal(err)
		}
		return p.SessionID
	}
	prefix := strings.Repeat("x", 50)
	base := prepare(lane, prefix, "1", "workspace")
	if base != prepare(lane, prefix+"suffix", "2", "other") ||
		base == prepare(lane, prefix[:49], "3", "workspace") ||
		base == prepare(Scope{Provider: "codex-backup", Connection: lane.Connection}, prefix, "1", "workspace") ||
		base == prepare(Scope{Provider: lane.Provider, Connection: "other"}, prefix, "1", "workspace") {
		t.Fatal("unstable or unscoped assistant identity")
	}
}
