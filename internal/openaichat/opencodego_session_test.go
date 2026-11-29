package openaichat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func ocInput(t *testing.T, suffix string) *ParsedRequest {
	t.Helper()
	in, err := ParseClientRequest([]byte(`{"model":"fixture"` + suffix + `}`))
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func ocResolved(t *testing.T, r *OpenCodeGoSessionResolver, key string, h http.Header, p *ParsedRequest) OpenCodeGoSession {
	t.Helper()
	s, err := r.Resolve(key, h, p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Fixed reference: codeasier/9router@39a793a282629ad8f1bfd6ce703e5dad26be700a,
// resolveSessionId(scope=opencode-go) → detectClientTool →
// OpenCodeGoExecutor.prepareRequestCredentials; no network or real credentials.
func TestOpenCodeGoSessionReference(t *testing.T) {
	r := NewOpenCodeGoSessionResolver()
	for _, tc := range []struct {
		name, fields     string
		headers          http.Header
		seed, tool, wire string
	}{
		{"claude-meta", `,"metadata":{"user_id":"account_session_abc-123"},"request":{"sessionId":42},"prompt_cache_key":"later"`, http.Header{"X-Session-Id": {"later"}, "X-Claude-Code-Session-Id": {"later"}, "User-Agent": {"DeepSeek-TUI"}}, "claude:abc-123", "deepseek-tui", "ses_5b346a6a6cb78872d8ac33809afbef5a"},
		{"claude-encoded-meta", `,"metadata":{"user_id":"{\"session_id\":\"from-json\"}"},"userAgent":"antigravity"`, http.Header{"user-agent": {"claude-code"}}, "claude:from-json", "antigravity", "ses_bd383cf3155d07f5ac7d1bbba15d5129"},
		{"anti-number", `,"request":{"sessionId":17.5}`, http.Header{"x-session-id": {"later"}, "x-initiator": {"USER"}}, "antigravity:17.5", "github-copilot", "ses_d513029cd9cc60b9c3b33a47009f954d"},
		{"anti-request", `,"requestId":"prefix/abcdefab-1234-abcd-9876-abcdefabcdef/suffix"`, http.Header{"originator": {"Codex_Desktop"}}, "antigravity:abcdefab-1234-abcd-9876-abcdefabcdef", "codex", "ses_f098c2bf5168fddd98661bd7cc1b1453"},
		{"ordered-body", `,"conversation_id":"sess","session_id":"body-first"`, nil, "body-first", "", "ses_dad29f7b3ebc7b589c6cb720a6285609"},
		{"opencode-allows-request-id", `,"metadata":{"user_id":"plain"}`, http.Header{"X-Client-Request-ID": {"per-call"}}, "per-call", "", "ses_56d3d0a0011245a07198cde709234b8e"},
		{"metadata", `,"metadata":{"user_id":"plain"}`, http.Header{"User-Agent": {"gemini-cli"}}, "plain", "gemini-cli", "ses_f6a21d08b495c55b625a516c5b0b41ed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := ocInput(t, tc.fields)
			for _, connection := range []string{"left", "right"} {
				s := ocResolved(t, r, connection, tc.headers, p)
				wire, e := s.headerValue()
				if e != nil || s.Resolved != tc.seed || s.ClientTool != tc.tool || wire != tc.wire {
					t.Fatal("reference mismatch")
				}
			}
		})
	}
}

func TestOpenCodeGoSessionDetection(t *testing.T) {
	for _, tt := range []struct{ ua, app, intent, initiator, origin, agent, want string }{
		{"GitHubCopilotChat Claude-Code", "", "", "", "", "", "github-copilot"},
		{"", "", "CONVERSATION-PANEL", "", "", "", "github-copilot"},
		{"codex-tui", "", "", "user", "", "", "github-copilot"},
		{"claude-cli gemini-cli", "", "", "", "", "", "claude"},
		{"", "CLI", "", "", "", "", "claude"},
		{"Gemini-cli codex-cli", "", "", "", "", "", "gemini-cli"},
		{"codex-tui deepseek-tui", "", "", "", "", "", "codex"},
		{"Codex_CLI_RS", "", "", "", "", "", "codex"},
		{"Codex Desktop", "", "", "", "", "", "codex"},
		{"deepseek-tui", "", "", "", "Codex_work_desktop", "", "codex"},
		{"deepseek-tui", "", "", "", "", "", "deepseek-tui"},
		{"DeepSeek-TUI", "cli", "", "", "", "antigravity", "antigravity"},
		{"unrelated", "", "", "", "other", "ANTIGRAVITY", ""},
	} {
		h := http.Header{"user-agent": {tt.ua}, "x-app": {tt.app}, "openai-intent": {tt.intent}, "x-initiator": {tt.initiator}, "originator": {tt.origin}, "x-opencode-session": {"native"}}
		s := ocResolved(t, NewOpenCodeGoSessionResolver(), "left", h, ocInput(t, `,"userAgent":"`+tt.agent+`"`))
		if tt.want != s.ClientTool {
			t.Fatal("unexpected detector")
		}
	}
}

func TestOpenCodeGoSessionPrecedenceAndBound(t *testing.T) {
	r := NewOpenCodeGoSessionResolver()
	norm := strings.Repeat("🐧", 128)
	for _, tc := range []struct {
		h          http.Header
		body, want string
	}{
		{http.Header{"x-claude-code-session-id": {"c"}}, `,"request":{"sessionId":"anti"}`, "claude:c"},
		{http.Header{"session-id": {"second"}, "x-session-id": {"\ufefffirst\u00a0"}}, `,"session_id":"third"`, "first"},
		{http.Header{"session_id": {"third"}, "session-id": {"second"}}, "", "second"},
		{http.Header{"session_id": {"third"}, "x-amp-thread-id": {"fourth"}}, "", "third"},
		{http.Header{"x-amp-thread-id": {"fourth"}, "x-client-request-id": {"fifth"}}, "", "fourth"},
		{http.Header{"x-session-id": {norm}}, `,"prompt_cache_key":"later"`, norm},
		{http.Header{"x-session-id": {norm + "a"}}, `,"prompt_cache_key":"later"`, "later"},
		{nil, `,"request":{"sessionId":false}`, "antigravity:false"},
		{nil, `,"request":{"sessionId":-0}`, "antigravity:0"},
		{nil, `,"request":{"sessionId":"   "},"requestId":"test/abcdefab-1234-abcd-9876-abcdefabcdef/trail","conversation_id":"next"`, "next"},
		{http.Header{"x-opencode-session": {strings.Repeat("x", 257)}}, `,"session_id":"fallback"`, "fallback"},
	} {
		s := ocResolved(t, r, "left", tc.h, ocInput(t, tc.body))
		if s.Native != "" || s.Resolved != tc.want {
			t.Fatal("seed selection")
		}
	}
	p := ocInput(t, `,"metadata":{"user_id":"raw-session-never-forward"}`)
	h := http.Header{"x-OPENcode-session": {" \tnative-only\t "}, "User-Agent": {"deepseek-tui"}, "Authorization": {"Bearer client-secret-never-forward"}, "Cookie": {"cookie-never-forward"}, "X-Custom": {"custom-never-forward"}, "X-Session-ID": {"non-native-never-forward"}}
	s := ocResolved(t, r, "fixed-operator", h, p)
	if s.Native != "native-only" || s.Resolved != "" || s.ClientTool != "deepseek-tui" {
		t.Fatal("native precedence")
	}
	adapter, err := PrepareOpenCodeGoChat("glm-5", []byte(`{"model":"fixture"}`), "application/json", s)
	if err != nil {
		t.Fatal(err)
	}
	req, err := adapter.NewRequest(context.Background(), "fixture-operator")
	if err != nil {
		t.Fatal(err)
	}
	defer req.Body.Close()
	if req.Header.Get("Authorization") != "Bearer fixture-operator" || req.Header.Get("X-Opencode-Session") != "native-only" || strings.Contains(fmt.Sprint(req.Header), "never-forward") {
		t.Fatal("wrong outgoing headers")
	}
	if got := fmt.Sprintf("%v %#v %v %#v", s, s, r, r); strings.Contains(got, "native-only") || strings.Contains(got, "never-forward") {
		t.Fatal("unredacted")
	}
	if r.assistants.fifo.Len() != 0 || r.connections.fifo.Len() != 0 {
		t.Fatal("stored client identity")
	}
}

// chatCore resolves (and touches) fallback state before the executor chooses
// a native header. The hidden random ID must not be returned on that request.
func TestOpenCodeGoSessionNativeStillWarmsFallback(t *testing.T) {
	now := func() time.Time { return time.Unix(1234, 0) }
	i := 0
	r := newOCResolver(now, func(time.Time) (string, error) { i++; return fmt.Sprint(i), nil }, 2, 2)
	input := ocInput(t, "")
	s := ocResolved(t, r, "A", http.Header{"X-Opencode-Session": {"native"}}, input)
	if s.Native != "native" || s.Resolved != "" || i != 1 {
		t.Fatal("native did not prime hidden fallback")
	}
	if ocResolved(t, r, "B", nil, input).Resolved != "2" || ocResolved(t, r, "A", nil, input).Resolved != "1" {
		t.Fatal("incorrect cached seed")
	}
}
func TestOpenCodeGoSessionUTF16CacheScope(t *testing.T) {
	r := NewOpenCodeGoSessionResolver()
	str := func(v string) string { b, _ := json.Marshal(v); return string(b) }
	first := strings.Repeat("a", 49)
	via := func(c, raw string) string { return ocResolved(t, r, c, nil, ocInput(t, raw)).Resolved }
	fallback := via("A", "")
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}[0-9]{13}$`).MatchString(fallback) {
		t.Fatal("generated seed format")
	}
	short := `,"messages":[{"role":"assistant","content":` + str(first) + `},{"role":"user","content":"0123456789"}]`
	if via("A", short) != fallback || via("B", short) == fallback {
		t.Fatal("short assistant threshold or account isolation")
	}
	full := `,"messages":[{"role":"assistant","content":` + str(first+"🐧tail") + `}]`
	sid := via("A", full)
	if sid == fallback || via("B", full) == sid {
		t.Fatal("assistant cache isolation")
	}
	blocks := `,"input":[{"role":"assistant","content":[{"text":` + str(first) + `},{"output":"🐱different-tail"}]}]`
	// Both emoji share a truncated leading surrogate at the cut. Node encodes
	// the lone surrogate as replacement, even for a different high surrogate.
	if via("A", blocks) != sid || via("A", `,"messages":[{"role":"assistant","content":`+str(first+"\ufffd")+`}]`) != sid {
		t.Fatal("JS UTF16 slicing")
	}
	two := `,"messages":[{"role":"user","content":"ignored"},{"role":"assistant","content":"aa"},{"role":"assistant","content":` + str(strings.Repeat("a", 47)+"🐧tail") + `}]`
	if via("A", two) != sid || via("A", `,"messages":[]`+blocks) != fallback || via("A", `,"messages":null`+blocks) != sid {
		t.Fatal("message/input sequence or precedence")
	}
}

func TestOpenCodeGoSessionCacheLifetimeAndFIFO(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	count := 0
	r := newOCResolver(func() time.Time { return now }, func(time.Time) (string, error) { count++; return fmt.Sprint("seed-", count), nil }, 2, 2)
	lookup := func(c string) string { return ocResolved(t, r, c, nil, ocInput(t, "")).Resolved }
	a, b := lookup("A"), lookup("B")
	if lookup("A") != a {
		t.Fatal("unstable")
	}
	lookup("C")
	if lookup("B") != b || lookup("A") == a || r.connections.fifo.Len() != 2 {
		t.Fatal("not insertion-order bounded")
	}
	a = lookup("A")
	now = now.Add(2*time.Hour + 15*time.Minute)
	if lookup("A") != a {
		t.Fatal("must retain at strict TTL on preceding sweep")
	}
	now = now.Add(2*time.Hour + 45*time.Minute)
	if lookup("A") == a {
		t.Fatal("expired fallback not evicted")
	}
	byText := func(v string) string {
		return ocResolved(t, r, "A", nil, ocInput(t, `,"messages":[{"role":"assistant","content":"`+strings.Repeat(v, 50)+`"}]`)).Resolved
	}
	id := byText("x")
	byText("y")
	if byText("x") != id {
		t.Fatal("unstable")
	}
	byText("z")
	if byText("x") == id || r.assistants.fifo.Len() != 2 {
		t.Fatal("assistant cap")
	}
	id = byText("x")
	now = now.Add(3 * time.Hour)
	if byText("x") == id {
		t.Fatal("assistant TTL")
	}
}

func TestOpenCodeGoSessionConcurrency(t *testing.T) {
	r := NewOpenCodeGoSessionResolver()
	p := ocInput(t, `,"messages":[{"role":"assistant","content":"`+strings.Repeat("a", 50)+`"}]`)
	const n = 96
	var wg sync.WaitGroup
	var got [n]string
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, e := r.Resolve(fmt.Sprint(i%3), nil, p)
			if e != nil {
				t.Error(e)
				return
			}
			got[i] = s.Resolved
		}()
	}
	wg.Wait()
	for i, v := range got {
		if v == "" || v != got[i%3] || v == got[(i+1)%3] {
			t.Fatal("unstable or cross-account session")
		}
	}
	if len(r.assistants.entries) != 3 {
		t.Fatal("unexpected count")
	}
}

func TestOpenCodeGoSessionRejects(t *testing.T) {
	r := NewOpenCodeGoSessionResolver()
	for _, tc := range []struct {
		key    string
		h      http.Header
		suffix string
	}{
		{"", nil, ""}, {" bad", nil, ""}, {"bad\x00id", nil, ""},
		{"A", http.Header{"X-Session-Id": {"a", "b"}}, ""}, {"A", http.Header{"x-session-id": {"a"}, "X-Session-ID": {"b"}}, ""},
		{"A", http.Header{"X-Opencode-Session": {"valid\r\nbad"}}, ""}, {"A", http.Header{"X-Opencode-Session": {"🐧"}}, ""},
		{"A", http.Header{"User-Agent": {strings.Repeat("x", 8193)}}, ""},
		{"A", nil, `,"session_id":"bad\u0000id"`}, {"A", nil, `,"session_id":"\u0085seed"`},
		{"A", nil, `,"request":{"sessionId":{"not":"a string"}}`},
		{"A", nil, `,"messages":[{"role":"assistant","content":[{"text":{"no":"implicit stringify"}}]}]`},
	} {
		s, e := r.Resolve(tc.key, tc.h, ocInput(t, tc.suffix))
		if e != ErrRequest || s != (OpenCodeGoSession{}) {
			t.Fatal("unsafe input accepted")
		}
	}
	bad := newOCResolver(time.Now, func(time.Time) (string, error) { return "", fmt.Errorf("sensitive-fixture") }, 1, 1)
	if _, e := bad.Resolve("A", nil, ocInput(t, "")); e != ErrRequest || len(bad.connections.entries) != 0 {
		t.Fatal("failed mint retained or exposed")
	}
	if _, e := r.Resolve("A", nil, nil); e != ErrRequest {
		t.Fatal("nil parsed input")
	}
}

// Generated with the pinned 9router resolveSessionId and OpenCodeGoExecutor:
// the 256 UTF-16-unit limit is before the internal namespace is added. The
// resulting namespace still participates in the hash sent to the provider.
func TestOpenCodeGoQualifiedSourceLimit(t *testing.T) {
	r := NewOpenCodeGoSessionResolver()
	fallback := ocResolved(t, r, "slot", nil, ocInput(t, "")).Resolved
	for _, tc := range []struct {
		name, lane, id, wire string
	}{
		{"claude-249", "claude", strings.Repeat("a", 249), "ses_cb5b776e2c971d455397eb309e538794"},
		{"claude-250", "claude", strings.Repeat("a", 250), "ses_1e2eaeb92406327a8c88b574cff80cb6"},
		{"claude-256", "claude", strings.Repeat("a", 256), "ses_8f867064e133f618bebb5b34f265cdce"},
		{"claude-257", "claude", strings.Repeat("a", 257), ""},
		{"anti-244", "antigravity", strings.Repeat("a", 244), "ses_3e553b33f0f95cee96140c0577aac61c"},
		{"anti-245", "antigravity", strings.Repeat("a", 245), "ses_9cad32367243165017ab23830204e1aa"},
		{"anti-256", "antigravity", strings.Repeat("a", 256), "ses_21c591613b29c821f509a1e821fd146c"},
		{"anti-257", "antigravity", strings.Repeat("a", 257), ""},
		{"claude-utf16-256", "claude", strings.Repeat("🐧", 128), "ses_f2fd1dcecaf4095f5f3e654aa1cd4a41"},
		{"claude-utf16-257", "claude", strings.Repeat("🐧", 128) + "a", ""},
		{"anti-utf16-256", "antigravity", strings.Repeat("🐧", 128), "ses_9943336faeb433e0cb8cd42508fa5524"},
		{"anti-utf16-257", "antigravity", strings.Repeat("🐧", 128) + "a", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h http.Header
			var fields string
			if tc.lane == "claude" {
				h = http.Header{"X-Claude-Code-Session-Id": {tc.id}}
			} else {
				fields = fmt.Sprintf(`,"request":{"sessionId":%q}`, tc.id)
			}
			s := ocResolved(t, r, "slot", h, ocInput(t, fields))
			if s.Native != "" {
				t.Fatal("derived seed was represented as a native header")
			}
			if tc.wire == "" {
				if s.Resolved != fallback {
					t.Fatal("oversize source did not use scoped fallback")
				}
				return
			}
			got, err := s.headerValue()
			if err != nil || s.Resolved != tc.lane+":"+tc.id || got != tc.wire {
				t.Fatalf("wire = %q, err = %v", got, err)
			}
		})
	}
}

func TestOpenCodeGoQualifiedSourceProvenance(t *testing.T) {
	r := NewOpenCodeGoSessionResolver()
	raw := strings.Repeat("a", 256)
	s := ocResolved(t, r, "slot", http.Header{"X-Claude-Code-Session-Id": {raw}}, ocInput(t, ""))
	// Merely supplying a string with a namespace is not a resolver grant.
	plain := OpenCodeGoSession{Resolved: s.Resolved}
	if _, err := plain.headerValue(); err != ErrRequest {
		t.Fatal("unproven namespace bypassed ordinary cap")
	}
	s.Resolved = "claude:" + strings.Repeat("b", 256)
	if _, err := s.headerValue(); err != ErrRequest {
		t.Fatal("namespace grant survived changed seed")
	}
	other := ocResolved(t, r, "slot", http.Header{"X-Session-Id": {s.Resolved}}, ocInput(t, `,"conversation_id":"next"`))
	if other.Resolved != "next" {
		t.Fatal("ordinary prefixed header bypassed cap")
	}
	if _, err := r.Resolve("slot", nil, ocInput(t, `,"request":{"sessionId":"x\u0000y"}`)); err != ErrRequest {
		t.Fatal("qualified source bypassed control guard")
	}
}
