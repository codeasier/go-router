package cursorrequest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"testing"
)

func makeSizedReplyEvent(size int) []byte {
	wrap := func(b []byte) []byte { return append(binary.AppendUvarint([]byte{10}, uint64(len(b))), b...) }
	for over := 2; over <= 17; over++ {
		n := size - over
		if n < 1 {
			continue
		}
		b := wrap(wrap(wrap(bytes.Repeat([]byte{'A'}, n))))
		if len(b) == size {
			return b
		}
	}
	panic("unrepresentable")
}
func compressReplyEvent(b []byte) []byte {
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	if _, err := w.Write(b); err != nil {
		panic(err)
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
	return z.Bytes()
}
func TestCumulativeReplyWireAndExpandedLimits(t *testing.T) {
	for _, dim := range []string{"expanded", "wire"} {
		for _, delta := range []int{-1, 0, 1} {
			t.Run(dim+map[int]string{-1: "Below", 0: "Exact", 1: "Above"}[delta], func(t *testing.T) {
				firstSize := maxReply / 2
				if dim == "wire" {
					firstSize = 7
				}
				first := makeSizedReplyEvent(firstSize)
				firstZip := compressReplyEvent(first)
				firstCharged := len(first)
				if dim == "wire" {
					firstCharged = len(firstZip)
					if firstCharged <= firstSize {
						t.Fatal("need positive wire overhead")
					}
				}
				end := fixture(t, terminal)
				second := makeSizedReplyEvent(maxReply + delta - firstCharged - (len(end) - 5))
				totalWire, totalPlain := len(firstZip)+len(second)+len(end)-5, len(first)+len(second)+len(end)-5
				if dim == "expanded" && (totalWire >= maxReply || totalPlain != maxReply+delta) || dim == "wire" && (totalPlain >= maxReply || totalWire != maxReply+delta) {
					t.Fatalf("wire=%d expanded=%d", totalWire, totalPlain)
				}
				stream := bytes.Join([][]byte{envelope(1, firstZip), envelope(0, second), end}, nil)
				emits := 0
				err := consume(context.Background(), bytes.NewReader(stream), func(string) error { emits++; return nil })
				if delta <= 0 && err != nil || delta > 0 && err != ErrReply || emits != 2 {
					t.Fatalf("unexpected err=%v emits=%d", err, emits)
				}
				t.Logf("wire=%d expanded=%d finish=%v", totalWire, totalPlain, err == nil)
			})
		}
	}
}
