package cursorrequest

import (
	"bytes"
	"context"
	"github.com/codeasier/go-router/internal/protocol"
	"io"
	"strings"
	"testing"
)

func TestOtherClientProtocols(t *testing.T) {
	for _, source := range []string{protocol.Chat, protocol.Responses, protocol.Messages} {
		t.Run(source, func(t *testing.T) {
			calls := 0
			open := func(context.Context, []byte) (io.ReadCloser, error) {
				calls++
				return io.NopCloser(bytes.NewReader(append(fixture(t, textA), fixture(t, terminal)...))), nil
			}
			raw := `{"model":"picked-model","stream":false,"messages":[{"role":"user","content":"hi"}]}`
			if source == protocol.Responses {
				raw = `{"model":"picked-model","stream":false,"input":"hi"}`
			}
			var out string
			err := RunFormat(t.Context(), chosen, source, []byte(raw), open, func(media string, b []byte) error {
				if media != "application/json" {
					t.Error(media)
				}
				out += string(b)
				return nil
			})
			if err != nil || calls != 1 || !strings.Contains(out, "A") {
				t.Fatalf("calls=%d, err=%v, %s", calls, err, out)
			}
		})
	}
}
