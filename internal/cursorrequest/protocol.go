package cursorrequest

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/codeasier/go-router/internal/protocol"
	"strings"
)

// RunFormat exposes the existing selected Cursor text run to any of the three
// client formats. It uses the same single bound opener as RunText. It does not
// add a transport, identity, tool execution, or provider registration.
func RunFormat(ctx context.Context, s Selection, format string, body []byte, open Open, emit func(string, []byte) error) error {
	model, stream, err := protocol.Inspect(body)
	if err != nil || model != s.Model || emit == nil {
		return ErrRequest
	}
	codec, chat, err := protocol.Prepare(ctx, protocol.Options{Provider: "cursor", Model: s.Model, Source: format, Target: protocol.Chat, Stream: stream, TranslateOnly: true}, body)
	if err != nil {
		return ErrRequest
	}
	chat, err = protocol.ProjectText(chat)
	if err != nil {
		return ErrRequest
	}
	var output strings.Builder
	meta := map[string]any{"id": "chatcmpl-" + randomID(), "object": "chat.completion.chunk", "model": s.Model}
	chunk := func(delta map[string]any, finish any, terminal bool) error {
		meta["choices"] = []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}
		raw, _ := json.Marshal(meta)
		frame := fmt.Appendf(nil, "data: %s\n\n", raw)
		if terminal {
			frame = append(frame, []byte("data: [DONE]\n\n")...)
		}
		translated, err := codec.Event(ctx, frame, terminal)
		if err != nil {
			return err
		}
		if len(translated) > 0 {
			return emit("text/event-stream", translated)
		}
		return nil
	}
	err = RunText(ctx, s, chat, open, func(text string) error {
		if stream {
			return chunk(map[string]any{"content": text}, nil, false)
		}
		output.WriteString(text)
		return nil
	})
	if err != nil {
		return err
	}
	if stream {
		return chunk(map[string]any{}, "stop", true)
	}
	meta["object"] = "chat.completion"
	meta["choices"] = []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": output.String()}, "finish_reason": "stop"}}
	raw, _ := json.Marshal(meta)
	translated, err := codec.JSON(ctx, raw, false)
	if err != nil {
		return err
	}
	return emit("application/json", translated)
}
