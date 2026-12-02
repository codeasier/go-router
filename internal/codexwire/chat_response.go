package codexwire

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// ChatResult projects a successful Read result into a Chat Completion. Like the
// forced-SSE JSON path in 9router, it selects the last nonempty message rather
// than concatenating all message items in the turn.
func ChatResult(r Result, model string) any {
	var visible string
	var reasoning strings.Builder
	var calls []obj
	for _, raw := range r.Output {
		// Read has already validated these items; their re-encoding need not fit
		// the original SSE frame limit (e.g. JSON escaping can expand the text).
		var item obj
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&item) != nil {
			continue
		}
		kind := text(item["type"])
		switch kind {
		case "message":
			parts := arr(item["content"])
			var output strings.Builder
			for _, part := range parts {
				p := object(part)
				if text(p["type"]) == "output_text" {
					output.WriteString(text(p["text"]))
				}
			}
			if output.Len() != 0 {
				visible = output.String()
			} else if fallback := joinText(parts, "text"); fallback != "" {
				visible = fallback
			}
		case "reasoning":
			summary := joinText(arr(item["summary"]), "text")
			if summary == "" {
				summary = joinText(arr(item["content"]), "text")
			}
			reasoning.WriteString(summary)
		case "function_call", "custom_tool_call":
			args, ok := chatToolPayload(kind, item, raw)
			if !ok && kind == "function_call" {
				args = "{}"
			}
			calls = append(calls, chatToolCall(chatResponseCallID(text(item["call_id"]), len(calls)), text(item["name"]), args))
		}
	}
	message := obj{"role": "assistant", "content": visible}
	if reasoning.Len() != 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(calls) != 0 {
		message["tool_calls"] = calls
		if visible == "" {
			message["content"] = nil
		}
	}
	id, created := chatResponseMetadata(r.ID, r.Created)
	out := obj{
		"id": id, "object": "chat.completion", "created": created, "model": firstString(model, "unknown"),
		"choices": []obj{{"index": 0, "message": message, "finish_reason": chatFinishReason(len(calls))}},
	}
	if r.Usage != nil {
		out["usage"] = chatResponseUsage(r.Usage)
	}
	return out
}

func chatResponseMetadata(id string, created int64) (string, int64) {
	if id == "" || created == 0 {
		now := time.Now()
		if id == "" {
			id = "chatcmpl-" + strconv.FormatInt(now.UnixNano(), 10)
		}
		if created == 0 {
			created = now.Unix()
		}
	}
	return id, created
}

func chatFinishReason(calls int) string {
	if calls != 0 {
		return "tool_calls"
	}
	return "stop"
}

func chatResponseCallID(id string, index int) string {
	if id == "" {
		return "call_codex_" + strconv.Itoa(index)
	}
	return id
}

func chatToolCall(id, name, args string) obj {
	return obj{"id": id, "type": "function", "function": obj{"name": name, "arguments": args}}
}

// The pinned Chat stream represents native custom tools as function calls
// whose arguments contain the freeform input verbatim.
func chatToolPayload(kind string, item obj, raw json.RawMessage) (string, bool) {
	if kind == "custom_tool_call" {
		v, ok := item["input"].(string)
		return v, ok
	}
	if v, ok := item["arguments"].(string); ok {
		return v, true
	}
	if item["arguments"] != nil {
		if v := compactFragment(rawObject(raw)["arguments"]); v != "" {
			return v, true
		}
	}
	return "", false
}

// Responses input/output totals already include cache/reasoning respectively.
// Preserve explicit zeros and do not invent missing counters.
func chatResponseUsage(u *Usage) obj {
	out := obj{}
	if u.Input != nil {
		out["prompt_tokens"] = *u.Input
	}
	if u.Output != nil {
		out["completion_tokens"] = *u.Output
	}
	if u.Total != nil {
		out["total_tokens"] = *u.Total
	}
	if u.CachedInput != nil {
		out["prompt_tokens_details"] = obj{"cached_tokens": *u.CachedInput}
	}
	if u.ReasoningOutput != nil {
		out["completion_tokens_details"] = obj{"reasoning_tokens": *u.ReasoningOutput}
	}
	return out
}

func chatTerminalUsage(response obj) (obj, error) {
	if response["usage"] == nil {
		return nil, nil
	}
	u := object(response["usage"])
	if u == nil {
		return nil, ErrResponse
	}
	in, inOK := optionalCounter(u, "input_tokens")
	out, outOK := optionalCounter(u, "output_tokens")
	total, totalOK := optionalCounter(u, "total_tokens")
	cached, cachedOK := chatUsageDetail(u, "input_tokens_details", "cached_tokens")
	reasoning, reasoningOK := chatUsageDetail(u, "output_tokens_details", "reasoning_tokens")
	if !inOK || !outOK || !totalOK || !cachedOK || !reasoningOK {
		return nil, ErrResponse
	}
	return chatResponseUsage(&Usage{Input: in, Output: out, Total: total, CachedInput: cached, ReasoningOutput: reasoning}), nil
}

func chatUsageDetail(usage obj, field, counter string) (*int64, bool) {
	if usage[field] == nil {
		return nil, true
	}
	m := object(usage[field])
	if m == nil {
		return nil, false
	}
	return optionalCounter(m, counter)
}

// ChatStream translates one ordered stream from Read. It is not concurrent or
// reusable across requests. A finish chunk only follows a successful terminal
// event; the caller owns SSE serialization.
type ChatStream struct {
	model, id, upstreamID string
	created               int64
	roleSent, finished    bool
	tools                 []*chatStreamTool
	toolKeys              map[chatToolKey]*chatStreamTool
	textDelta             bool
	reasoningDelta        bool
}

// NewChatStream uses fallbackID if the first emitted chunk has no upstream ID.
func NewChatStream(model, fallbackID string) *ChatStream {
	return &ChatStream{model: firstString(model, "unknown"), id: fallbackID, toolKeys: make(map[chatToolKey]*chatStreamTool)}
}

func (s *ChatStream) chunk(delta obj, finish any) obj {
	return obj{
		"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model,
		"choices": []obj{{"index": 0, "delta": delta, "finish_reason": finish}},
	}
}

func (s *ChatStream) start() []any {
	if s.roleSent {
		return nil
	}
	s.id, s.created = chatResponseMetadata(s.id, s.created)
	s.roleSent = true
	return []any{s.chunk(obj{"role": "assistant"}, nil)}
}

// Map returns zero or more JSON values for a single event. Stop consuming on
// error; it carries no upstream error text.
func (s *ChatStream) Map(e Event) ([]any, error) {
	if s.finished {
		return nil, nil
	}
	m, err := parseObject(e.Data)
	if err != nil || !validEvent(e.Type) {
		return nil, ErrResponse
	}
	if typ, exists := m["type"]; exists && text(typ) != e.Type {
		return nil, ErrResponse
	}
	r := object(m["response"])
	if _, present := m["response"]; present && r == nil {
		return nil, ErrResponse
	}
	status := text(r["status"])
	terminal := oneOf(e.Type, "response.completed", "response.done")
	switch {
	case oneOf(e.Type, "error", "response.failed", "response.incomplete"),
		oneOf(status, "failed", "incomplete"), m["error"] != nil, r["error"] != nil:
		return nil, ErrProvider
	case !terminal && status == "completed", terminal && status != "" && status != "completed":
		return nil, ErrResponse
	}
	if _, present := r["status"]; present && status == "" {
		return nil, ErrResponse
	}
	if e.Type == "response.created" || terminal {
		id := text(r["id"])
		if _, present := r["id"]; (terminal || present) && (id == "" || len(id) > 256 || s.upstreamID != "" && id != s.upstreamID) {
			return nil, ErrResponse
		}
		created, ok := uintField(r, "created_at")
		if !ok {
			return nil, ErrResponse
		}
		if id != "" {
			s.upstreamID = id
		}
		if !s.roleSent {
			s.id, s.created = firstString(id, s.id), created
		}
		if !terminal {
			return s.start(), nil
		}
		usage, err := chatTerminalUsage(r)
		if err != nil {
			return nil, err
		}
		chunks := s.start()
		if output := arr(r["output"]); len(output) <= maxOutputItems {
			for index, value := range output {
				item := object(value)
				kind := text(item["type"])
				switch kind {
				case "function_call", "custom_tool_call":
					raw, _ := json.Marshal(item)
					payload, supplied := chatToolPayload(kind, item, raw)
					frame := obj{"output_index": json.Number(strconv.Itoa(index))}
					toolChunks, err := s.mapToolItem("response.output_item.done", kind, frame, item, payload, supplied)
					if err != nil {
						return nil, err
					}
					chunks = append(chunks, toolChunks...)
				case "message":
					if !s.textDelta {
						for _, part := range arr(item["content"]) {
							p := object(part)
							if v := text(p["text"]); text(p["type"]) == "output_text" && v != "" {
								chunks = append(chunks, s.chunk(obj{"content": v}, nil))
							}
						}
					}
				case "reasoning":
					if !s.reasoningDelta {
						v := firstString(joinText(arr(item["summary"]), "text"), joinText(arr(item["content"]), "text"))
						if v != "" {
							chunks = append(chunks, s.chunk(obj{"reasoning_content": v}, nil))
						}
					}
				}
			}
		}
		for _, tool := range s.tools {
			chunks = s.emitToolPayload(chunks, tool, tool.initial, true)
		}
		finish := s.chunk(obj{}, chatFinishReason(len(s.tools)))
		if usage != nil {
			finish["usage"] = usage
		}
		s.finished = true
		return append(chunks, finish), nil
	}
	switch e.Type {
	case "response.output_text.delta", "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if delta := text(m["delta"]); delta != "" {
			key := "reasoning_content"
			if e.Type == "response.output_text.delta" {
				key = "content"
				s.textDelta = true
			} else {
				s.reasoningDelta = true
			}
			return append(s.start(), s.chunk(obj{key: delta}, nil)), nil
		}
	case "response.output_item.added", "response.output_item.done":
		item := object(m["item"])
		kind := text(item["type"])
		if oneOf(kind, "function_call", "custom_tool_call") {
			payload, supplied := chatToolPayload(kind, item, rawObject(e.Data)["item"])
			return s.mapToolItem(e.Type, kind, m, item, payload, supplied)
		}
	case "response.function_call_arguments.delta", "response.function_call_arguments.done",
		"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done":
		return s.mapToolInput(e.Type, m)
	}
	return nil, nil
}

type chatStreamTool struct {
	index               int
	kind, initial       string
	keys                [3]string // item ID, call ID, upstream output index
	payloadSeen         bool      // a delta or authoritative final payload, possibly empty
	inputDone, itemDone bool
}

type chatToolKey struct {
	slot  int
	value string
}

func (s *ChatStream) findTool(frame, item obj, kind string) (*chatStreamTool, [3]string, error) {
	for _, ref := range []any{item["id"], frame["item_id"], item["call_id"], frame["call_id"]} {
		if _, ok := ref.(string); ref != nil && !ok {
			return nil, [3]string{}, ErrResponse
		}
	}
	itemID, eventID := text(item["id"]), text(frame["item_id"])
	callID, eventCall := text(item["call_id"]), text(frame["call_id"])
	keys := [3]string{firstString(itemID, eventID), firstString(callID, eventCall), ""}
	if itemID != "" && eventID != "" && itemID != eventID || callID != "" && eventCall != "" && callID != eventCall {
		return nil, keys, ErrResponse
	}
	if index, ok := optionalCounter(frame, "output_index"); !ok || index != nil && *index >= maxOutputItems {
		return nil, keys, ErrResponse
	} else if index != nil {
		keys[2] = strconv.FormatInt(*index, 10)
	}
	var tool *chatStreamTool
	for slot, key := range keys {
		if key == "" {
			continue
		}
		if known := s.toolKeys[chatToolKey{slot, key}]; known != nil {
			if tool != nil && known != tool || known.kind != kind {
				return nil, keys, ErrResponse
			}
			tool = known
		}
	}
	if tool != nil {
		for slot, key := range keys {
			if key != "" && tool.keys[slot] != "" && tool.keys[slot] != key {
				return nil, keys, ErrResponse
			}
		}
	}
	return tool, keys, nil
}

func (s *ChatStream) bindTool(tool *chatStreamTool, keys [3]string) {
	for slot, key := range keys {
		if key != "" {
			tool.keys[slot] = key
			s.toolKeys[chatToolKey{slot, key}] = tool
		}
	}
}

func (s *ChatStream) mapToolItem(typ, kind string, frame, item obj, payload string, supplied bool) ([]any, error) {
	tool, keys, err := s.findTool(frame, item, kind)
	if err != nil {
		return nil, err
	}
	var chunks []any
	if tool == nil {
		if keys == [3]string{} && typ == "response.output_item.done" {
			tool, err = s.onlyOpenTool(kind)
			if err != nil {
				return nil, err
			}
		}
		if tool == nil {
			if len(s.tools) >= maxOutputItems {
				return nil, ErrResponse
			}
			tool = &chatStreamTool{index: len(s.tools), kind: kind}
			s.tools = append(s.tools, tool)
			call := chatToolCall(chatResponseCallID(keys[1], tool.index), text(item["name"]), "")
			call["index"] = tool.index
			chunks = append(s.start(), s.chunk(obj{"tool_calls": []obj{call}}, nil))
		}
	}
	s.bindTool(tool, keys)
	if typ == "response.output_item.added" {
		if supplied && tool.initial == "" && !tool.inputDone && !tool.itemDone {
			tool.initial = payload
		}
		return chunks, nil
	}
	if !supplied {
		payload = tool.initial
	}
	chunks = s.emitToolPayload(chunks, tool, payload, true)
	tool.itemDone = true
	return chunks, nil
}

// Without identifiers only an unambiguous open tool of the right type can
// receive bytes. Guessing the most recent tool can corrupt parallel calls.
func (s *ChatStream) onlyOpenTool(kind string) (*chatStreamTool, error) {
	var open *chatStreamTool
	for _, tool := range s.tools {
		if tool.kind == kind && !tool.itemDone {
			if open != nil {
				return nil, ErrResponse
			}
			open = tool
		}
	}
	return open, nil
}

func (s *ChatStream) mapToolInput(typ string, frame obj) ([]any, error) {
	kind, field := "function_call", "arguments"
	if strings.HasPrefix(typ, "response.custom_tool_call_input.") {
		kind, field = "custom_tool_call", "input"
	}
	done := strings.HasSuffix(typ, ".done")
	if !done {
		field = "delta"
	}
	payload, supplied := frame[field].(string)
	if payload == "" && !done {
		return nil, nil
	}
	tool, keys, err := s.findTool(frame, nil, kind)
	if err != nil {
		return nil, err
	}
	if tool == nil && keys == [3]string{} {
		tool, err = s.onlyOpenTool(kind)
		if err != nil {
			return nil, err
		}
	}
	if tool == nil {
		return nil, ErrResponse
	}
	s.bindTool(tool, keys)
	if tool.inputDone || tool.itemDone {
		return nil, nil
	}
	if done {
		tool.inputDone = true
	}
	if !supplied {
		return nil, nil
	}
	return s.emitToolPayload(nil, tool, payload, done), nil
}

func (s *ChatStream) emitToolPayload(chunks []any, tool *chatStreamTool, payload string, snapshot bool) []any {
	if snapshot && tool.payloadSeen {
		return chunks
	}
	tool.payloadSeen = true
	if payload == "" {
		return chunks
	}
	return append(chunks, s.chunk(obj{"tool_calls": []obj{{
		"index": tool.index, "function": obj{"arguments": payload},
	}}}, nil))
}
