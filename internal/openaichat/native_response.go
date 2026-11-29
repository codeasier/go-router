package openaichat

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/codeasier/go-router/internal/chatwire"
)

// 9router 39a793a: utils/usageTracking.js, stream{,Helpers}.js and
// handlers/chatCore/nonStreamingHandler.js. The buffer is a client-facing
// context estimate, NOT tokens consumed. Keep mutable state local to Decode.
const nativeUsageBuffer = 2000

const nativeTerminalFrame = "data: [DONE]\n\n"

type nativeChatResponse struct {
	openCodeGo                              bool
	promptTokens, contentUnits, outputBytes int
	toolIDs                                 map[any]string
	usage                                   map[string]any
}

// Only validated ORIGINAL bytes count as observed usage. Never feed a
// rendered client object (buffered, normalized or estimated) into accounting.
func originalUsage(p chatwire.Payload, projection *nativeChatResponse) *Usage {
	if projection != nil {
		return p.UnestimatedUsage()
	}
	return p.ConfirmedUsage()
}

func stringUnits(s string, quoted bool) int {
	n := 0
	if quoted {
		n = 2
	}
	for _, r := range s {
		if quoted {
			switch r {
			case '"', '\\', '\b', '\f', '\n', '\r', '\t':
				n += 2
				continue
			}
			if r < 0x20 {
				n += 6
				continue
			}
		}
		n += utf16.RuneLen(r)
	}
	return n
}

func jsonUnits(v any) int {
	switch x := v.(type) {
	case string:
		return stringUnits(x, true)
	case []any:
		n := 2
		for i, elem := range x {
			if i > 0 {
				n++
			}
			n += jsonUnits(elem)
		}
		return n
	case map[string]any:
		n := 2
		for k, v := range x {
			n += stringUnits(k, true) + 2 + jsonUnits(v)
		}
		if len(x) > 0 {
			n--
		}
		return n
	case json.Number:
		f, _ := x.Float64()
		if f == 0 {
			return 1
		}
		b, e := json.Marshal(f)
		if e != nil {
			return 4
		}
		return len(b)
	case bool:
		if !x {
			return 5
		}
	}
	return 4
}

func (n *nativeChatResponse) clientJSON(raw []byte, stream, defaultObject bool) ([]byte, error) {
	var doc map[string]any
	if !utf8.Valid(raw) || !schemaScalarEscapes(raw) || !decodeNative(raw, &doc) || doc == nil {
		return nil, ErrInvalidResponse
	}
	// The lane-specific parser has already validated the supplied discriminator
	// or an otherwise valid payload on which this default is allowed.
	if n.openCodeGo {
		kind := "chat.completion"
		if stream {
			kind = "chat.completion.chunk"
		}
		if defaultObject {
			doc["object"] = kind
		} else if doc["object"] != kind {
			return nil, ErrInvalidResponse
		}
	}
	cs, ok := doc["choices"].([]any)
	if !ok {
		return nil, ErrInvalidResponse
	}
	if !nativeTruthy(doc["created"]) {
		doc["created"] = time.Now().Unix()
	}
	delete(doc, "prompt_filter_results")
	addedIDBudget := chatwire.MaxEvent
	for i, v := range cs {
		c, ok := v.(map[string]any)
		if !ok {
			return nil, ErrInvalidResponse
		}
		delete(c, "content_filter_results")
		if stream {
			d, _ := c["delta"].(map[string]any)
			if calls, ok := d["tool_calls"].([]any); ok {
				if len(calls) == 0 {
					delete(d, "tool_calls")
				} else if !n.streamToolIDs(calls, &addedIDBudget) {
					return nil, ErrInvalidResponse
				}
			}
		} else {
			m, _ := c["message"].(map[string]any)
			if calls, _ := m["tool_calls"].([]any); i == 0 && len(calls) > 0 {
				c["finish_reason"] = "tool_calls"
			}
			if nativeTruthy(m["content"]) && nativeTruthy(m["reasoning_content"]) {
				delete(m, "reasoning_content")
			}
		}
	}
	u, _ := doc["usage"].(map[string]any)
	if stream {
		fixNativeChunkID(doc)
		if len(cs) > 0 {
			c := cs[0].(map[string]any)
			d, _ := c["delta"].(map[string]any)
			if d != nil && !nativeTruthy(d["content"]) && !nativeTruthy(d["reasoning_content"]) && !nativeTruthy(d["role"]) && !nativeTruthy(d["tool_calls"]) && !nativeTruthy(c["finish_reason"]) {
				return nil, nil
			}
			for _, k := range []string{"content", "reasoning_content"} {
				if s, ok := d[k].(string); ok {
					n.contentUnits += stringUnits(s, false)
				}
			}
			n.collectUsage(u)
			if nativeTruthy(c["finish_reason"]) {
				if !positiveUsage(u) {
					out := n.contentUnits / 4
					if out == 0 && n.contentUnits > 0 {
						out = 1
					}
					est := map[string]any{"prompt_tokens": n.promptTokens + nativeUsageBuffer, "completion_tokens": out, "total_tokens": n.promptTokens + nativeUsageBuffer + out, "estimated": true}
					doc["usage"] = est
					n.usage = est
				} else if n.usage != nil {
					doc["usage"] = clientUsage(n.usage)
				}
			}
		}
	} else if u != nil {
		doc["usage"] = clientUsage(u)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, ErrInvalidResponse
	}
	data := bytes.TrimSuffix(b.Bytes(), []byte{'\n'})
	if stream {
		n.outputBytes += len(data) + 8
		// Reserve room for the final data: [DONE] frame as well.
		if len(data)+8 > chatwire.MaxEvent || n.outputBytes > maxResponse-len(nativeTerminalFrame) {
			return nil, ErrInvalidResponse
		}
	}
	if len(data) > maxResponse {
		return nil, ErrInvalidResponse
	}
	return data, nil
}

// IDs are repaired on streaming chunks only. A later fragment reuses its
// original index's id; no tool is executed and no new upstream call is made.
func (n *nativeChatResponse) streamToolIDs(calls []any, budget *int) bool {
	if n.toolIDs == nil {
		n.toolIDs = make(map[any]string)
	}
	for _, v := range calls {
		tc, ok := v.(map[string]any)
		if !ok {
			continue
		}
		key, has := tc["index"]
		prefix := "call_"
		switch x := key.(type) {
		case json.Number:
			f, e := x.Float64()
			if e != nil {
				return false
			}
			key = f
			prefix += strconv.FormatFloat(f, 'f', -1, 64) + "_"
		case string:
			prefix += x + "_"
		case nil:
			if has {
				prefix += "null_"
			}
		default:
			return false
		}
		id, _ := tc["id"].(string)
		if id == "" {
			if has {
				id = n.toolIDs[key]
			}
			if id == "" {
				id = prefix + strconv.FormatInt(time.Now().UnixMilli(), 10)
			}
			*budget -= len(id)
			if *budget < 0 {
				return false
			}
			tc["id"] = id
		}
		if has {
			n.toolIDs[key] = id
		}
	}
	return true
}
func fixNativeChunkID(doc map[string]any) {
	s, ok := doc["id"].(string)
	if !ok || s == "" || (s != "completion" && stringUnits(s, false) >= 8) {
		return
	}
	ext, _ := doc["extend_fields"].(map[string]any)
	for _, k := range []string{"requestId", "traceId"} {
		if v, ok := ext[k].(string); ok && v != "" {
			doc["id"] = "chatcmpl-" + v
			return
		}
	}
	doc["id"] = "chatcmpl-" + strconv.FormatInt(time.Now().UnixMilli(), 36)
}

func nativeCount(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, e := x.Float64()
		return f, e == nil
	case float64:
		return x, true
	case int:
		return float64(x), true
	}
	return 0, false
}
func positiveUsage(u map[string]any) bool {
	for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "input_tokens", "output_tokens", "promptTokenCount", "candidatesTokenCount"} {
		if v, ok := nativeCount(u[k]); ok && v > 0 {
			return true
		}
	}
	return false
}

// The native JSON handler projects these OpenAI fields only. SSE extraction
// passes its own cumulative usage here, so total may need to be recomputed.
func clientUsage(u map[string]any) map[string]any {
	r := make(map[string]any)
	for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "cached_tokens", "reasoning_tokens", "prompt_tokens_details", "completion_tokens_details", "estimated"} {
		if v, ok := u[k]; ok {
			r[k] = v
		}
	}
	for _, k := range []string{"prompt_tokens", "total_tokens"} {
		if f, ok := nativeCount(r[k]); ok {
			r[k] = f + nativeUsageBuffer
		}
	}
	if _, has := r["total_tokens"]; !has {
		p, pok := nativeCount(r["prompt_tokens"])
		c, cok := nativeCount(r["completion_tokens"])
		if pok && cok {
			r["total_tokens"] = p + c
		}
	}
	return r
}
func (n *nativeChatResponse) collectUsage(u map[string]any) {
	if _, ok := u["prompt_tokens"]; !ok {
		return
	}
	if n.usage == nil {
		n.usage = map[string]any{}
	}
	add := func(k string, v any) {
		if f, ok := nativeCount(v); ok {
			if prev, ok := nativeCount(n.usage[k]); ok {
				f = math.Max(prev, f)
			}
			n.usage[k] = f
		}
	}
	add("prompt_tokens", u["prompt_tokens"])
	completion := u["completion_tokens"]
	if !nativeTruthy(completion) {
		completion = 0
	}
	add("completion_tokens", completion)
	p, _ := u["prompt_tokens_details"].(map[string]any)
	cached := p["cached_tokens"]
	if !nativeTruthy(cached) {
		cached = u["prompt_cache_hit_tokens"]
	}
	add("cached_tokens", cached)
	c, _ := u["completion_tokens_details"].(map[string]any)
	add("reasoning_tokens", c["reasoning_tokens"])
	if p != nil {
		n.usage["prompt_tokens_details"] = p
	}
	if c != nil {
		n.usage["completion_tokens_details"] = c
	}
}
