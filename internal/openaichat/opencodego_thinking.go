package openaichat

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// Native Chat only. The 9router 39a793a2 capabilities and thinking-level tables
// have model-specific exceptions even within a single provider family. Unknown
// models must not silently inherit a wire contract from their name.
type ocThinkingCaps struct {
	wire                            string
	canDisable, low, max, zaiEffort bool
}

func ocChatThinkingCaps(model string) (ocThinkingCaps, bool) {
	switch model {
	case "deepseek-flash", "deepseek-v4-flash-vision-exp", "deepseek-v4-pro", "deepseek-v4-flash":
		return ocThinkingCaps{wire: "deepseek", canDisable: true, max: true}, true
	case "deepseek-v4.1-flash":
		return ocThinkingCaps{wire: "deepseek", canDisable: true, low: true, max: true}, true
	case "mimo-v2.6-flash", "mimo-v2.6-pro", "mimo-v2.5-pro":
		return ocThinkingCaps{wire: "deepseek", low: true}, true
	case "mimo-v2.5", "mimo-v2-pro", "mimo-v2-omni":
		return ocThinkingCaps{wire: "deepseek", max: true}, true
	case "glm-5.3-flash":
		return ocThinkingCaps{wire: "openai"}, true
	case "longcat-2.0", "space-bunny-free":
		return ocThinkingCaps{wire: "openai", canDisable: true}, true
	case "glm-5.3", "glm-5.2":
		return ocThinkingCaps{wire: "zai", zaiEffort: true}, true
	case "glm-5.1", "glm-5":
		return ocThinkingCaps{wire: "zai", canDisable: true}, true
	case "kimi-k2.7-code", "kimi-k3", "kimi-k3.1-pro":
		return ocThinkingCaps{wire: "kimi"}, true
	case "kimi-k2.6", "kimi-k2.5":
		return ocThinkingCaps{wire: "kimi", canDisable: true}, true
	case "minimax-m3":
		return ocThinkingCaps{wire: "minimax", canDisable: true}, true
	case "minimax-m2.7", "minimax-m2.5":
		return ocThinkingCaps{wire: "minimax"}, true
	case "qwen3.8-max", "qwen3.8-flash", "qwen3.7-max", "qwen3.7-plus", "qwen3.6-plus", "qwen3.5-plus":
		return ocThinkingCaps{wire: "qwen", canDisable: true}, true
	case "hy3", "hy3-preview":
		return ocThinkingCaps{wire: "hunyuan", canDisable: true}, true
	case "hy4-preview":
		return ocThinkingCaps{wire: "strip"}, true
	default:
		return ocThinkingCaps{}, false
	}
}

type ocThinking struct {
	mode, level string
	budget      float64
}

func ocEffort(s string) ocThinking {
	level := strings.ToLower(s)
	switch level {
	case "none", "off":
		return ocThinking{mode: "off"}
	case "auto":
		return ocThinking{mode: "auto"}
	}
	return ocThinking{mode: "level", level: level}
}
func ocObj(v any) map[string]any { x, _ := v.(map[string]any); return x }

// Finite Number(value) for the bounded request's JSON budget member. Absence
// is distinct from explicit null (zero). Do not parse user strings as code.
func ocBudgetNumber(obj map[string]any, key string) (float64, bool) {
	v, ok := obj[key]
	if !ok {
		return 0, false
	}
	// Number([one]) performs array-to-string first; retain this distinction
	// for booleans. A multi-element array always contains a comma.
	wrapped := false
	for {
		xs, arr := v.([]any)
		if !arr {
			break
		}
		if len(xs) == 0 {
			return 0, true
		}
		if len(xs) != 1 {
			return 0, false
		}
		wrapped = true
		v = xs[0]
	}
	var n float64
	var err error
	switch x := v.(type) {
	case nil:
		return 0, true
	case bool:
		if wrapped {
			return 0, false
		}
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		n, err = x.Float64()
	case string:
		s := trimNativeJS(x)
		if s == "" {
			return 0, true
		}
		if len(s) > 2 && s[0] == '0' && strings.ContainsRune("xXoObB", rune(s[1])) {
			base := map[byte]int{'x': 16, 'X': 16, 'o': 8, 'O': 8, 'b': 2, 'B': 2}[s[1]]
			// No path can produce a finite float with >1024 significant
			// binary (or octal/hex) digits. Bound the conversion and round
			// the exact integer once, as Number(...) would.
			digits := strings.TrimLeft(s[2:], "0")
			if digits == "" {
				return 0, true
			}
			if len(digits) > 1024 || digits[0] == '+' || digits[0] == '-' {
				return 0, false
			}
			i, ok := new(big.Int).SetString(digits, base)
			if !ok {
				return 0, false
			}
			n, _ = new(big.Float).SetInt(i).Float64()
		} else {
			if strings.ContainsAny(s, "_xXpP") {
				return 0, false
			}
			n, err = strconv.ParseFloat(s, 64)
		}
	default:
		return 0, false
	}
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func ocThinkingIntent(f map[string]any) ocThinking {
	if s, ok := ocObj(f["output_config"])["effort"].(string); ok && s != "" {
		return ocEffort(s)
	}
	e := f["reasoning_effort"]
	if e == nil {
		e = ocObj(f["reasoning"])["effort"]
	}
	if s, ok := e.(string); ok && s != "" {
		return ocEffort(s)
	}
	t := ocObj(f["thinking"])
	switch t["type"] {
	case "disabled":
		return ocThinking{mode: "off"}
	case "adaptive", "enabled":
		if n, ok := ocBudgetNumber(t, "budget_tokens"); ok && n > 0 {
			return ocThinking{mode: "budget", budget: n}
		}
		return ocThinking{mode: "auto"}
	}
	tc := f["thinkingConfig"]
	if !nativeTruthy(tc) {
		tc = ocObj(f["generationConfig"])["thinkingConfig"]
	}
	if !nativeTruthy(tc) {
		tc = ocObj(ocObj(f["request"])["generationConfig"])["thinkingConfig"]
	}
	if g := ocObj(tc); g != nil {
		if s, ok := g["thinkingLevel"].(string); ok {
			return ocThinking{mode: "level", level: strings.ToLower(s)}
		}
		if n, ok := ocBudgetNumber(g, "thinkingBudget"); ok {
			switch {
			case n == 0:
				return ocThinking{mode: "off"}
			case n < 0:
				return ocThinking{mode: "auto"}
			default:
				return ocThinking{mode: "budget", budget: n}
			}
		}
	}
	if b, ok := f["enable_thinking"].(bool); ok {
		if !b {
			return ocThinking{mode: "off"}
		}
		if n, ok := ocBudgetNumber(f, "thinking_budget"); ok && n > 0 {
			return ocThinking{mode: "budget", budget: n}
		}
		return ocThinking{mode: "auto"}
	}
	return ocThinking{}
}

func (v ocThinking) effort() string {
	if v.mode == "level" {
		return v.level
	}
	if v.mode == "auto" {
		return "auto"
	}
	if v.mode != "budget" {
		return ""
	}
	switch {
	case v.budget <= 768:
		return "minimal"
	case v.budget <= 4096:
		return "low"
	case v.budget <= 16384:
		return "medium"
	case v.budget <= 28672:
		return "high"
	case v.budget <= 80384:
		return "xhigh"
	default:
		return "max"
	}
}
func (v ocThinking) tokens() float64 {
	if v.mode == "budget" {
		return v.budget
	}
	return map[string]float64{"minimal": 512, "low": 1024, "medium": 8192, "high": 24576, "xhigh": 32768, "max": 128000}[v.level]
}

func (c ocThinkingCaps) translate(v ocThinking) map[string]any {
	out := map[string]any{}
	off := v.mode == "off" && c.canDisable
	if v.mode == "off" && !off {
		v = ocThinking{mode: "level", level: "minimal"}
	}
	level := v.effort()
	var kind, effort string
	switch c.wire {
	case "openai":
		effort = level
		if off {
			effort = "none"
		} else if level == "max" || level == "ultra" {
			effort = "xhigh"
		}
	case "deepseek":
		if off {
			kind = "disabled"
			break
		}
		kind, effort = "enabled", "high"
		if c.low && (level == "minimal" || level == "low") {
			effort = "low"
		} else if c.max && (level == "max" || level == "xhigh") {
			effort = "max"
		}
	case "zai":
		if off {
			out["enable_thinking"] = false
			break
		}
		kind = "enabled"
		if c.zaiEffort {
			switch level {
			case "minimal", "low":
				effort = "low"
			case "medium", "high":
				effort = "high"
			default:
				effort = "max"
			}
		}
	case "kimi":
		if off {
			kind = "disabled"
			break
		}
		switch level {
		case "auto":
			effort = "high"
		case "minimal":
			effort = "low"
		case "xhigh":
			effort = "max"
		case "low", "medium", "high", "max":
			effort = level
		}
	case "minimax":
		kind = "adaptive"
		if off {
			kind = "disabled"
		}
	case "qwen":
		out["enable_thinking"] = !off
		if n := v.tokens(); !off && n > 0 {
			out["thinking_budget"] = n
		}
	case "hunyuan":
		if off {
			kind = "disabled"
			break
		}
		if v.mode == "auto" {
			kind = "enabled"
			break
		}
		n := v.tokens()
		if n == 0 {
			n = 8192
		}
		out["thinking"] = map[string]any{"type": "enabled", "budget_tokens": n}
	}
	if kind != "" {
		out["thinking"] = map[string]string{"type": kind}
	}
	if effort != "" {
		out["reasoning_effort"] = effort
	}
	return out
}

// Decode only the known thinking-bearing members of an already validated,
// size-bounded request. Re-encode nested objects only when a recognized key
// was actually removed; never modify ParsedRequest's shared byte slices.
func normalizeOpenCodeGoThinking(model string, fields map[string]json.RawMessage) error {
	c, ok := ocChatThinkingCaps(model)
	if !ok {
		return ErrRequest
	}
	keys := [...]string{"output_config", "reasoning_effort", "reasoning", "thinking", "thinkingConfig", "enable_thinking", "thinking_budget"}
	f := map[string]any{}
	for _, key := range append(keys[:], "generationConfig", "request", "params") {
		b := fields[key]
		if b == nil {
			continue
		}
		var v any
		if len(b) > maxRequest || !decodeNative(b, &v) {
			return ErrRequest
		}
		f[key] = v
	}
	if len(f) == 0 {
		return nil
	}
	v := ocThinkingIntent(f)
	if v.mode == "" && c.wire != "strip" {
		return nil
	}
	for _, key := range keys {
		delete(fields, key)
	}
	for _, key := range []string{"generationConfig", "request", "params"} {
		obj := ocObj(f[key])
		if key == "request" {
			obj = ocObj(obj["generationConfig"])
		}
		n := len(obj)
		if key == "params" {
			delete(obj, "thinking")
			delete(obj, "reasoning_effort")
		} else {
			delete(obj, "thinkingConfig")
		}
		if len(obj) != n {
			raw, err := json.Marshal(f[key])
			if err != nil || len(raw) > maxRequest {
				return ErrRequest
			}
			fields[key] = raw
		}
	}
	for key, value := range c.translate(v) {
		raw, err := json.Marshal(value)
		if err != nil || len(raw) > maxRequest {
			return ErrRequest
		}
		fields[key] = raw
	}
	return nil
}
