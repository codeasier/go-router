package protocol

import (
	"encoding/json"
	"sort"
)

func (c *Converter) responseEvents(chunk object, flush bool) []object {
	s := c.state()
	events := []object{}
	emit := func(kind string, b object) {
		s.seq++
		b["type"] = kind
		b["sequence_number"] = s.seq
		events = append(events, b)
	}
	complete := func() {
		if s.chatFinished {
			return
		}
		s.chatFinished = true
		items := []any{}
		indices := []int{}
		for i := range s.responseItems {
			indices = append(indices, i)
		}
		sort.Ints(indices)
		for _, i := range indices {
			items = append(items, s.responseItems[i])
		}
		r := object{"id": s.responseID, "object": "response", "created_at": s.created, "status": "completed", "background": false, "error": nil, "output": items}
		if s.usage != nil {
			r["usage"] = s.usage
		}
		emit("response.completed", object{"response": r})
	}
	if flush {
		if s.finish != "" {
			complete()
		}
		return events
	}
	if u := obj(chunk["usage"]); u != nil {
		s.usage = object{"input_tokens": number(first(u["prompt_tokens"], u["input_tokens"])), "output_tokens": number(first(u["completion_tokens"], u["output_tokens"])), "total_tokens": number(first(u["total_tokens"], number(u["prompt_tokens"])+number(u["completion_tokens"])))}
		copyFields(s.usage, u, "input_tokens_details", "output_tokens_details")
	}
	choices := list(chunk["choices"])
	if len(choices) == 0 {
		if s.finish != "" && s.usage != nil {
			complete()
		}
		return events
	}
	choice := obj(choices[0])
	d := obj(choice["delta"])
	if !s.started {
		s.started = true
		s.responseID = "resp_" + text(first(chunk["id"], id("")))
		emit("response.created", object{"response": object{"id": s.responseID, "object": "response", "created_at": s.created, "status": "in_progress", "background": false, "error": nil, "output": []any{}}})
		emit("response.in_progress", object{"response": object{"id": s.responseID, "object": "response", "created_at": s.created, "status": "in_progress"}})
	}
	msgID := "msg_" + s.responseID + "_0"
	reasonID := "rs_" + s.responseID + "_0"
	closeReason := func() {
		if !s.reasonOpen {
			return
		}
		s.reasonOpen = false
		emit("response.reasoning_summary_text.done", object{"item_id": reasonID, "output_index": 0, "summary_index": 0, "text": s.reason})
		part := object{"type": "summary_text", "text": s.reason}
		emit("response.reasoning_summary_part.done", object{"item_id": reasonID, "output_index": 0, "summary_index": 0, "part": part})
		item := object{"id": reasonID, "type": "reasoning", "summary": []any{part}}
		emit("response.output_item.done", object{"output_index": 0, "item": item})
		s.responseItems[0] = item
	}
	closeText := func() {
		if !s.textOpen {
			return
		}
		s.textOpen = false
		emit("response.output_text.done", object{"item_id": msgID, "output_index": 0, "content_index": 0, "text": s.text, "logprobs": []any{}})
		part := object{"type": "output_text", "annotations": []any{}, "logprobs": []any{}, "text": s.text}
		emit("response.content_part.done", object{"item_id": msgID, "output_index": 0, "content_index": 0, "part": part})
		item := object{"id": msgID, "type": "message", "content": []any{part}, "role": "assistant"}
		emit("response.output_item.done", object{"output_index": 0, "item": item})
		s.responseItems[0] = item
	}
	if reason := text(first(d["reasoning_content"], d["reasoning"])); reason != "" {
		if !s.reasonOpen && !s.seenReason {
			s.reasonOpen = true
			s.seenReason = true
			emit("response.output_item.added", object{"output_index": 0, "item": object{"id": reasonID, "type": "reasoning", "summary": []any{}}})
			emit("response.reasoning_summary_part.added", object{"item_id": reasonID, "output_index": 0, "summary_index": 0, "part": object{"type": "summary_text", "text": ""}})
		}
		s.reason += reason
		emit("response.reasoning_summary_text.delta", object{"item_id": reasonID, "output_index": 0, "summary_index": 0, "delta": reason})
	}
	if content := text(d["content"]); content != "" {
		closeReason()
		if !s.textOpen && !s.seenText {
			s.textOpen = true
			s.seenText = true
			emit("response.output_item.added", object{"output_index": 0, "item": object{"id": msgID, "type": "message", "content": []any{}, "role": "assistant"}})
			emit("response.content_part.added", object{"item_id": msgID, "output_index": 0, "content_index": 0, "part": object{"type": "output_text", "annotations": []any{}, "logprobs": []any{}, "text": ""}})
		}
		s.text += content
		emit("response.output_text.delta", object{"item_id": msgID, "output_index": 0, "content_index": 0, "delta": content, "logprobs": []any{}})
	}
	for _, v := range list(d["tool_calls"]) {
		closeReason()
		closeText()
		tc := obj(v)
		fn := obj(tc["function"])
		index := int(number(tc["index"]))
		t := s.tools[index]
		if t == nil {
			t = &tool{index: index, id: text(tc["id"]), name: text(fn["name"])}
			s.tools[index] = t
		}
		if id := text(tc["id"]); id != "" {
			t.id = id
		}
		if name := text(fn["name"]); name != "" {
			t.name = name
		}
		if !t.announced && t.id != "" && t.name != "" {
			t.announced = true
			kind := "function_call"
			prefix := "fc_"
			if c.custom[t.name] {
				kind, prefix = "custom_tool_call", "ctc_"
			}
			item := object{"id": prefix + t.id, "type": kind, "call_id": t.id, "name": t.name}
			if kind == "custom_tool_call" {
				item["input"] = ""
			} else {
				item["arguments"] = ""
			}
			emit("response.output_item.added", object{"output_index": index, "item": item})
		}
		if args := text(fn["arguments"]); args != "" {
			t.args += args
			if t.announced && !c.custom[t.name] {
				emit("response.function_call_arguments.delta", object{"item_id": "fc_" + t.id, "output_index": index, "delta": args})
			}
		}
	}
	if truth(choice["finish_reason"]) {
		closeText()
		closeReason()
		for _, i := range toolIndices(s.tools) {
			t := s.tools[i]
			if t.closed {
				continue
			}
			t.closed = true
			args := t.args
			if args == "" {
				args = "{}"
			}
			item := object{"id": "fc_" + t.id, "type": "function_call", "call_id": t.id, "name": t.name, "arguments": args}
			if c.custom[t.name] {
				input := args
				var parsed map[string]any
				if json.Unmarshal([]byte(args), &parsed) == nil {
					if s, ok := parsed["input"].(string); ok {
						input = s
					}
				}
				emit("response.custom_tool_call_input.delta", object{"item_id": "ctc_" + t.id, "output_index": i, "delta": input})
				emit("response.custom_tool_call_input.done", object{"item_id": "ctc_" + t.id, "output_index": i, "input": input})
				item = object{"id": "ctc_" + t.id, "type": "custom_tool_call", "call_id": t.id, "name": t.name, "input": input}
			} else {
				emit("response.function_call_arguments.done", object{"item_id": "fc_" + t.id, "output_index": i, "arguments": args})
			}
			emit("response.output_item.done", object{"output_index": i, "item": item})
			s.responseItems[i] = item
		}
		s.finish = text(choice["finish_reason"])
		if s.usage != nil || c.options.Target != Chat {
			complete()
		}
	}
	return events
}
