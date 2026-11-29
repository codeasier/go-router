package cursorwire

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"testing"
	"testing/iotest"
)

func TestPinnedFrames(t *testing.T) {
	b, err := os.ReadFile("testdata/frames.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Name, Wire string
		Data       []string
	}
	if err = json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 6 {
		t.Fatalf("fixture count: %d", len(rows))
	}
	for _, row := range rows {
		t.Run(row.Name, func(t *testing.T) {
			wire, err := hex.DecodeString(row.Wire)
			if err != nil {
				t.Fatal(err)
			}
			check := func(r io.Reader) {
				t.Helper()
				d := NewDecoder(r)
				var got []string
				for {
					p, err := d.Next()
					if err == io.EOF {
						break
					}
					if err != nil || p == nil {
						t.Fatalf("Next = %x, %v", p, err)
					}
					got = append(got, hex.EncodeToString(p))
				}
				if !slices.Equal(got, row.Data) {
					t.Fatalf("got %v want %v", got, row.Data)
				}
				if _, err = d.Next(); err != io.EOF {
					t.Fatalf("EOF did not stick: %v", err)
				}
			}
			// A single read, each possible split, and byte-at-a-time delivery.
			check(iotest.OneByteReader(bytes.NewReader(wire)))
			for split := 0; split <= len(wire); split++ {
				check(io.MultiReader(bytes.NewReader(wire[:split]), bytes.NewReader(wire[split:])))
			}
			switch row.Name {
			case "empty_message", "binary_sequence":
				var encoded []byte
				for _, s := range row.Data {
					p, err := hex.DecodeString(s)
					if err != nil {
						t.Fatal(err)
					}
					f, err := EncodeData(p)
					if err != nil {
						t.Fatal(err)
					}
					encoded = append(encoded, f...)
				}
				if !bytes.Equal(encoded, wire) {
					t.Fatalf("encoded %x != %x", encoded, wire)
				}
			}
		})
	}
}
func gzipBytes(t *testing.T, p []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	if _, err := z.Write(p); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
func frame(flags byte, p []byte) []byte {
	b := make([]byte, 5+len(p))
	b[0] = flags
	binary.BigEndian.PutUint32(b[1:5], uint32(len(p)))
	copy(b[5:], p)
	return b
}
func TestErrors(t *testing.T) {
	gz := gzipBytes(t, []byte("one"))
	badCRC := bytes.Clone(gz)
	badCRC[len(badCRC)-8] ^= 0xff
	for _, tt := range []struct {
		name string
		b    []byte
		want error
	}{
		{"header", []byte{0, 0}, io.ErrUnexpectedEOF}, {"no_body", []byte{0, 0, 0, 0, 1}, io.ErrUnexpectedEOF},
		{"short_body", []byte{0, 0, 0, 0, 2, 1}, io.ErrUnexpectedEOF}, {"oversized_declaration", []byte{0, 255, 255, 255, 255}, ErrLimit},
		{"reserved_flags", frame(0x81, nil), ErrFlags}, {"not_gzip", frame(1, []byte("not gzip")), ErrCompression},
		{"invalid_trailer_gzip", frame(3, []byte{0}), ErrCompression}, {"gzip_crc", frame(1, badCRC), ErrCompression},
		{"gzip_trailing_garbage", frame(1, append(bytes.Clone(gz), 3)), ErrCompression},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDecoder(bytes.NewReader(tt.b))
			for i := 0; i < 2; i++ {
				p, err := d.Next()
				if p != nil || !errors.Is(err, tt.want) {
					t.Fatalf("%x, %v; want %v", p, err, tt.want)
				}
			}
		})
	}
}
func TestBudgets(t *testing.T) {
	bomb := gzipBytes(t, bytes.Repeat([]byte("abc"), 128))
	boundaries := []struct {
		name                                string
		data                                []byte
		frameLimit, frames, wire, plain, ok int
		want                                error
	}{
		{"exact", frame(0, []byte("1234")), 4, 1, 4, 4, 1, io.EOF},
		{"decoded_frame", frame(1, bomb), 64, 2, 256, 512, 0, ErrLimit},
		{"decoded_trailer", frame(3, bomb), 512, 2, 256, 64, 0, ErrLimit},
		{"frame_count", append(frame(2, nil), frame(0, nil)...), 4, 1, 10, 10, 0, ErrLimit},
		{"wire_total", append(frame(2, []byte("abc")), frame(0, []byte("xy"))...), 4, 2, 4, 8, 0, ErrLimit},
		{"plain_total", append(frame(2, []byte("abc")), frame(0, []byte("xy"))...), 4, 2, 8, 4, 0, ErrLimit},
		{"gzip_members_total", frame(1, append(gzipBytes(t, []byte("abc")), gzipBytes(t, []byte("def"))...)), 128, 1, 128, 5, 0, ErrLimit},
		{"gzip_members_exact", frame(1, append(gzipBytes(t, []byte("abc")), gzipBytes(t, []byte("def"))...)), 128, 1, 128, 6, 1, io.EOF},
	}
	for _, s := range boundaries {
		t.Run(s.name, func(t *testing.T) {
			d := &Decoder{r: bytes.NewReader(s.data), frameLimit: s.frameLimit, framesLeft: s.frames, wireLeft: s.wire, plainLeft: s.plain}
			for n := 0; n < s.ok; n++ {
				if _, err := d.Next(); err != nil {
					t.Fatal(err)
				}
			}
			if p, err := d.Next(); p != nil || !errors.Is(err, s.want) {
				t.Fatalf("%x, %v; want %v", p, err, s.want)
			}
		})
	}
}
func TestEncodeLimitAndOwnership(t *testing.T) {
	if p, err := EncodeData(make([]byte, maxFrame+1)); p != nil || err != ErrLimit {
		t.Fatal("oversized input accepted")
	}
	in := []byte("a")
	p, err := EncodeData(in)
	if err != nil {
		t.Fatal(err)
	}
	in[0] = 'b'
	if p[5] != 'a' {
		t.Fatal("input alias")
	}
}
