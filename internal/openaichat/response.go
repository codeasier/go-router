package openaichat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/codeasier/go-router/internal/chatwire"
)

const maxResponse = 1 << 20

var (
	ErrHTTPStatus      = errors.New("OpenAI-compatible upstream returned a non-success status")
	ErrUpstreamError   = errors.New("OpenAI-compatible upstream returned an error")
	ErrInvalidResponse = errors.New("invalid OpenAI-compatible response")
	ErrIncompleteSSE   = errors.New("OpenAI-compatible stream did not complete")
	ErrDelivery        = errors.New("could not deliver OpenAI-compatible response")
)

type Usage = chatwire.Usage

// Observation is protocol evidence only, not an execution, accounting or
// retry classification. A nil Usage means unknown, not zero.
type Observation struct {
	HTTPStatus int
	Complete   bool
	Usage      *Usage
	// UsageDetails accompanies a validated Usage and is nil whenever Usage is
	// nil: detail counters are never reported without their core counters.
	UsageDetails *chatwire.UsageDetails
	// MessagesUsage carries the validated counters of an Anthropic Messages
	// upstream. It is a separate shape rather than a Usage with a missing
	// member, because Messages reports no total and its input counter excludes
	// the cache counters. Nil means unknown, not zero.
	MessagesUsage *chatwire.MessagesUsage
}

// Decode takes ownership of response.Body and closes it on every path.
// If emit is non-nil, it receives only validated JSON bytes or complete SSE
// data frames, synchronously. An error after an SSE frame means an incomplete
// stream, not authority to start another upstream request.
func (p *Prepared) Decode(ctx context.Context, response *http.Response, emit func([]byte) error) (Observation, error) {
	if emit == nil {
		return p.DecodeMedia(ctx, response, nil)
	}
	return p.DecodeMedia(ctx, response, func(_ string, data []byte) error { return emit(data) })
}

// DecodeMedia additionally tells the dispatcher the validated media type. A
// provider that defaults an omitted stream field to JSON may return JSON to an
// ordinary client that did not request SSE. Do not invent chunks, transcode,
// or retry; explicit modes continue to reject mismatched responses.
func (p *Prepared) DecodeMedia(ctx context.Context, response *http.Response, emit func(string, []byte) error) (Observation, error) {
	var out Observation
	if response == nil {
		return out, ErrInvalidResponse
	}
	out.HTTPStatus = response.StatusCode
	if response.Body != nil {
		defer response.Body.Close()
	}
	if p == nil || p.endpoint == "" || ctx == nil || response.Body == nil {
		return out, ErrInvalidResponse
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if response.StatusCode != http.StatusOK {
		// No body, Location metadata or provider-supplied message in errors.
		return out, ErrHTTPStatus
	}
	if len(response.Header.Values("Content-Type")) != 1 {
		return out, ErrInvalidResponse
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	acceptSSE := media == "text/event-stream" && p.stream
	acceptJSON := media == "application/json" && (!p.stream || p.allowImplicitJSON)
	if err != nil || (!acceptSSE && !acceptJSON) {
		return out, ErrInvalidResponse
	}

	var sink func([]byte) error
	if emit != nil {
		sink = func(data []byte) error { return emit(media, data) }
	}
	var projection *nativeChatResponse
	if p.nativePromptEstimate > 0 {
		projection = &nativeChatResponse{promptTokens: p.nativePromptEstimate, openCodeGo: p.openCodeGo}
	}
	var usage *Usage
	var details *chatwire.UsageDetails
	if media == "text/event-stream" {
		usage, details, err = decodeStream(ctx, response.Body, sink, projection)
	} else {
		usage, details, err = decodeJSON(ctx, response.Body, sink, projection)
	}
	if err != nil {
		return out, err
	}
	out.Complete = true
	out.Usage = usage
	out.UsageDetails = details
	return out, nil
}

func (n *nativeChatResponse) parsePayload(body []byte, kind string) (chatwire.Payload, bool) {
	if n != nil && n.openCodeGo {
		return chatwire.ParsePayloadWithDefaultObject(body, kind)
	}
	return chatwire.ParsePayload(body, kind)
}

func decodeJSON(ctx context.Context, reader io.Reader, emit func([]byte) error, projection *nativeChatResponse) (*Usage, *chatwire.UsageDetails, error) {
	body, err := io.ReadAll(io.LimitReader(reader, maxResponse+1))
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if err != nil || len(body) > maxResponse {
		return nil, nil, ErrInvalidResponse
	}
	p, valid := projection.parsePayload(body, "chat.completion")
	if !valid && errorPayload(body) {
		return nil, nil, ErrUpstreamError
	}
	if !valid || len(p.Choices) == 0 {
		return nil, nil, ErrInvalidResponse
	}
	usage := originalUsage(p, projection)
	var details *chatwire.UsageDetails
	if usage != nil {
		details = p.ConfirmedUsageDetails()
	}
	if projection != nil {
		body, err = projection.clientJSON(body, false, p.Object == "")
		if err != nil {
			return nil, nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	if emit != nil && emit(body) != nil {
		return nil, nil, ErrDelivery
	}
	return usage, details, nil
}

func decodeStream(ctx context.Context, source io.Reader, emit func([]byte) error, projection *nativeChatResponse) (*Usage, *chatwire.UsageDetails, error) {
	r := bufio.NewReaderSize(source, chatwire.MaxEvent)
	remaining := maxResponse
	var sawChoices, sawUsageFrame bool
	var usage *Usage
	var details *chatwire.UsageDetails
	// The last frame that carried choices. The generic lane accepts usage from
	// that frame when the endpoint reports it there instead of in a separate
	// usage-only frame, because it is the endpoint's final usage statement; an
	// earlier counter can be a progress value. The native and OpenCode Go lanes
	// keep the reference rule that only a separate final usage frame confirms
	// usage, so their fixtures stay exact.
	var lastContent chatwire.Payload
	var sawLastContent bool
	for ctx.Err() == nil {
		event, ok := chatwire.NextEvent(r, &remaining)
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !ok {
			break
		}
		if event.Error {
			return nil, nil, ErrUpstreamError
		}
		if !event.HasData {
			continue
		}
		done := bytes.Equal(event.Data, []byte("[DONE]"))
		if done {
			if !sawChoices {
				return nil, nil, ErrIncompleteSSE
			}
			if projection == nil && usage == nil && sawLastContent && len(lastContent.Usage) != 0 {
				usage = lastContent.ConfirmedUsage()
				if usage != nil {
					details = lastContent.ConfirmedUsageDetails()
				}
			}
			if projection != nil {
				// Finish with the same fixed frame reserved by the native
				// encoder, irrespective of upstream comments or line endings.
				event.Raw = []byte(nativeTerminalFrame)
			}
		} else {
			p, valid := projection.parsePayload(event.Data, "chat.completion.chunk")
			if !valid && errorPayload(event.Data) {
				return nil, nil, ErrUpstreamError
			}
			if !valid || sawUsageFrame {
				return nil, nil, ErrIncompleteSSE
			}
			if len(p.Choices) != 0 {
				sawChoices = true
				lastContent, sawLastContent = p, true
			} else {
				if !sawChoices || len(p.Usage) == 0 {
					return nil, nil, ErrIncompleteSSE
				}
				sawUsageFrame = true
				usage = originalUsage(p, projection)
				if usage != nil {
					details = p.ConfirmedUsageDetails()
				}
			}
			if projection != nil {
				data, err := projection.clientJSON(event.Data, true, p.Object == "")
				if err != nil {
					return nil, nil, err
				}
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				if data == nil {
					continue
				}
				event.Raw = append(append([]byte("data: "), data...), '\n', '\n')
			}
		}
		if emit != nil && emit(event.Raw) != nil {
			return nil, nil, ErrDelivery
		}
		if done {
			return usage, details, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return nil, nil, ErrIncompleteSSE
}

func errorPayload(body []byte) bool {
	// Never forward an upstream error object. A present error field, even
	// a poorly formed one, is not a successful response.
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return false
	}
	for key := range fields {
		if strings.EqualFold(key, "error") {
			return true
		}
	}
	return false
}
