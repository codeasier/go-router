package openaichat

import (
	"encoding/json"
	"strings"
)

// Fixed codeasier/9router 39a793a getCapabilitiesForModel("opencode-go", id),
// curated native Chat models only, using the checked-in catalog with no sync
// or operator overrides. An unknown model is rejected before this lookup.
func openCodeGoMedia(model string) (vision, audio, pdf bool) {
	switch model {
	case "deepseek-flash", "deepseek-v4-flash-vision-exp", "deepseek-v4.1-flash", "kimi-k2.7-code", "kimi-k2.6", "kimi-k2.5", "kimi-k3", "kimi-k3.1-pro", "mimo-v2-pro", "minimax-m3", "minimax-m2.7", "minimax-m2.5", "space-bunny-free", "qwen3.8-max", "qwen3.7-max", "qwen3.7-plus", "qwen3.6-plus", "qwen3.5-plus":
		return true, false, false
	case "glm-5.3-flash":
		return true, false, true
	case "mimo-v2.6-flash", "mimo-v2.6-pro", "mimo-v2.5", "mimo-v2.5-pro", "mimo-v2-omni":
		return true, true, false
	default:
		return false, false, false
	}
}

func stripOpenCodeGoMedia(model string, fields map[string]json.RawMessage) error {
	var msgs []map[string]any
	if !decodeNative(fields["messages"], &msgs) || msgs == nil {
		return nil
	}
	vision, audio, pdf := openCodeGoMedia(model)
	for i, m := range msgs {
		if !vision {
			if _, ok := m["images"].([]any); ok {
				delete(m, "images")
			}
			for _, key := range []string{"attachments", "experimental_attachments"} {
				if items, ok := m[key].([]any); ok {
					kept := items[:0]
					for _, item := range items {
						a, _ := item.(map[string]any)
						typ, _ := a["contentType"].(string)
						url, _ := a["url"].(string)
						if !strings.HasPrefix(typ, "image/") && !strings.HasPrefix(url, "data:image/") {
							kept = append(kept, item)
						}
					}
					m[key] = kept
				}
			}
		}
		blocks, ok := m["content"].([]any)
		if !ok {
			continue
		}
		seen := [3]bool{}
		kept := blocks[:0]
		var removed []int
		for _, block := range blocks {
			obj, _ := block.(map[string]any)
			kind, _ := obj["type"].(string)
			idx := -1
			switch kind {
			case "image", "image_url":
				if !vision {
					idx = 0
				}
			case "input_audio", "audio_url":
				if !audio {
					idx = 1
				}
			case "file":
				if !pdf {
					idx = 2
				}
			}
			if idx < 0 {
				kept = append(kept, block)
				continue
			}
			if !seen[idx] {
				seen[idx] = true
				removed = append(removed, idx)
			}
		}
		for _, idx := range removed {
			text := [3]string{"[Previous image omitted from context.]", "[Previous audio omitted from context.]", "[Previous file omitted from context.]"}[idx]
			if i == len(msgs)-1 {
				text = [3]string{"[image omitted: model has no vision support]", "[audio omitted: model has no audio support]", "[file omitted: model has no document support]"}[idx]
			}
			kept = append(kept, map[string]any{"type": "text", "text": text})
		}
		m["content"] = kept
	}
	b, err := json.Marshal(msgs)
	if err != nil {
		return ErrRequest
	}
	fields["messages"] = b
	return nil
}

// Pinned toolDeduper: only a detected Claude CLI using this Chat lane gets
// these equivalent built-ins suppressed; other clients retain every tool.
func filterOpenCodeClaudeToolEquivalents(fields map[string]json.RawMessage) error {
	var tools []map[string]any
	if !decodeNative(fields["tools"], &tools) || len(tools) == 0 {
		return nil
	}
	name := func(v map[string]any) string {
		if n, ok := v["name"].(string); ok && n != "" {
			return n
		}
		f, _ := v["function"].(map[string]any)
		n, _ := f["name"].(string)
		return n
	}
	web, browser := false, false
	for _, v := range tools {
		n := name(v)
		switch n {
		case "mcp__exa__web_search_exa", "mcp__exa__web_fetch_exa", "mcp__tavily__tavily_search", "mcp__tavily__tavily_extract":
			web = true
		}
		browser = browser || strings.HasPrefix(n, "mcp__browsermcp__")
	}
	removed := map[string]bool{}
	kept := tools[:0]
	for _, v := range tools {
		n := name(v)
		if (web && (n == "WebSearch" || n == "WebFetch" || n == "mcp__workspace__web_fetch")) || (browser && strings.HasPrefix(n, "mcp__Claude_in_Chrome__")) {
			removed[n] = true
		} else {
			kept = append(kept, v)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	var err error
	if fields["tools"], err = json.Marshal(kept); err != nil {
		return ErrRequest
	}
	var msgs []map[string]any
	if !decodeNative(fields["messages"], &msgs) || msgs == nil {
		return nil
	}
	for _, msg := range msgs {
		blocks, _ := msg["content"].([]any)
		for _, b := range blocks {
			block, _ := b.(map[string]any)
			if block["type"] != "tool_result" {
				continue
			}
			parts, ok := block["content"].([]any)
			if !ok {
				continue
			}
			kept := parts[:0]
			var names []string
			for _, p := range parts {
				ref, _ := p.(map[string]any)
				n, _ := ref["tool_name"].(string)
				if ref["type"] == "tool_reference" && removed[n] {
					names = append(names, "[Tool "+n+" is unavailable]")
				} else {
					kept = append(kept, p)
				}
			}
			if len(names) > 0 {
				if len(kept) == 0 {
					kept = append(kept, map[string]any{"type": "text", "text": strings.Join(names, "\n")})
				}
				block["content"] = kept
			}
		}
	}
	if fields["messages"], err = json.Marshal(msgs); err != nil {
		return ErrRequest
	}
	return nil
}
