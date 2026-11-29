package traeenterprisewire

import (
	"context"
	"encoding/json"
)

// Prepared contains only the common SOLO translator's output. It is not an
// arbitrary top-level request map: ingress cannot override the enterprise
// session, channel, model, destination or credential metadata. Inputs are
// already size-bounded by the caller; they are encoded before return, not retained.
type Prepared struct {
	Messages        []json.RawMessage
	Tools           []json.RawMessage
	ReasoningEffort string
}

// Encode constructs an enterprise SOLO JSON body around already-translated
// messages/tools. It always asks SOLO for a stream; whether to aggregate that
// stream into one client response is a separate downstream decision.
func (c Connection) Encode(ctx context.Context, catalog Catalog, requested string, in Prepared) ([]byte, error) {
	body, _, err := c.EncodeWithModel(ctx, catalog, requested, in)
	return body, err
}

// EncodeWithModel returns the envelope and the same model that was put on its
// wire. Adapters can label the client response without resolving twice or
// reparsing an outbound body.
func (c Connection) EncodeWithModel(ctx context.Context, catalog Catalog, requested string, in Prepared) ([]byte, string, error) {
	fields, err := c.NewFields(ctx, catalog, requested)
	if err != nil {
		return nil, "", err
	}
	body, err := encodePrepared(fields, in)
	if err != nil {
		return nil, "", err
	}
	return body, fields.Model, nil
}
func encodePrepared(fields Fields, in Prepared) ([]byte, error) {
	type envelope struct {
		Fields
		Messages  []json.RawMessage `json:"messages"`
		Tools     []json.RawMessage `json:"tools,omitempty"`
		Reasoning string            `json:"reasoning_effort,omitempty"`
	}
	result := envelope{Fields: fields, Messages: in.Messages, Tools: in.Tools}
	if result.Messages == nil {
		result.Messages = []json.RawMessage{}
	}
	if r := in.ReasoningEffort; r != "auto" && r != "none" {
		result.Reasoning = r
	}
	return json.Marshal(result)
}
