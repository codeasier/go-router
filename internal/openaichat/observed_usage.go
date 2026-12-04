package openaichat

import (
	"bufio"
	"bytes"
	"encoding/json"
	"math"
	"strings"

	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/chatwire"
)

// Read only ORIGINAL upstream counters, before translation or client-side
// estimates/buffers. Keep the existing all-or-unknown Chat usage contract;
// Messages has no reported total and is not synthesized into this struct.
func observedUsage(protocol string, raw []byte) *Usage {
	if protocol != catalog.ProtocolResponses {
		return nil
	}
	f, valid := requestFields(raw)
	if !valid {
		return nil
	}
	for key := range f {
		if key != "usage" && strings.EqualFold(key, "usage") {
			return nil
		}
	}
	u, valid := requestFields(f["usage"])
	if !valid {
		return nil
	}
	for key, value := range u {
		if strings.EqualFold(key, "estimated") && (key != "estimated" || !bytes.Equal(value, []byte("false"))) {
			return nil
		}
		for _, known := range []string{"input_tokens", "output_tokens", "total_tokens"} {
			if key != known && strings.EqualFold(key, known) {
				return nil
			}
		}
	}
	var out Usage
	for key, target := range map[string]*int64{"input_tokens": &out.PromptTokens, "output_tokens": &out.CompletionTokens, "total_tokens": &out.TotalTokens} {
		value := u[key]
		if len(value) == 0 || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, target) != nil || *target < 0 {
			return nil
		}
	}
	if out.PromptTokens > math.MaxInt64-out.CompletionTokens || out.TotalTokens != out.PromptTokens+out.CompletionTokens {
		return nil
	}
	return &out
}

func observedEventUsage(protocol string, data []byte) *Usage {
	f, ok := requestFields(data)
	kind, _ := textValue(f["type"])
	if !ok || kind != "response.completed" && kind != "response.incomplete" {
		return nil
	}
	return observedUsage(protocol, f["response"])
}

func observedAggregateUsage(protocol string, source []byte, sse bool) *Usage {
	if !sse {
		return observedUsage(protocol, source)
	}
	r := bufio.NewReaderSize(bytes.NewReader(source), chatwire.MaxEvent)
	remaining := len(source)
	for remaining > 0 {
		e, ok := chatwire.NextTypedEvent(r, &remaining)
		if !ok {
			return nil
		}
		if e.HasData {
			f, valid := requestFields(e.Data)
			kind, _ := textValue(f["type"])
			if valid && (kind == "response.completed" || kind == "response.incomplete") {
				return observedEventUsage(protocol, e.Data)
			}
		}
	}
	return nil
}
