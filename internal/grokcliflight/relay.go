package grokcliflight

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/codeasier/go-router/internal/grokcliwire"
	"io"
)

var errIncomplete = errors.New("incomplete native Responses stream")
var errProviderFailed = errors.New("native Responses reports failure")

// A terminal model event, not EOF nor [DONE], ends the relay. Buffer at most
// one validated frame; flush nonterminal frames as they arrive. Non-stream
// mode returns the observed native response, never an invented aggregate.
func relay(ctx context.Context, src io.Reader, stream bool, emit func([]byte) error) ([]byte, error) {
	br := bufio.NewReaderSize(io.LimitReader(src, maxTotal+1), grokcliwire.MaxFrame+1)
	total := 0
	for {
		var frame []byte
		for {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			line, e := br.ReadSlice('\n')
			if e != nil || len(line) > grokcliwire.MaxFrame-len(frame) || len(line) > maxTotal-total {
				return nil, errIncomplete
			}
			total += len(line)
			frame = append(frame, line...)
			if bytes.Equal(line, []byte("\n")) || bytes.Equal(line, []byte("\r\n")) {
				break
			}
		}
		ev, e := grokcliwire.ObserveFrame(frame)
		if e != nil {
			return nil, errIncomplete
		}
		switch ev.State {
		case grokcliwire.Failed:
			return nil, errProviderFailed
		case grokcliwire.TransportDone:
			return nil, errIncomplete
		case grokcliwire.Completed:
			if stream {
				return nil, emit(frame)
			}
			var data []byte
			for line := range bytes.SplitSeq(frame, []byte("\n")) {
				line = bytes.TrimSuffix(line, []byte("\r"))
				if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
					data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
					data = append(data, '\n')
				}
			}
			var msg map[string]json.RawMessage
			if json.Unmarshal(data, &msg) != nil {
				return nil, errIncomplete
			}
			raw := bytes.TrimSpace(msg["response"])
			if len(raw) == 0 || raw[0] != '{' {
				return nil, errIncomplete
			}
			var obj map[string]json.RawMessage
			var status, id string
			if json.Unmarshal(raw, &obj) != nil || json.Unmarshal(obj["id"], &id) != nil || id == "" || json.Unmarshal(obj["status"], &status) != nil || status != "completed" || !bytes.HasPrefix(bytes.TrimSpace(obj["output"]), []byte("[")) {
				return nil, errIncomplete
			}
			return raw, nil
		default:
			if stream {
				if e := emit(frame); e != nil {
					return nil, e
				}
			}
		}
	}
}
