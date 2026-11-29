package openaichat

import (
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// OpenCodeGoSessionResolver belongs to one router instance, not one request.
// Its bounded caches contain digests and generated IDs only, never request
// text, client sessions or credentials. Do not copy a resolver after use.
type OpenCodeGoSessionResolver struct {
	mu                      sync.Mutex
	connections, assistants ocSessionCache
	nextSweep               time.Time
	now                     func() time.Time
	mint                    func(time.Time) (string, error)
}

func (*OpenCodeGoSessionResolver) String() string     { return "OpenCode Go session resolver (redacted)" }
func (r *OpenCodeGoSessionResolver) GoString() string { return r.String() }

// OpenCode Go uses 9router's 2h idle TTL, 30m cleanup cadence, and insertion
// order (not LRU) on capacity. Sweep lazily: no immortal cleanup goroutine.
const ocSweepInterval = 30 * time.Minute
const ocIdleTTL = 2 * time.Hour

func NewOpenCodeGoSessionResolver() *OpenCodeGoSessionResolver {
	return newOCResolver(time.Now, ocMint, 1000, 5000)
}

func newOCResolver(now func() time.Time, mint func(time.Time) (string, error), connections, assistants int) *OpenCodeGoSessionResolver {
	return &OpenCodeGoSessionResolver{now: now, mint: mint, nextSweep: now().Add(ocSweepInterval),
		connections: newOCCache(connections), assistants: newOCCache(assistants)}
}

func ocMint(now time.Time) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", ErrRequest
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x%d", b[:4], b[4:6], b[6:8], b[8:10], b[10:], now.UnixMilli()), nil
}

type ocSessionEntry struct {
	key  [32]byte
	id   string
	used time.Time
}
type ocSessionCache struct {
	entries map[[32]byte]*list.Element
	fifo    list.List
	limit   int
}

func newOCCache(n int) ocSessionCache {
	return ocSessionCache{entries: make(map[[32]byte]*list.Element), limit: n}
}
func (c *ocSessionCache) remove(e *list.Element) {
	delete(c.entries, e.Value.(*ocSessionEntry).key)
	c.fifo.Remove(e)
}
func (c *ocSessionCache) sweep(tick time.Time) {
	for e := c.fifo.Front(); e != nil; {
		next := e.Next()
		if tick.Sub(e.Value.(*ocSessionEntry).used) > ocIdleTTL {
			c.remove(e)
		}
		e = next
	}
}
func (r *OpenCodeGoSessionResolver) cached(key [32]byte, assistant bool) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if !now.Before(r.nextSweep) {
		tick := r.nextSweep.Add(now.Sub(r.nextSweep).Truncate(ocSweepInterval))
		r.connections.sweep(tick)
		r.assistants.sweep(tick)
		r.nextSweep = tick.Add(ocSweepInterval)
	}
	c := &r.connections
	if assistant {
		c = &r.assistants
	}
	if e := c.entries[key]; e != nil {
		v := e.Value.(*ocSessionEntry)
		v.used = now
		return v.id, nil
	}
	id, err := r.mint(now)
	if err != nil {
		return "", ErrRequest
	}
	if c.fifo.Len() >= c.limit {
		c.remove(c.fifo.Front())
	}
	c.entries[key] = c.fifo.PushBack(&ocSessionEntry{key, id, now})
	return id, nil
}

var ocClaudeSession = regexp.MustCompile(`_session_([a-f0-9-]+)$`)
var ocAntiRequest = regexp.MustCompile(`(?i)^[a-z]+/([0-9a-f-]{36})/`)

// Resolve selects the native executor session and detects the client tool.
// connectionID must be a stable nonsecret identifier for the operator-selected
// connection (NOT the API key, model name or a client-provided string). input is
// the bounded, validated request, before any provider translation. No headers
// are forwarded here. Reject ambiguous header lines, control characters and
// oversized metadata rather than emitting an unsafe or truncated session.
func (r *OpenCodeGoSessionResolver) Resolve(connectionID string, headers http.Header, input *ParsedRequest) (OpenCodeGoSession, error) {
	if r == nil || r.now == nil || input == nil || input.fields == nil || len(connectionID) == 0 || len(connectionID) > 256 ||
		!utf8.ValidString(connectionID) || strings.TrimSpace(connectionID) != connectionID || strings.ContainsFunc(connectionID, unicode.IsControl) {
		return OpenCodeGoSession{}, ErrRequest
	}
	h, err := ocSelectedHeaders(headers)
	if err != nil {
		return OpenCodeGoSession{}, err
	}
	s := OpenCodeGoSession{ClientTool: ocDetect(h, ocString(input.fields["userAgent"]))}
	// Validate the native header before touching shared state. chatCore resolves
	// the seed even on native requests (which can populate/touch the cache);
	// the executor still emits only the native header in that case.
	s.Native = ocNormalize(h["x-opencode-session"])
	if s.Native != "" {
		if _, err = s.headerValue(); err != nil {
			return OpenCodeGoSession{}, ErrRequest
		}
	}
	id, qualified, e := ocClientSeed(h, input.fields)
	if e != nil {
		return OpenCodeGoSession{}, e
	}
	if id == "" {
		// A tuple delimiter forbidden in the connection ID keeps distinct
		// connection/prefix pairs unambiguous, even for adversarial prefixes.
		prefix, has, e := ocAssistantPrefix(input.fields)
		if e != nil {
			return OpenCodeGoSession{}, e
		}
		key := sha256.Sum256([]byte(connectionID))
		if has {
			key = sha256.Sum256([]byte(connectionID + "\x00" + prefix))
		}
		id, err = r.cached(key, has)
		if err != nil {
			return OpenCodeGoSession{}, err
		}
	}
	if s.Native != "" {
		return s, nil
	}
	if strings.ContainsFunc(id, unicode.IsControl) {
		return OpenCodeGoSession{}, ErrRequest
	}
	s.Resolved = id
	if qualified {
		s.qualifiedSeed = id
	}
	// Reuse the existing adapter's wire guard for native and derived seeds,
	// notably prefixed Claude/Antigravity values and non-ASCII native headers.
	if _, err = s.headerValue(); err != nil {
		return OpenCodeGoSession{}, ErrRequest
	}
	return s, nil
}

func ocSelectedHeaders(h http.Header) (map[string]string, error) {
	selected := map[string]string{}
	if len(h) > 256 {
		return nil, ErrRequest
	}
	for k, v := range h {
		if len(k) > 24 {
			continue
		}
		key := strings.ToLower(k)
		switch key {
		case "user-agent", "x-app", "openai-intent", "x-initiator", "originator",
			"x-opencode-session", "x-claude-code-session-id", "x-session-id", "session-id", "session_id", "x-amp-thread-id", "x-client-request-id":
		default:
			continue
		}
		if _, seen := selected[key]; seen || len(v) != 1 || len(v[0]) > 8192 || !utf8.ValidString(v[0]) || strings.ContainsFunc(v[0], func(ch rune) bool { return ch != '\t' && unicode.IsControl(ch) }) {
			return nil, ErrRequest
		}
		selected[key] = v[0]
	}
	return selected, nil
}

func ocDetect(h map[string]string, bodyAgent string) string {
	ua := strings.ToLower(h["user-agent"])
	switch {
	case bodyAgent == "antigravity":
		return "antigravity"
	case strings.Contains(ua, "githubcopilotchat") || strings.EqualFold(h["openai-intent"], "conversation-panel") || strings.EqualFold(h["x-initiator"], "user"):
		return "github-copilot"
	case strings.Contains(ua, "claude-cli") || strings.Contains(ua, "claude-code") || strings.EqualFold(h["x-app"], "cli"):
		return "claude"
	case strings.Contains(ua, "gemini-cli"):
		return "gemini-cli"
	case strings.Contains(ua, "codex-tui") || strings.Contains(ua, "codex-cli") || strings.Contains(ua, "codex_cli_rs") || strings.Contains(ua, "codex desktop") || strings.HasPrefix(strings.ToLower(h["originator"]), "codex_"):
		return "codex"
	case strings.Contains(ua, "deepseek-tui"):
		return "deepseek-tui"
	default:
		return ""
	}
}

// ECMAScript String.trim: includes BOM, excludes U+0085 (unlike TrimSpace).
func ocNormalize(s string) string {
	s = strings.TrimFunc(s, func(ch rune) bool { return ch == '\ufeff' || (ch != '\u0085' && unicode.IsSpace(ch)) })
	if len(s) > 1024 || len(s) == 0 || len(utf16.Encode([]rune(s))) > 256 {
		return ""
	}
	return s
}

func ocString(raw json.RawMessage) string { var s string; _ = json.Unmarshal(raw, &s); return s }
func ocObject(raw json.RawMessage) map[string]json.RawMessage {
	var v map[string]json.RawMessage
	_ = json.Unmarshal(raw, &v)
	return v
}

func ocClientSeed(h map[string]string, f map[string]json.RawMessage) (string, bool, error) {
	user := ocString(ocObject(f["metadata"])["user_id"])
	if m := ocClaudeSession.FindStringSubmatch(user); m != nil {
		return "claude:" + m[1], true, nil
	}
	if strings.HasPrefix(user, "{") {
		if v := ocNormalize(ocString(ocObject([]byte(user))["session_id"])); v != "" {
			return "claude:" + v, true, nil
		}
	}
	if v := ocNormalize(h["x-claude-code-session-id"]); v != "" {
		return "claude:" + v, true, nil
	}
	// The upstream accepts a number or bool via JS String(). Deliberately
	// reject arrays/objects instead of inventing "[object Object]" identities.
	raw := ocObject(f["request"])["sessionId"]
	if len(raw) > 0 && string(raw) != "null" && string(raw) != `""` {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", false, ErrRequest
		}
		var s string
		switch v := value.(type) {
		case string:
			s = v
		case bool:
			s = strconv.FormatBool(v)
		case float64:
			if v == 0 {
				s = "0"
			} else {
				b, e := json.Marshal(v)
				if e != nil {
					return "", false, ErrRequest
				}
				s = string(b)
			}
		default:
			return "", false, ErrRequest
		}
		if v := ocNormalize(s); v != "" {
			return "antigravity:" + v, true, nil
		}
	} else if m := ocAntiRequest.FindStringSubmatch(ocString(f["requestId"])); m != nil {
		return "antigravity:" + m[1], true, nil
	}
	for _, k := range []string{"x-session-id", "session-id", "session_id", "x-amp-thread-id", "x-client-request-id"} {
		if v := ocNormalize(h[k]); v != "" {
			return v, false, nil
		}
	}
	for _, k := range []string{"prompt_cache_key", "session_id", "conversation_id"} {
		if v := ocNormalize(ocString(f[k])); v != "" {
			return v, false, nil
		}
	}
	return ocNormalize(user), false, nil
}

func ocAssistantPrefix(f map[string]json.RawMessage) (string, bool, error) {
	var messages []json.RawMessage
	if raw := f["messages"]; len(raw) == 0 || json.Unmarshal(raw, &messages) != nil || messages == nil {
		_ = json.Unmarshal(f["input"], &messages)
	}
	units := make([]uint16, 0, 50)
	add := func(s string) {
		for _, ch := range s {
			if ch <= 0xffff {
				units = append(units, uint16(ch))
			} else {
				a, b := utf16.EncodeRune(ch)
				units = append(units, uint16(a))
				if len(units) < 50 {
					units = append(units, uint16(b))
				}
			}
			if len(units) == 50 {
				return
			}
		}
	}
	for _, msg := range messages {
		item := ocObject(msg)
		if ocString(item["role"]) != "assistant" {
			continue
		}
		raw := item["content"]
		if len(raw) > 0 && raw[0] == '"' {
			add(ocString(raw))
		} else {
			var blocks []json.RawMessage
			_ = json.Unmarshal(raw, &blocks)
			for _, block := range blocks {
				b := ocObject(block)
				s, e := ocPartText(b["text"])
				if e != nil {
					return "", false, e
				}
				if s == "" {
					s, e = ocPartText(b["output"])
					if e != nil {
						return "", false, e
					}
				}
				add(s)
				if len(units) == 50 {
					break
				}
			}
		}
		if len(units) == 50 {
			// A high surrogate split at index 50 becomes U+FFFD when Node
			// encodes the reference substring for SHA-256.
			return string(utf16.Decode(units)), true, nil
		}
	}
	return "", false, nil
}

// A native Chat content block carries string text/output. Allow JSON falsy
// input to select the next field as upstream does, but reject a truthy object
// or number instead of implicitly stringifying a malformed text block.
func ocPartText(v json.RawMessage) (string, error) {
	if len(v) == 0 || string(v) == "null" || string(v) == "false" {
		return "", nil
	}
	if v[0] == '"' {
		return ocString(v), nil
	}
	if v[0] == '-' || (v[0] >= '0' && v[0] <= '9') {
		var n float64
		if json.Unmarshal(v, &n) == nil && n == 0 {
			return "", nil
		}
	}
	return "", ErrRequest
}
