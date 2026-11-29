package cursorrequest

import (
	"bytes"
	"context"
	"encoding/binary"
	"github.com/codeasier/go-router/internal/cursorwire"
	"io"
	"unicode/utf8"
)

const maxReply = 4 << 20
const maxEvents = 8192

// Only a single unambiguous length-delimited field is admitted at each
// layer. A tool/context request, mixed envelope or unknown event cannot
// inadvertently be surfaced as text or treated as a successful turn.
func sole(p []byte) (int, []byte, bool) {
	if len(p) < 2 || p[0]&7 != 2 || p[0]&128 != 0 {
		return 0, nil, false
	}
	n, k := binary.Uvarint(p[1:])
	if k < 1 || (k > 1 && p[k] == 0) || n != uint64(len(p)-1-k) {
		return 0, nil, false
	}
	return int(p[0] >> 3), p[1+k:], true
}

func consume(ctx context.Context, r io.Reader, emit func(string) error) error {
	wireLeft, plainLeft := maxReply, maxReply
	anyText := false
	for i := 0; i < maxEvents; i++ {
		if e := ctx.Err(); e != nil {
			return e
		}
		var h [5]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			if e := ctx.Err(); e != nil {
				return e
			}
			return ErrReply
		}
		n := binary.BigEndian.Uint32(h[1:])
		if h[0] > 1 || uint64(n) > uint64(wireLeft) {
			return ErrReply
		}
		wireLeft -= int(n)
		// LimitReader prevents a truncated message borrowing following bytes beyond
		// its declared length. The shared decoder bounds inflation before allocation.
		p, err := cursorwire.NewDecoder(io.MultiReader(bytes.NewReader(h[:]), io.LimitReader(r, int64(n)))).Next()
		if e := ctx.Err(); e != nil {
			return e
		}
		if err != nil || len(p) > plainLeft {
			return ErrReply
		}
		plainLeft -= len(p)
		num, p, ok := sole(p)
		if !ok || num != 1 {
			return ErrReply
		}
		num, p, ok = sole(p)
		if !ok {
			return ErrReply
		}
		switch num {
		case 1:
			num, p, ok = sole(p)
			if !ok || num != 1 || !utf8.Valid(p) {
				return ErrReply
			}
			if len(p) > 0 {
				if err = emit(string(p)); err != nil {
					return err
				}
				anyText = true
			}
		case 14:
			if len(p) != 0 || !anyText {
				return ErrReply
			}
			return ctx.Err()
		default:
			return ErrReply
		}
	}
	return ErrReply
}
