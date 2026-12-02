package protocol

import (
	_ "embed"
	"encoding/json"
	"path"
	"regexp"
	"strings"
	"sync"
)

//go:embed metadata.json
var metadata []byte

type caps struct {
	Reasoning  bool   `json:"reasoning"`
	Format     string `json:"thinkingFormat"`
	CanDisable *bool  `json:"thinkingCanDisable"`
	Effort     bool   `json:"thinkingEffortSupported"`
	MaxOutput  int    `json:"maxOutput"`
}
type model struct {
	ID, TargetFormat string
	SupportedFormats []string
	Thinking         string
	ThinkingLevels   []string
}
type provider struct {
	Caps           map[string]caps
	Models         []model
	ThinkingFormat string
}
type table struct {
	Exact    map[string]caps
	Patterns []struct {
		Pattern string
		Caps    caps
	}
	Providers map[string]provider
}

var tables = sync.OnceValue(func() table {
	var t table
	if json.Unmarshal(metadata, &t) != nil {
		panic("invalid protocol metadata")
	}
	return t
})

var patternCache sync.Map

func pattern(p, s string) bool {
	p = strings.ToLower(p)
	s = strings.ToLower(s)
	if re, ok := patternCache.Load(p); ok {
		return re.(*regexp.Regexp).MatchString(s)
	}
	parts := strings.Split(p, "*")
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	re, _ := patternCache.LoadOrStore(p, regexp.MustCompile("^"+strings.Join(parts, ".*")+"$"))
	return re.(*regexp.Regexp).MatchString(s)
}
func modelCaps(provider, name string) caps {
	t := tables()
	base := path.Base(name)
	p := t.Providers[provider]
	if c, ok := p.Caps[name]; ok {
		return c
	}
	if c, ok := p.Caps[base]; ok {
		return c
	}
	if c, ok := t.Exact[base]; ok {
		return c
	}
	if c, ok := t.Exact[name]; ok {
		return c
	}
	for _, p := range t.Patterns {
		if pattern(p.Pattern, base) || pattern(p.Pattern, name) {
			return p.Caps
		}
	}
	return caps{MaxOutput: 64000}
}
func KnownModel(provider, name string) bool {
	for _, m := range tables().Providers[provider].Models {
		if m.ID == name {
			return true
		}
	}
	return false
}
func wireFormat(s string) string {
	switch s {
	case "openai":
		return Chat
	case "claude":
		return Messages
	case "openai-responses", "openai-response":
		return Responses
	}
	return s
}

// Target follows the reference's per-model supportedFormats guard. The caller
// supplies the provider selected by its trusted route, never by the JSON body.
func Target(provider, model, source, override string) string {
	if override != "" && override != "auto" {
		return wireFormat(override)
	}
	switch provider {
	case "codex", "codex-backup", "grok-cli":
		return Responses
	case "minimax-code":
		return Messages
	case "xai":
		return Chat
	case "xiaomi-tokenplan":
		if source == Messages {
			return Messages
		}
		return Chat
	case "volceapi":
		return source
	case "opencode-go":
		for _, m := range tables().Providers[provider].Models {
			if m.ID != model {
				continue
			}
			for _, s := range m.SupportedFormats {
				if wireFormat(s) == source {
					return source
				}
			}
			if m.TargetFormat != "" {
				return wireFormat(m.TargetFormat)
			}
			if len(m.SupportedFormats) > 0 {
				return wireFormat(m.SupportedFormats[0])
			}
		}
		return Chat
	default:
		return Chat
	}
}
func (c *Converter) applyPolicy(b object) {
	o := c.options
	cp := modelCaps(o.Provider, o.Model)
	intent := c.intent
	if o.Thinking != "" && o.Thinking != "auto" && validThinking(o.Provider, o.Model, o.Thinking, cp) {
		intent = thinking{level: o.Thinking}
		if o.Thinking == "none" {
			intent = thinking{off: true}
		}
	}
	if !cp.Reasoning {
		stripThinking(b)
	} else if intent.active() {
		c.thinking(b, cp, intent)
	}
	if o.TranslateOnly {
		return
	}
	if o.Target == Responses {
		for _, v := range list(b["input"]) {
			m := obj(v)
			if m == nil || m["type"] != nil {
				continue
			}
			switch m["role"] {
			case "user", "assistant", "system", "developer":
				if _, ok := m["content"].(string); ok || list(m["content"]) != nil {
					m["type"] = "message"
				}
			}
		}
		if o.DropSummary {
			r := obj(b["reasoning"])
			delete(r, "summary")
			if len(r) == 0 || len(r) == 1 && r[orderKey] != nil {
				delete(b, "reasoning")
			}
		}
	}
	if b["stream"] != true && !o.Stream {
		delete(b, "stream_options")
	}
	if strings.Contains(strings.ToLower(o.Model), "claude") {
		delete(b, "temperature")
	}
	if strings.EqualFold(o.Model, "kimi-k3") && o.Provider == "volceapi" {
		b["temperature"] = 1
	}
	if o.Target == Chat {
		for _, v := range list(b["messages"]) {
			m := obj(v)
			drop(m, "encrypted_content", "reasoning_encrypted_content")
			if m["role"] == "developer" {
				m["role"] = "system"
			}
			if m["role"] == "assistant" && (!truth(m["reasoning_content"])) && (strings.Contains(strings.ToLower(o.Model), "deepseek") || strings.HasPrefix(strings.ToLower(o.Model), "kimi-") && len(list(m["tool_calls"])) > 0) {
				m["reasoning_content"] = " "
			}
		}
		if o.Provider == "opencode-go" && strings.HasPrefix(o.Model, "deepseek") {
			delete(b, "response_format")
		}
	}
}

type thinking struct {
	level     string
	display   string
	budget    int64
	off, auto bool
}

func (t thinking) active() bool { return t.level != "" || t.budget > 0 || t.off || t.auto }
func thinkingIntent(b object) thinking {
	t := thinkingIntentBase(b)
	if !t.off && t.active() {
		t.display = text(obj(b["thinking"])["display"])
		if t.display == "" && (b["reasoning_effort"] != nil || text(obj(b["reasoning"])["summary"]) != "" && obj(b["reasoning"])["summary"] != "none") {
			t.display = "summarized"
		}
	}
	return t
}
func thinkingIntentBase(b object) thinking {
	level := text(first(obj(b["output_config"])["effort"], b["reasoning_effort"], obj(b["reasoning"])["effort"]))
	if level != "" {
		level = strings.ToLower(level)
		if level == "none" || level == "off" {
			return thinking{off: true}
		}
		if level == "auto" {
			return thinking{auto: true}
		}
		return thinking{level: level}
	}
	t := obj(b["thinking"])
	switch t["type"] {
	case "disabled":
		return thinking{off: true}
	case "adaptive", "enabled":
		if n := number(t["budget_tokens"]); n > 0 {
			return thinking{budget: n}
		}
		return thinking{auto: true}
	}
	if v, ok := b["enable_thinking"].(bool); ok {
		if !v {
			return thinking{off: true}
		}
		if n := number(b["thinking_budget"]); n > 0 {
			return thinking{budget: n}
		}
		return thinking{auto: true}
	}
	return thinking{}
}
func stripThinking(b object) {
	drop(b, "thinking", "reasoning_effort", "reasoning", "output_config", "thinkingConfig", "enable_thinking", "thinking_budget")
}
func (c *Converter) thinking(b object, cp caps, t thinking) {
	display := first(obj(b["thinking"])["display"], t.display)
	stripThinking(b)
	canDisable := cp.CanDisable == nil || *cp.CanDisable
	level := t.level
	if t.auto {
		level = "auto"
	}
	if t.budget > 0 {
		switch {
		case t.budget <= 768:
			level = "minimal"
		case t.budget <= 4096:
			level = "low"
		case t.budget <= 16384:
			level = "medium"
		case t.budget <= 28672:
			level = "high"
		case t.budget <= 80384:
			level = "xhigh"
		default:
			level = "max"
		}
	}
	off := t.off && canDisable
	if t.off && !canDisable {
		level = "minimal"
	}
	format := cp.Format
	providerFormat := tables().Providers[c.options.Provider].ThinkingFormat
	if providerFormat != "" {
		format = providerFormat
	}
	if c.options.Target == Responses {
		format = "openai-responses"
	} else if c.options.Target == Chat && providerFormat == "" && (format == "claude-budget" || format == "claude-adaptive" || strings.HasPrefix(format, "gemini")) {
		format = "openai"
	} else if c.options.Provider == "opencode-go" && c.options.Target == Messages {
		format = "claude-adaptive"
	}
	if format == "" {
		if c.options.Target == Messages {
			format = "claude-budget"
		} else {
			format = "openai"
		}
	}
	normal := level
	levels := thinkingLevels(c.options.Provider, c.options.Model, cp)
	if normal == "max" && !containsLevel(levels, "max") {
		normal = "xhigh"
	}
	if normal == "ultra" {
		if containsLevel(levels, "max") {
			normal = "max"
		} else {
			normal = "xhigh"
		}
	}
	kind := ""
	effort := ""
	switch format {
	case "openai":
		effort = normal
		if off {
			effort = "none"
		}
	case "openai-responses":
		if !off && normal != "" {
			b["reasoning"] = object{"effort": normal, "summary": "auto"}
		}
	case "deepseek":
		if off {
			kind = "disabled"
		} else {
			kind = "enabled"
			effort = "high"
			if level == "max" || level == "xhigh" {
				effort = "max"
				if len(levels) > 0 && !containsLevel(levels, "max") {
					effort = "high"
				}
			} else if (level == "low" || level == "minimal") && containsLevel(levels, "low") {
				effort = "low"
			}
		}
	case "zai":
		if off {
			b["enable_thinking"] = false
		} else {
			kind = "enabled"
			if cp.Effort {
				effort = "max"
				if level == "low" || level == "minimal" {
					effort = "low"
				} else if level == "medium" || level == "high" {
					effort = "high"
				}
			}
		}
	case "kimi":
		if off {
			kind = "disabled"
		} else {
			effort = level
			if level == "auto" {
				effort = "high"
			}
			if level == "minimal" {
				effort = "low"
			}
			if level == "xhigh" {
				effort = "max"
			}
		}
	case "qwen":
		b["enable_thinking"] = !off
		if !off {
			n := t.budget
			if n == 0 {
				n = budget(level)
			}
			if n > 0 {
				b["thinking_budget"] = n
			}
		}
	case "minimax":
		kind = "adaptive"
		if off {
			kind = "disabled"
		}
	case "claude-adaptive":
		if off {
			kind = "disabled"
		} else {
			if canDisable {
				kind = "adaptive"
			}
			if level == "auto" {
				level = "high"
			}
			if level == "minimal" {
				level = "low"
			}
			if level == "xhigh" && (strings.Contains(c.options.Model, "4.6") || strings.Contains(c.options.Model, "4-6")) {
				level = "high"
			}
			b["output_config"] = object{"effort": level}
		}
	case "claude-budget", "hunyuan":
		if off {
			kind = "disabled"
		} else {
			n := t.budget
			if n == 0 {
				n = budget(level)
			}
			if n == 0 {
				n = 8192
			}
			b["thinking"] = object{"type": "enabled"}
			if display != nil {
				obj(b["thinking"])["display"] = display
			}
			if !t.auto {
				obj(b["thinking"])["budget_tokens"] = n
			}
		}
	case "step":
		if !off {
			effort = level
			if level == "xhigh" || level == "max" {
				effort = "high"
			}
		}
	}
	if kind != "" {
		b["thinking"] = object{"type": kind}
		if display != nil && kind != "disabled" && (format == "claude-adaptive" || format == "claude-budget") {
			obj(b["thinking"])["display"] = display
		}
	}
	if effort != "" {
		b["reasoning_effort"] = effort
	}
}
func validThinking(provider, name, level string, cp caps) bool {
	switch level {
	case "none", "off", "max", "ultra", "xhigh", "minimal", "thinking":
		return true
	}
	levels := thinkingLevels(provider, name, cp)
	for _, s := range levels {
		if s == level {
			return true
		}
	}
	return false
}
func containsLevel(levels []string, want string) bool {
	for _, s := range levels {
		if s == want {
			return true
		}
	}
	return false
}
func thinkingLevels(provider, name string, cp caps) []string {
	for _, m := range tables().Providers[provider].Models {
		if m.ID == name && len(m.ThinkingLevels) > 0 {
			return m.ThinkingLevels
		}
	}
	switch cp.Format {
	case "minimax", "zai":
		return []string{"none", "thinking"}
	case "claude-budget", "claude-adaptive":
		return []string{"none", "low", "medium", "high", "xhigh", "max"}
	case "openai":
		return []string{"none", "minimal", "low", "medium", "high", "xhigh"}
	case "kimi":
		return []string{"none", "low", "medium", "high", "max"}
	case "deepseek":
		if strings.Contains(strings.ToLower(name), "deepseek-v4.") {
			return []string{"none", "low", "medium", "high", "xhigh", "max"}
		}
		return []string{"none", "high", "max"}
	default:
		return []string{"none", "low", "medium", "high"}
	}
}
func budget(level string) int64 {
	return map[string]int64{"minimal": 512, "low": 1024, "medium": 8192, "high": 24576, "xhigh": 32768, "max": 128000}[level]
}
