package minimaxcodewire

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
)

// ScanSSE owns a native Messages SSE body; it never opens a connection or
// retries. Forward receives one complete validated frame, with exact wire
// bytes including comments and LF/CRLF. Provider error payloads aren't echoed.
// A missing message_stop, truncation, byte limit, callback failure, or
// cancellation cannot return complete usage. Close must unblock Read.
func ScanSSE(ctx context.Context, src io.ReadCloser, budget int, forward func([]byte) error) (Usage, error) {
	if src == nil {
		return Usage{}, errWire
	}
	closeBody := sync.OnceFunc(func() { _ = src.Close() })
	defer closeBody()
	stop := context.AfterFunc(ctx, closeBody)
	defer stop()
	if budget <= 0 {
		return Usage{}, errWire
	}
	r := bufio.NewReaderSize(io.LimitReader(src, int64(budget)), 64<<10)
	var observer StreamUsage
	for {
		if e := ctx.Err(); e != nil {
			return Usage{}, e
		}
		var frame, data []byte
		var declared string
		hasData, named := false, false
		for {
			line, e := r.ReadSlice('\n')
			if e != nil {
				if ctx.Err() != nil {
					return Usage{}, ctx.Err()
				}
				return Usage{}, errors.New("incomplete MiniMax Code SSE frame")
			}
			if len(line) > budget || len(line) > (64<<10)-len(frame) {
				return Usage{}, errWire
			}
			budget -= len(line)
			frame = append(frame, line...)
			line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte{'\n'}), []byte{'\r'})
			if len(line) == 0 {
				break
			}
			name, value, _ := bytes.Cut(line, []byte{':'})
			value = bytes.TrimPrefix(value, []byte{' '})
			switch string(name) {
			case "": // SSE comment
			case "event":
				if named {
					return Usage{}, errWire
				}
				declared = string(value)
				named = true
			case "data":
				if hasData {
					data = append(data, '\n')
				}
				hasData = true
				data = append(data, value...)
			default:
				return Usage{}, errWire
			}
		}
		if named && !hasData {
			return Usage{}, errWire
		}
		if hasData {
			if named {
				m, e := object(data)
				if e != nil || declared != text(m["type"]) {
					return Usage{}, errWire
				}
			}
			if e := observer.Observe(data); e != nil {
				return Usage{}, e
			}
		}
		if e := ctx.Err(); e != nil {
			return Usage{}, e
		}
		if forward != nil {
			if e := forward(frame); e != nil {
				return Usage{}, e
			}
		}
		// The final callback can cancel while forwarding message_stop. Do not
		// seal usage as successful after that downstream disconnect.
		if e := ctx.Err(); e != nil {
			return Usage{}, e
		}
		if u, ok := observer.Completed(); ok {
			return u, nil
		}
	}
}
