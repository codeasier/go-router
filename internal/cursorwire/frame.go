// Package cursorwire implements Cursor AgentService's outer Connect envelopes.
// It does not interpret protobuf, open a connection, or execute server messages.
package cursorwire

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
)

// Envelope sizes are local resource limits, not claims about upstream limits.
const (
	maxFrame  = 4 << 20
	maxTotal  = 32 << 20
	maxFrames = 8192
)

var (
	ErrLimit       = errors.New("cursor envelope exceeds resource limit")
	ErrCompression = errors.New("invalid cursor envelope compression")
	ErrFlags       = errors.New("unsupported cursor envelope flags")
)

// EncodeData wraps an opaque, uncompressed client message in a new buffer.
func EncodeData(message []byte) ([]byte, error) {
	if len(message) > maxFrame {
		return nil, ErrLimit
	}
	b := make([]byte, 5+len(message))
	binary.BigEndian.PutUint32(b[1:5], uint32(len(message)))
	copy(b[5:], message)
	return b, nil
}

// Decoder reads a single response stream. The caller owns its reader and any
// cancellation/deadline. Next returns only data messages, never trailers.
type Decoder struct {
	r                                           io.Reader
	frameLimit, framesLeft, wireLeft, plainLeft int
	stopped                                     error
}

func NewDecoder(r io.Reader) *Decoder {
	return &Decoder{r: r, frameLimit: maxFrame, framesLeft: maxFrames, wireLeft: maxTotal, plainLeft: maxTotal}
}

// Next returns a complete data message (possibly empty), or EOF only at an
// envelope boundary. All errors are sticky; malformed data cannot be retried
// at an attacker-controlled offset.
func (d *Decoder) Next() ([]byte, error) {
	if d.stopped != nil {
		return nil, d.stopped
	}
	for {
		var h [5]byte
		if _, err := io.ReadFull(d.r, h[:]); err != nil {
			return d.stop(err)
		}
		if h[0]&^byte(3) != 0 {
			return d.stop(ErrFlags)
		}
		size := binary.BigEndian.Uint32(h[1:])
		if d.framesLeft == 0 || uint64(size) > uint64(min(d.frameLimit, d.wireLeft)) {
			return d.stop(ErrLimit)
		}
		compressed := h[0]&1 != 0
		if !compressed && uint64(size) > uint64(d.plainLeft) {
			return d.stop(ErrLimit)
		}
		d.framesLeft--
		d.wireLeft -= int(size)
		p := make([]byte, int(size))
		if _, err := io.ReadFull(d.r, p); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return d.stop(err)
		}
		if compressed {
			// gzip.Reader accepts concatenated members; enforce a single
			// decoded budget across them and verify the checksum to EOF.
			z, err := gzip.NewReader(bytes.NewReader(p))
			if err != nil {
				return d.stop(ErrCompression)
			}
			limit := min(d.frameLimit, d.plainLeft)
			p, err = io.ReadAll(io.LimitReader(z, int64(limit)+1))
			_ = z.Close()
			if len(p) > limit {
				return d.stop(ErrLimit)
			}
			if err != nil {
				return d.stop(ErrCompression)
			}
		}
		d.plainLeft -= len(p)
		if h[0]&2 == 0 {
			return p, nil
		}
	}
}
func (d *Decoder) stop(err error) ([]byte, error) { d.stopped = err; return nil, err }
