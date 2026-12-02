package protocol

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/chatwire"
)

type tool struct {
	index, block      int
	id, name, args    string
	closed, announced bool
}
type streamState struct {
	id, model, text, reason, finish        string
	created                                int64
	started, finished, chatFinished        bool
	tools                                  map[int]*tool
	toolKeys                               map[string]*tool
	nextBlock, textBlock, reasonBlock, seq int
	textOpen, reasonOpen                   bool
	usage                                  object
	responseItems                          map[int]object
	responseID                             string
	seenText, seenReason                   bool
}

func (c *Converter) state() *streamState {
	if c.stream == nil {
		c.stream = &streamState{tools: map[int]*tool{}, model: c.options.Model, created: time.Now().Unix(), responseItems: map[int]object{}}
	}
	return c.stream
}
func (c *Converter) inputState() *streamState {
	if c.incoming == nil {
		c.incoming = &streamState{tools: map[int]*tool{}, toolKeys: map[string]*tool{}, model: c.options.Model, created: time.Now().Unix()}
	}
	return c.incoming
}
func (s *streamState) chunk(delta object, finish any) object {
	return object{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model, "choices": []any{object{"index": 0, "delta": delta, "finish_reason": finish}}}
}
func (c *Converter) Event(ctx context.Context, frame []byte, terminal bool) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s := c.state()
	if s.finished {
		return nil, ErrShape
	}
	remaining := len(frame)
	r := bufio.NewReader(bytes.NewReader(frame))
	var out bytes.Buffer
	for remaining > 0 {
		e, ok := chatwire.NextTypedEvent(r, &remaining)
		if !ok {
			return nil, ErrShape
		}
		if e.Error {
			return nil, ErrShape
		}
		if !e.HasData {
			continue
		}
		if bytes.Equal(e.Data, []byte("[DONE]")) {
			if c.options.Source == c.options.Target {
				out.Write(e.Raw)
			}
			continue
		}
		b, err := Decode(e.Data)
		if err != nil || truth(b["error"]) {
			return nil, ErrShape
		}
		if c.options.Source == c.options.Target {
			out.Write(e.Raw)
			continue
		}
		chunks := []object{}
		switch c.options.Target {
		case Chat:
			chunks = append(chunks, b)
		case Messages:
			chunks = c.messageChunks(b)
		case Responses:
			chunks = c.responseChunks(b)
		}
		for _, chunk := range chunks {
			switch c.options.Source {
			case Chat:
				writeEvent(&out, "", chunk)
			case Messages:
				for _, event := range c.claudeEvents(chunk) {
					writeEvent(&out, text(event["type"]), event)
				}
			case Responses:
				for _, event := range c.responseEvents(chunk, false) {
					writeEvent(&out, text(event["type"]), event)
				}
			}
		}
	}
	if terminal {
		if c.options.Source == Responses && c.options.Target != Responses {
			for _, event := range c.responseEvents(nil, true) {
				writeEvent(&out, text(event["type"]), event)
			}
		}
		if c.options.Source == Chat && c.options.Target != Chat {
			out.WriteString("data: [DONE]\n\n")
		}
		s.finished = true
	}
	return out.Bytes(), nil
}
func writeEvent(b *bytes.Buffer, name string, v any) {
	if name != "" {
		fmt.Fprintf(b, "event: %s\n", name)
	}
	fmt.Fprintf(b, "data: %s\n\n", encode(v))
}
func (c *Converter) messageChunks(b object) []object {
	s := c.inputState()
	out := []object{}
	switch text(b["type"]) {
	case "message_start":
		m := obj(b["message"])
		s.id = "chatcmpl-" + text(first(m["id"], id("msg_")))
		s.model = text(m["model"])
		s.usage = object{}
		copyFields(s.usage, obj(m["usage"]), "input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens")
		out = append(out, s.chunk(object{"role": "assistant"}, nil))
	case "content_block_start":
		p := obj(b["content_block"])
		if p["type"] == "tool_use" {
			index := int(number(b["index"]))
			t := &tool{index: len(s.tools), id: text(p["id"]), name: text(p["name"])}
			s.tools[index] = t
			out = append(out, s.chunk(object{"tool_calls": []any{object{"index": t.index, "id": t.id, "type": "function", "function": object{"name": t.name, "arguments": ""}}}}, nil))
		}
	case "content_block_delta":
		d := obj(b["delta"])
		switch d["type"] {
		case "text_delta":
			if text(d["text"]) != "" {
				out = append(out, s.chunk(object{"content": d["text"]}, nil))
			}
		case "thinking_delta":
			if text(d["thinking"]) != "" {
				out = append(out, s.chunk(object{"reasoning_content": d["thinking"]}, nil))
			}
		case "input_json_delta":
			if t := s.tools[int(number(b["index"]))]; t != nil {
				out = append(out, s.chunk(object{"tool_calls": []any{object{"index": t.index, "id": t.id, "function": object{"arguments": d["partial_json"]}}}}, nil))
			}
		}
	case "message_delta":
		if s.usage == nil {
			s.usage = object{}
		}
		copyFields(s.usage, obj(b["usage"]), "input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens")
		d := obj(b["delta"])
		finish := text(d["stop_reason"])
		if finish != "" {
			switch finish {
			case "end_turn":
				finish = "stop"
			case "tool_use":
				finish = "tool_calls"
			case "max_tokens":
				finish = "length"
			}
			s.finish = finish
			f := s.chunk(object{}, finish)
			u := s.usage
			in := number(u["input_tokens"]) + number(u["cache_read_input_tokens"]) + number(u["cache_creation_input_tokens"])
			output := number(u["output_tokens"])
			usage := object{"prompt_tokens": in, "completion_tokens": output, "total_tokens": in + output}
			if cache := number(u["cache_read_input_tokens"]); cache > 0 {
				usage["prompt_tokens_details"] = object{"cached_tokens": cache}
			}
			f["usage"] = usage
			out = append(out, f)
			s.chatFinished = true
		}
	case "message_stop":
		if !s.chatFinished {
			out = append(out, s.chunk(object{}, "stop"))
			s.chatFinished = true
		}
	}
	return out
}
func (c *Converter) responseChunks(b object) []object {
	s := c.inputState()
	if s.id == "" {
		s.id = id("chatcmpl-")
	}
	out := []object{}
	switch text(b["type"]) {
	case "response.created":
	case "response.output_text.delta":
		s.seenText = true
		out = append(out, s.chunk(object{"content": b["delta"]}, nil))
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		s.seenReason = true
		out = append(out, s.chunk(object{"reasoning_content": b["delta"]}, nil))
	case "response.output_item.added":
		item := obj(b["item"])
		if item["type"] == "function_call" || item["type"] == "custom_tool_call" {
			index := int(number(b["output_index"]))
			t := s.toolKeys[text(item["id"])]
			if t == nil {
				t = &tool{index: len(s.tools), id: text(first(item["call_id"], item["id"])), name: text(item["name"])}
				if key := text(item["id"]); key != "" {
					s.toolKeys[key] = t
				}
			}
			s.tools[index] = t
			out = append(out, s.chunk(object{"tool_calls": []any{object{"index": t.index, "id": t.id, "type": "function", "function": object{"name": t.name, "arguments": ""}}}}, nil))
		}
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		t := s.toolKeys[text(b["item_id"])]
		if t == nil {
			t = s.tools[int(number(b["output_index"]))]
		}
		if t != nil {
			t.args += text(b["delta"])
			out = append(out, s.chunk(object{"tool_calls": []any{object{"index": t.index, "function": object{"arguments": b["delta"]}}}}, nil))
		}
	case "response.output_item.done":
		item := obj(b["item"])
		t := s.toolKeys[text(item["id"])]
		if t == nil {
			t = s.tools[int(number(b["output_index"]))]
		}
		if t != nil && t.args == "" && text(item["arguments"]) != "" {
			t.args = text(item["arguments"])
			out = append(out, s.chunk(object{"tool_calls": []any{object{"index": t.index, "function": object{"arguments": t.args}}}}, nil))
		}
	case "response.completed", "response.incomplete":
		r := obj(b["response"])
		finish := "stop"
		if len(s.tools) > 0 {
			finish = "tool_calls"
		}
		if b["type"] == "response.incomplete" {
			finish = "length"
		}
		f := s.chunk(object{}, finish)
		if u := obj(r["usage"]); u != nil {
			usage := object{"prompt_tokens": u["input_tokens"], "completion_tokens": u["output_tokens"], "total_tokens": u["total_tokens"]}
			if d := obj(u["input_tokens_details"]); d != nil {
				usage["prompt_tokens_details"] = d
			}
			if d := obj(u["output_tokens_details"]); d != nil {
				usage["completion_tokens_details"] = d
			}
			f["usage"] = usage
		}
		out = append(out, f)
	}
	return out
}
func (c *Converter) claudeEvents(chunk object) []object {
	s := c.state()
	choices := list(chunk["choices"])
	if len(choices) == 0 {
		return nil
	}
	ch := obj(choices[0])
	d := obj(ch["delta"])
	out := []object{}
	if u := obj(chunk["usage"]); u != nil {
		s.usage = object{"input_tokens": number(u["prompt_tokens"]), "output_tokens": number(u["completion_tokens"])}
		details := obj(u["prompt_tokens_details"])
		cache, create := number(details["cached_tokens"]), number(details["cache_creation_tokens"])
		s.usage["input_tokens"] = number(u["prompt_tokens"]) - cache - create
		if cache > 0 {
			s.usage["cache_read_input_tokens"] = cache
		}
		if create > 0 {
			s.usage["cache_creation_input_tokens"] = create
		}
	}
	if !s.started {
		s.started = true
		s.id = strings.TrimPrefix(text(chunk["id"]), "chatcmpl-")
		if len(s.id) < 8 {
			s.id = id("msg_")
		}
		s.model = text(first(chunk["model"], "unknown"))
		out = append(out, object{"type": "message_start", "message": object{"id": s.id, "type": "message", "role": "assistant", "model": s.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": object{"input_tokens": 0, "output_tokens": 0}}})
	}
	closeText := func() {
		if s.textOpen {
			out = append(out, object{"type": "content_block_stop", "index": s.textBlock})
			s.textOpen = false
		}
	}
	closeReason := func() {
		if s.reasonOpen {
			out = append(out, object{"type": "content_block_stop", "index": s.reasonBlock})
			s.reasonOpen = false
		}
	}
	if reason := text(first(d["reasoning_content"], d["reasoning"])); reason != "" {
		closeText()
		if !s.reasonOpen {
			s.reasonBlock = s.nextBlock
			s.nextBlock++
			s.reasonOpen = true
			out = append(out, object{"type": "content_block_start", "index": s.reasonBlock, "content_block": object{"type": "thinking", "thinking": ""}})
		}
		out = append(out, object{"type": "content_block_delta", "index": s.reasonBlock, "delta": object{"type": "thinking_delta", "thinking": reason}})
	}
	if content := joinParts(d["content"], "", "text"); content != "" {
		closeReason()
		if !s.textOpen {
			s.textBlock = s.nextBlock
			s.nextBlock++
			s.textOpen = true
			out = append(out, object{"type": "content_block_start", "index": s.textBlock, "content_block": object{"type": "text", "text": ""}})
		}
		out = append(out, object{"type": "content_block_delta", "index": s.textBlock, "delta": object{"type": "text_delta", "text": content}})
	}
	for _, v := range list(d["tool_calls"]) {
		tc := obj(v)
		index := int(number(tc["index"]))
		fn := obj(tc["function"])
		t := s.tools[index]
		if t == nil && truth(tc["id"]) {
			closeText()
			closeReason()
			t = &tool{index: index, block: s.nextBlock, id: text(tc["id"]), name: text(fn["name"])}
			s.nextBlock++
			s.tools[index] = t
			out = append(out, object{"type": "content_block_start", "index": t.block, "content_block": object{"type": "tool_use", "id": t.id, "name": strings.TrimPrefix(t.name, "proxy_"), "input": object{}}})
		}
		if t != nil {
			t.args += text(fn["arguments"])
		}
	}
	if truth(ch["finish_reason"]) {
		closeReason()
		closeText()
		for _, index := range toolIndices(s.tools) {
			t := s.tools[index]
			if t.closed {
				continue
			}
			if t.args != "" {
				out = append(out, object{"type": "content_block_delta", "index": t.block, "delta": object{"type": "input_json_delta", "partial_json": t.args}})
			}
			out = append(out, object{"type": "content_block_stop", "index": t.block})
			t.closed = true
		}
		usage := s.usage
		if usage == nil {
			usage = object{"input_tokens": 0, "output_tokens": 0}
		}
		out = append(out, object{"type": "message_delta", "delta": object{"stop_reason": claudeFinish(text(ch["finish_reason"]))}, "usage": usage}, object{"type": "message_stop"})
	}
	return out
}
func toolIndices(tools map[int]*tool) []int {
	out := make([]int, 0, len(tools))
	for k := range tools {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

func (c *Converter) aggregate(ctx context.Context, raw []byte) ([]byte, error) {
	r := bufio.NewReader(bytes.NewReader(raw))
	remaining := len(raw)
	items := map[int]any{}
	response := object{}
	var txt, reason strings.Builder
	calls := map[int]*tool{}
	terminal := false
	for remaining > 0 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		ev, ok := chatwire.NextTypedEvent(r, &remaining)
		if !ok || ev.Error {
			return nil, ErrShape
		}
		if !ev.HasData {
			continue
		}
		if bytes.Equal(ev.Data, []byte("[DONE]")) {
			terminal = true
			break
		}
		b, e := Decode(ev.Data)
		if e != nil {
			return nil, e
		}
		kind := text(b["type"])
		if c.options.Target == Responses {
			index := int(number(b["output_index"]))
			if index < 0 || index > 4095 {
				return nil, ErrShape
			}
			if kind == "response.output_item.done" {
				items[index] = b["item"]
			}
			if kind == "response.completed" || kind == "response.incomplete" {
				response = obj(b["response"])
				terminal = true
				break
			}
			continue
		}
		chunks := []object{b}
		if c.options.Target == Messages {
			chunks = c.messageChunks(b)
			terminal = kind == "message_stop"
		}
		for _, b := range chunks {
			copyFields(response, b, "id", "created", "model", "usage")
			a := list(b["choices"])
			if len(a) == 0 {
				continue
			}
			ch := obj(a[0])
			d := obj(ch["delta"])
			txt.WriteString(text(d["content"]))
			reason.WriteString(text(d["reasoning_content"]))
			if truth(ch["finish_reason"]) {
				response["finish"] = ch["finish_reason"]
			}
			for _, v := range list(d["tool_calls"]) {
				p := obj(v)
				index := int(number(p["index"]))
				t := calls[index]
				if t == nil {
					t = &tool{}
					calls[index] = t
				}
				if s := text(p["id"]); s != "" {
					t.id = s
				}
				fn := obj(p["function"])
				if s := text(fn["name"]); s != "" {
					t.name = s
				}
				t.args += text(fn["arguments"])
			}
		}
	}
	if !terminal {
		return nil, ErrShape
	}
	if c.options.Target == Responses {
		if len(list(response["output"])) == 0 && len(items) > 0 {
			out := []any{}
			for i := 0; i < len(items); i++ {
				if items[i] != nil {
					out = append(out, items[i])
				}
			}
			response["output"] = out
		}
		return encode(c.convertJSON(response, Responses, c.options.Source)), nil
	}
	m := object{"role": "assistant", "content": txt.String()}
	if reason.Len() > 0 {
		m["reasoning_content"] = reason.String()
	}
	if len(calls) > 0 {
		a := []any{}
		for _, i := range toolIndices(calls) {
			t := calls[i]
			a = append(a, object{"id": t.id, "type": "function", "function": object{"name": t.name, "arguments": t.args}})
		}
		m["tool_calls"] = a
	}
	response["object"] = "chat.completion"
	response["choices"] = []any{object{"index": 0, "message": m, "finish_reason": first(response["finish"], "stop")}}
	delete(response, "finish")
	return encode(c.convertJSON(response, Chat, c.options.Source)), nil
}
