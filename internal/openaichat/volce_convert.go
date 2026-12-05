package openaichat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/chatwire"
	"github.com/codeasier/go-router/internal/protocol"
	"github.com/codeasier/go-router/internal/volcebridge"
)

type VolceConverted struct {
	*Prepared
	converter           *volcebridge.Converter
	source, target      string
	clientStreaming     bool
	authHeader, session string
}

// PrepareProviderConverted is for an already-selected immutable connection.
// The caller supplies its fixed endpoint and protocol; the body cannot set them.
func PrepareProviderConverted(ctx context.Context, options protocol.Options, endpoint string, raw []byte, input *ParsedRequest, headers http.Header, session string) (*VolceConverted, error) {
	if input == nil || input.fields == nil || validateVolceSource(options.Source, input.fields) != nil {
		return nil, ErrRequest
	}
	options.Stream = input.stream != nil && *input.stream
	accept := strings.Join(headers.Values("Accept"), ",")
	acceptJSON := strings.Contains(accept, "application/json")
	acceptSSE := strings.Contains(accept, "text/event-stream")
	clientStreaming := options.Stream
	if input.stream == nil {
		options.Stream = !acceptJSON || acceptSSE
		clientStreaming = acceptSSE
	}
	codec, body, err := protocol.Prepare(ctx, options, raw)
	if err != nil || len(body) > maxRequest {
		return nil, ErrRequest
	}
	prepared := &VolceConverted{Prepared: &Prepared{endpoint: endpoint, body: body, stream: options.Stream, allowImplicitJSON: input.stream == nil && !acceptSSE}, converter: codec, source: options.Source, target: options.Target, clientStreaming: clientStreaming, session: session}
	if options.Target == protocol.Chat {
		parsed, e := parseRequest(body)
		if e != nil {
			return nil, ErrRequest
		}
		transform := completeNativeChatFilter
		switch options.Provider {
		case "volceapi", "xai", "xiaomi-tokenplan", "opencode-go":
		default:
			transform = applyGenericChatSchemaFallback
		}
		adapted, e := (&Adapter{endpoint: endpoint}).prepareChat(options.Model, parsed, headers.Values("Accept"), transform)
		if e != nil {
			return nil, e
		}
		prepared.Prepared = adapted
	}
	if options.Target == protocol.Messages && (options.Provider == "opencode-go" || options.Provider == "xiaomi-tokenplan") {
		prepared.authHeader = "x-api-key"
	}
	return prepared, nil
}

func PrepareVolceConverted(ctx context.Context, model, source, target string, raw []byte, input *ParsedRequest, policy catalog.ModelPolicy, headers http.Header) (*VolceConverted, error) {
	var path string
	switch target {
	case catalog.ProtocolChat:
		path = "/chat/completions"
	case catalog.ProtocolResponses:
		path = "/responses"
	case catalog.ProtocolMessages:
		path = "/messages"
	default:
		return nil, ErrRequest
	}
	if input == nil || input.fields == nil || policy.TargetProtocol(source) != target || validateVolceSource(source, input.fields) != nil {
		return nil, ErrRequest
	}
	clientStreaming := input.stream != nil && *input.stream
	upstreamStreaming := clientStreaming
	var acceptJSON, acceptSSE bool
	for _, value := range headers.Values("Accept") {
		acceptJSON = acceptJSON || strings.Contains(value, "application/json")
		acceptSSE = acceptSSE || strings.Contains(value, "text/event-stream")
	}
	if input.stream == nil {
		upstreamStreaming = !acceptJSON || acceptSSE
		clientStreaming = acceptSSE
	}
	forwarded := make(map[string]string)
	// Used only for 9router's format detection, not forwarded to the upstream.
	for _, name := range []string{"user-agent", "x-client-name", "x-app", "anthropic-version", "anthropic-beta", "x-session-id", "session_id"} {
		if value := headers.Get(name); value != "" {
			forwarded[name] = value
		}
	}
	h, _ := json.Marshal(forwarded)
	converter, body, err := volcebridge.Prepare(ctx, source, target, model, raw, upstreamStreaming, policy.Thinking, policy.DropSummary, h)
	if err != nil || len(body) > maxRequest || !json.Valid(body) {
		return nil, ErrRequest
	}
	return &VolceConverted{
		Prepared: &Prepared{endpoint: VolceChatBaseURL + path, body: body, stream: upstreamStreaming,
			allowImplicitJSON: input.stream == nil && upstreamStreaming && !acceptSSE},
		converter: converter, source: source, target: target, clientStreaming: clientStreaming,
	}, nil
}

func (p *VolceConverted) NewRequest(ctx context.Context, key string) (*http.Request, error) {
	r, err := p.Prepared.NewRequest(ctx, key)
	if err == nil && p.target == catalog.ProtocolMessages {
		r.Header.Set("Anthropic-Version", "2023-06-01")
	}
	if err == nil && p.authHeader != "" {
		r.Header.Del("Authorization")
		r.Header.Set(p.authHeader, key)
	}
	if err == nil && p.session != "" {
		r.Header.Set("X-Opencode-Session", p.session)
	}
	return r, err
}

func (p *VolceConverted) DecodeMedia(ctx context.Context, resp *http.Response, emit func(string, []byte) error) (Observation, error) {
	if p.source == p.target && p.target == catalog.ProtocolChat {
		return p.Prepared.DecodeMedia(ctx, resp, emit)
	}
	if p.source == p.target && (p.clientStreaming || (resp != nil && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json"))) {
		native := *p.Prepared
		native.stream = p.clientStreaming
		return (&VolceNativeRequest{Prepared: &native, protocol: p.target}).DecodeMedia(ctx, resp, emit)
	}
	if resp == nil || resp.Body == nil {
		return Observation{}, ErrInvalidResponse
	}
	defer resp.Body.Close()
	o := Observation{HTTPStatus: resp.StatusCode}
	if resp.StatusCode != http.StatusOK {
		return o, ErrHTTPStatus
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	enc := resp.Header.Values("Content-Encoding")
	if err != nil || len(resp.Header.Values("Content-Type")) != 1 || resp.ContentLength > maxResponse ||
		(len(enc) != 0 && (len(enc) != 1 || !strings.EqualFold(enc[0], "identity"))) {
		return o, ErrInvalidResponse
	}
	if p.clientStreaming {
		if media != "text/event-stream" {
			return o, ErrInvalidResponse
		}
		err = p.decodeConvertedStream(ctx, resp.Body, emit, &o)
	} else {
		if media != "application/json" && media != "text/event-stream" {
			return o, ErrInvalidResponse
		}
		var source, data []byte
		source, err = io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
		if err != nil || len(source) > maxResponse || !utf8.Valid(source) {
			return o, ErrInvalidResponse
		}
		if media == "text/event-stream" && p.target == catalog.ProtocolResponses {
			source, err = normalizeResponsesAggregate(source)
			if err != nil {
				return o, err
			}
		}
		data, err = p.converter.JSON(ctx, source, media == "text/event-stream")
		if err == nil && (!json.Valid(data) || len(data) > maxResponse) {
			return o, ErrInvalidResponse
		}
		if err == nil && emit != nil {
			err = emit("application/json", data)
		}
		if err == nil {
			newUsageObserver(p.target).body(source, media == "text/event-stream", &o)
		}
	}
	o.Complete = err == nil
	return o, err
}

// The reference aggregator fills missing output indices in a dense array.
// Reject unbounded sparse indices and incomplete responses before running it.
func normalizeResponsesAggregate(source []byte) ([]byte, error) {
	r := bufio.NewReaderSize(bytes.NewReader(source), chatwire.MaxEvent)
	remaining := len(source)
	var normalized bytes.Buffer
	var id string
	for remaining > 0 {
		e, ok := chatwire.NextTypedEvent(r, &remaining)
		if !ok {
			return nil, ErrIncompleteSSE
		}
		if e.Error {
			return nil, ErrUpstreamError
		}
		if !e.HasData {
			continue
		}
		f, ok := requestFields(e.Data)
		kind, _ := textValue(f["type"])
		if !ok || !strings.HasPrefix(kind, "response.") || (e.Name != "" && e.Name != kind) {
			return nil, ErrInvalidResponse
		}
		if raw := f["output_index"]; raw != nil {
			var index *int
			if json.Unmarshal(raw, &index) != nil || index == nil || *index < 0 || *index >= 4096 {
				return nil, ErrInvalidResponse
			}
		}
		if kind == "response.failed" {
			return nil, ErrUpstreamError
		}
		if kind == "response.created" && id == "" {
			id = volceResponseID(f["response"], "in_progress", "queued")
		} else if id == "" || kind == "response.created" {
			return nil, ErrInvalidResponse
		}
		if id == "" {
			return nil, ErrInvalidResponse
		}
		normalized.WriteString("event: " + kind + "\ndata: ")
		if json.Compact(&normalized, e.Data) != nil {
			return nil, ErrInvalidResponse
		}
		normalized.WriteString("\n\n")
		if kind == "response.completed" || kind == "response.incomplete" {
			if id != volceResponseID(f["response"], strings.TrimPrefix(kind, "response.")) {
				return nil, ErrInvalidResponse
			}
			return normalized.Bytes(), nil
		}
	}
	return nil, ErrIncompleteSSE
}

func (p *VolceConverted) decodeConvertedStream(ctx context.Context, source io.Reader, emit func(string, []byte) error, observation *Observation) error {
	r := bufio.NewReaderSize(source, chatwire.MaxEvent)
	remaining, output := maxResponse, maxResponse
	started := false
	responseID := ""
	observer := newUsageObserver(p.target)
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
		var terminal bool
		kind := ""
		if bytes.Equal(e.Data, []byte("[DONE]")) {
			if p.target != catalog.ProtocolChat || !started {
				return ErrIncompleteSSE
			}
			terminal = true
		} else {
			f, valid := requestFields(e.Data)
			kind, _ = textValue(f["type"])
			if !valid || !utf8.Valid(e.Data) || (e.Name != "" && e.Name != kind) {
				return ErrInvalidResponse
			}
			if kind == "response.failed" || kind == "error" || (f["error"] != nil && !bytes.Equal(f["error"], []byte("null"))) {
				return ErrUpstreamError
			}
			terminal = p.target == catalog.ProtocolMessages && kind == "message_stop" ||
				p.target == catalog.ProtocolResponses && (kind == "response.completed" || kind == "response.incomplete")
			switch p.target {
			case catalog.ProtocolResponses:
				if (kind == "response.created") == started || !strings.HasPrefix(kind, "response.") {
					return ErrInvalidResponse
				}
				if kind == "response.created" {
					responseID = volceResponseID(f["response"], "queued", "in_progress")
					if responseID == "" {
						return ErrInvalidResponse
					}
				}
				if terminal && responseID != volceResponseID(f["response"], strings.TrimPrefix(kind, "response.")) {
					return ErrInvalidResponse
				}
			case catalog.ProtocolMessages:
				if kind == "ping" {
					continue
				}
				if (kind == "message_start") == started || kind == "" {
					return ErrInvalidResponse
				}
			case catalog.ProtocolChat:
				if f["choices"] == nil {
					return ErrInvalidResponse
				}
			}
			started = true
		}
		// 9router reads one data line. Canonicalize a legal multi-line SSE
		// event into one JSON line before handing it to the same converter.
		var frame bytes.Buffer
		if e.Name != "" {
			frame.WriteString("event: " + e.Name + "\n")
		}
		frame.WriteString("data: ")
		if terminal && p.target == catalog.ProtocolChat {
			frame.Write(e.Data)
		} else if err := json.Compact(&frame, e.Data); err != nil {
			return ErrInvalidResponse
		}
		frame.WriteString("\n\n")
		data, err := p.converter.Event(ctx, frame.Bytes(), terminal)
		if err != nil {
			return err
		}
		output -= len(data)
		if output < 0 {
			return ErrInvalidResponse
		}
		if len(data) > 0 && emit != nil {
			if err := emit("text/event-stream", data); err != nil {
				return err
			}
		}
		if terminal {
			observer.terminal(kind, e.Data, observation)
			return nil
		}
		observer.event(kind, e.Data)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrIncompleteSSE
}
