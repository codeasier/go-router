// Package volcebridge is the managed VolceAPI facade over the native Go codecs.
package volcebridge

import (
	"context"
	"github.com/codeasier/go-router/internal/protocol"
)

type Converter = protocol.Converter

func Prepare(ctx context.Context, source, target, model string, body []byte, stream bool, thinking string, dropSummary bool, headers []byte) (*Converter, []byte, error) {
	return protocol.Prepare(ctx, protocol.Options{Provider: "volceapi", Source: source, Target: target, Model: model, Stream: stream, Thinking: thinking, DropSummary: dropSummary}, body)
}
