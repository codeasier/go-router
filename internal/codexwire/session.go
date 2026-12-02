package codexwire

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	claudeSessionRE = regexp.MustCompile(`_session_([a-f0-9-]+)$`)
	envelopeIDRE    = regexp.MustCompile(`(?i)^[a-z]+/([0-9a-f-]{36})/`)
)

func upstreamSession(b obj, scope Scope, opts UpstreamOptions) (string, error) {
	if scope.SessionHint != "" {
		return scopedID(scope, scope.SessionHint)
	}
	if hint := clientSessionHint(b, opts.Headers); hint != "" {
		return scopedID(scope, hint)
	}
	base, err := scopedID(scope, "")
	if err != nil {
		return "", err
	}
	// Deterministic, domain-separated fallbacks replace the reference's
	// process-local UUID caches. No inbound seed can alias these namespaces.
	kind, seed := "assistant", assistantPrefix(b)
	if seed == "" {
		kind, seed = "workspace", sessionValue(opts.WorkspaceID)
	}
	if seed == "" {
		return base, nil
	}
	tuple, _ := json.Marshal([5]string{"codexwire:fallback:v1", scope.Provider, scope.Connection, kind, seed})
	sum := sha256.Sum256(tuple)
	return "ses_" + hex.EncodeToString(sum[:16]), nil
}

func sessionValue(s string) string {
	s = trimReferenceSpace(s)
	if len(s) > 1024 || !utf8.ValidString(s) || cutUTF16(s, 256) != s {
		return ""
	}
	return s
}

func sessionHeader(h http.Header, key string) string {
	var value string
	seen := false
	for k, values := range h {
		if !strings.EqualFold(k, key) {
			continue
		}
		if seen || len(values) != 1 {
			return ""
		}
		seen, value = true, values[0]
	}
	return sessionValue(value)
}

func clientSessionHint(b obj, h http.Header) string {
	user := text(object(b["metadata"])["user_id"])
	if m := claudeSessionRE.FindStringSubmatch(user); m != nil {
		if id := sessionValue(m[1]); id != "" {
			return "claude:" + id
		}
	}
	if strings.HasPrefix(user, "{") {
		if nested, err := parseObject([]byte(user)); err == nil {
			if id := sessionValue(text(nested["session_id"])); id != "" {
				return "claude:" + id
			}
		}
	}
	if id := sessionHeader(h, "x-claude-code-session-id"); id != "" {
		return "claude:" + id
	}
	var envelopeSession string
	switch v := object(b["request"])["sessionId"].(type) {
	case string:
		envelopeSession = v
	case json.Number:
		envelopeSession = string(v)
	case bool:
		if v {
			envelopeSession = "true"
		} else {
			envelopeSession = "false"
		}
	}
	if envelopeSession == "" {
		if m := envelopeIDRE.FindStringSubmatch(text(b["requestId"])); m != nil {
			envelopeSession = m[1]
		}
	}
	if id := sessionValue(envelopeSession); id != "" {
		return "antigravity:" + id
	}
	// Codex's per-request x-client-request-id is intentionally ignored.
	for _, key := range []string{"x-session-id", "session-id", "session_id", "x-amp-thread-id"} {
		if id := sessionHeader(h, key); id != "" {
			return id
		}
	}
	for _, v := range []string{text(b["prompt_cache_key"]), text(b["session_id"]), text(b["conversation_id"]), user} {
		if id := sessionValue(v); id != "" {
			return id
		}
	}
	return ""
}

func assistantPrefix(b obj) string {
	items := arr(b["messages"])
	if items == nil {
		items = arr(b["input"])
	}
	// JS uses the first 50 UTF-16 units. Encode the units directly so an
	// astral character straddling the boundary contributes its high surrogate.
	var units [100]byte
	n := 0
	appendText := func(s string) bool {
		for _, r := range s {
			if r > 0xffff {
				hi := uint16(0xd800 + ((r - 0x10000) >> 10))
				units[n], units[n+1] = byte(hi>>8), byte(hi)
				n += 2
				if n == len(units) {
					return true
				}
				r = 0xdc00 + ((r - 0x10000) & 0x3ff)
			}
			units[n], units[n+1] = byte(r>>8), byte(r)
			n += 2
			if n == len(units) {
				return true
			}
		}
		return false
	}
	for _, item := range items {
		m := object(item)
		if text(m["role"]) != "assistant" {
			continue
		}
		if s, ok := m["content"].(string); ok {
			if appendText(s) {
				return hex.EncodeToString(units[:])
			}
			continue
		}
		for _, part := range arr(m["content"]) {
			p := object(part)
			if appendText(firstString(p["text"], p["output"])) {
				return hex.EncodeToString(units[:])
			}
		}
	}
	return ""
}
