package openaichat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/chatwire"
)

// ParseVolceNative extracts the route ID from a matching native request. The
// caller must look that ID up and verify the configured protocol before send.
func ParseVolceNative(source []byte) (*ParsedRequest, error) {
	if len(source) > maxRequest || !utf8.Valid(source) {
		return nil, ErrRequest
	}
	f, ok := requestFields(source)
	if !ok {
		return nil, ErrRequest
	}
	name, ok := textValue(f["model"])
	if !ok || name == "" {
		return nil, ErrRequest
	}
	var stream *bool
	if f["stream"] != nil && (json.Unmarshal(f["stream"], &stream) != nil || stream == nil) {
		return nil, ErrRequest
	}
	return &ParsedRequest{fields: f, stream: stream, model: name}, nil
}

type VolceNativeRequest struct {
	*Prepared
	protocol string
}

func PrepareVolceNative(model string, p *ParsedRequest, policy catalog.ModelPolicy) (*VolceNativeRequest, error) {
	if p == nil || p.fields == nil || model == "" {
		return nil, ErrRequest
	}
	f := maps.Clone(p.fields)
	protocol := policy.UpstreamProtocol()
	thinking := policy.Thinking
	setDefault := thinking != "" && thinking != "auto"
	switch protocol {
	case catalog.ProtocolResponses:
		input := f["input"]
		if len(input) == 0 || (input[0] != '[' && input[0] != '"') || f["messages"] != nil || f["reasoning_effort"] != nil {
			return nil, ErrRequest
		}
		reason := make(map[string]json.RawMessage)
		if v := f["reasoning"]; v != nil {
			var ok bool
			if reason, ok = requestFields(v); !ok {
				return nil, ErrRequest
			}
		}
		// Responses expresses the disabled default by omitting effort. The
		// summary compatibility option is an outbound rewrite, even for an
		// explicit client summary. Preserve other request members.
		if setDefault && thinking != "none" && reason["effort"] == nil {
			reason["effort"], _ = json.Marshal(thinking)
		}
		if policy.DropSummary {
			delete(reason, "summary")
		}
		if len(reason) == 0 {
			delete(f, "reasoning")
		} else {
			f["reasoning"], _ = json.Marshal(reason)
		}
	case catalog.ProtocolMessages:
		messages := f["messages"]
		if len(messages) == 0 || messages[0] != '[' || f["input"] != nil || f["reasoning_effort"] != nil {
			return nil, ErrRequest
		}
		var maxTokens int
		if json.Unmarshal(f["max_tokens"], &maxTokens) != nil || maxTokens <= 0 {
			return nil, ErrRequest
		}
		output := make(map[string]json.RawMessage)
		if v := f["output_config"]; v != nil {
			var ok bool
			if output, ok = requestFields(v); !ok {
				return nil, ErrRequest
			}
		}
		if setDefault && f["thinking"] == nil && output["effort"] == nil {
			if thinking == "none" {
				f["thinking"] = json.RawMessage(`{"type":"disabled"}`)
			} else {
				f["thinking"] = json.RawMessage(`{"type":"adaptive"}`)
				output["effort"], _ = json.Marshal(thinking)
				f["output_config"], _ = json.Marshal(output)
			}
		}
	default:
		return nil, ErrRequest
	}
	f["model"], _ = json.Marshal(model)
	body, err := json.Marshal(f)
	if err != nil || len(body) > maxRequest {
		return nil, ErrRequest
	}
	return &VolceNativeRequest{
		Prepared: &Prepared{endpoint: VolceChatBaseURL + "/" + protocol, body: body, stream: p.stream != nil && *p.stream},
		protocol: protocol,
	}, nil
}

func (p *VolceNativeRequest) NewRequest(ctx context.Context, key string) (*http.Request, error) {
	r, err := p.Prepared.NewRequest(ctx, key)
	if err == nil && p.protocol == catalog.ProtocolMessages {
		r.Header.Set("Anthropic-Version", "2023-06-01")
	}
	return r, err
}

func (p *VolceNativeRequest) DecodeMedia(ctx context.Context, resp *http.Response, emit func(string, []byte) error) (Observation, error) {
	if resp == nil || resp.Body == nil {
		return Observation{}, ErrInvalidResponse
	}
	defer resp.Body.Close()
	o := Observation{HTTPStatus: resp.StatusCode}
	if resp.StatusCode != http.StatusOK {
		return o, ErrHTTPStatus
	}
	media := "application/json"
	if p.stream {
		media = "text/event-stream"
	}
	actual, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	enc := resp.Header.Values("Content-Encoding")
	if err != nil || len(resp.Header.Values("Content-Type")) != 1 || actual != media || resp.ContentLength > maxResponse ||
		(len(enc) != 0 && (len(enc) != 1 || !strings.EqualFold(enc[0], "identity"))) {
		return o, ErrInvalidResponse
	}
	sink := func(data []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if emit != nil {
			return emit(media, data)
		}
		return nil
	}
	if p.stream {
		err = p.decodeStream(ctx, resp.Body, sink)
	} else {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
		if readErr != nil || len(body) > maxResponse || !p.validEnvelope(body) {
			return o, ErrInvalidResponse
		}
		err = sink(body)
	}
	o.Complete = err == nil
	return o, err
}

func (p *VolceNativeRequest) validEnvelope(body []byte) bool {
	if p.protocol == catalog.ProtocolResponses {
		return volceResponseID(body, "completed", "incomplete") != ""
	}
	f, ok := requestFields(body)
	id, _ := textValue(f["id"])
	if !ok || !utf8.Valid(body) || id == "" || f["error"] != nil && !bytes.Equal(f["error"], []byte("null")) {
		return false
	}
	return literal(f["type"], "message") && literal(f["role"], "assistant") && len(f["content"]) > 0 && f["content"][0] == '['
}

func volceResponseID(body []byte, statuses ...string) string {
	f, ok := requestFields(body)
	if !ok || !utf8.Valid(body) || !literal(f["object"], "response") || len(f["output"]) == 0 || f["output"][0] != '[' ||
		(f["error"] != nil && !bytes.Equal(f["error"], []byte("null"))) {
		return ""
	}
	for _, status := range statuses {
		if literal(f["status"], status) {
			id, _ := textValue(f["id"])
			return id
		}
	}
	return ""
}

func (p *VolceNativeRequest) decodeStream(ctx context.Context, source io.Reader, sink func([]byte) error) error {
	r := bufio.NewReaderSize(source, chatwire.MaxEvent)
	remaining := maxResponse
	started := false
	var responseID string
	for ctx.Err() == nil {
		e, ok := chatwire.NextTypedEvent(r, &remaining)
		if !ok {
			break
		}
		if e.Error {
			return ErrUpstreamError
		}
		if !e.HasData {
			continue
		}
		f, ok := requestFields(e.Data)
		typ, _ := textValue(f["type"])
		if !ok || !utf8.Valid(e.Data) || typ == "" || (e.Name != "" && e.Name != typ) {
			return ErrInvalidResponse
		}
		if typ == "error" || typ == "response.failed" {
			return ErrUpstreamError
		}
		var initial, terminal bool
		if p.protocol == catalog.ProtocolResponses {
			if !strings.HasPrefix(typ, "response.") {
				return ErrInvalidResponse
			}
			initial = typ == "response.created"
			terminal = typ == "response.completed" || typ == "response.incomplete"
			if initial {
				responseID = volceResponseID(f["response"], "queued", "in_progress")
				if responseID == "" {
					return ErrInvalidResponse
				}
			}
			if terminal {
				id := volceResponseID(f["response"], strings.TrimPrefix(typ, "response."))
				if id == "" || id != responseID {
					return ErrInvalidResponse
				}
			}
		} else {
			switch typ {
			case "ping":
				continue
			case "message_start":
				initial = true
				if !p.validEnvelope(f["message"]) {
					return ErrInvalidResponse
				}
			case "content_block_start", "content_block_delta", "content_block_stop", "message_delta":
			case "message_stop":
				terminal = true
			default:
				return ErrInvalidResponse
			}
		}
		if started == initial {
			return ErrInvalidResponse
		}
		started = true
		if err := sink(e.Raw); err != nil {
			return err
		}
		if terminal {
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrIncompleteSSE
}
