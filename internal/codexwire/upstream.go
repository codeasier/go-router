package codexwire

import (
	"encoding/json"
	"net/http"
	"strings"
)

// ClientFormat selects the downstream API independently of the upstream transport.
type ClientFormat string

const (
	FormatResponses ClientFormat = "responses"
	FormatChat      ClientFormat = "chat/completions"
)

// UpstreamOptions contains ingress metadata and trusted router policy. The
// zero Format is Responses. Headers are read only for conversation hints.
type UpstreamOptions struct {
	Format        ClientFormat
	Headers       http.Header
	WorkspaceID   string // optional, from the already-selected account
	Compact       bool   // from the Responses route, never from the JSON body
	AutoWebSearch bool   // router policy, never from the JSON body

	// Model.Lite describes the selected alias. The resolved base model can
	// still be Lite for effort normalization when the alias opts out of Lite.
	BaseModelLite   bool
	ReasoningLevels []string                    // nil uses Model's SupportsMax/SupportsUltra flags
	EffortOverride  string                      // optional effort resolved by the router from route policy or model suffix
	LegacyEffort    string                      // legacy dash suffix, below explicit body reasoning
	FetchImage      func(string) (string, bool) // optional bounded prefetch; false keeps the original URL
}

// UpstreamRequest is the static envelope for one selected account and model.
// Request.Body is the upstream JSON; Compact selects the compact subroute.
// Request.Lite and Request.SessionID are transport metadata, not credentials.
type UpstreamRequest struct {
	Request
	Format ClientFormat
}

type upstreamPolicy struct {
	sessionID           string
	autoWebSearch       bool
	baseModelLite       bool
	reasoningLevels     []string
	legacyEffort        string
	allowImageExpansion bool
}

// PrepareUpstream accepts the original request JSON, before any typed ingress
// re-encoding. model is the trusted catalog mapping (not the JSON model).
// No networking, credential handling, or account selection occurs here.
func PrepareUpstream(raw []byte, scope Scope, model Model, opts UpstreamOptions) (UpstreamRequest, error) {
	if opts.Format == "" {
		opts.Format = FormatResponses
	}
	if opts.Format != FormatResponses && (opts.Format != FormatChat || opts.Compact) {
		return UpstreamRequest{}, ErrShape
	}
	b, err := parseObject(raw)
	if err != nil {
		return UpstreamRequest{}, err
	}
	sid, err := upstreamSession(b, scope, opts)
	if err != nil {
		return UpstreamRequest{}, err
	}
	// Honor the Chat translator's Responses-shaped compatibility path. The
	// caller still needs to know which downstream response format to emit.
	if opts.Format == FormatChat && !truthy(b["input"]) {
		b, err = translateChat(b, raw)
		if err != nil {
			return UpstreamRequest{}, err
		}
	}
	if opts.EffortOverride != "" {
		r := object(b["reasoning"])
		if opts.Format == FormatChat {
			r = obj{"summary": "auto"}
		} else if r == nil {
			r = obj{}
		}
		r["effort"] = opts.EffortOverride
		b["reasoning"] = r
	}
	fetched := make(map[string]string)
	remaining := MaxOutboundBody - (2 * maxBody)
	attempted := 0
	for _, item := range arr(b["input"]) {
		content := arr(object(item)["content"])
		for i, part := range content {
			if text(object(part)["type"]) == "image_url" {
				if image := responsesImage(object(part)); text(image["image_url"]) != "" {
					url := text(image["image_url"])
					if opts.FetchImage != nil && !strings.HasPrefix(url, "data:") {
						data, cached := fetched[url]
						if !cached && attempted < 4 {
							attempted++
							if inline, ok := opts.FetchImage(url); ok && len(inline) <= remaining && strings.HasPrefix(inline, "data:image/") {
								data = inline
							}
							fetched[url] = data
						}
						if data != "" && len(data) <= remaining {
							image["image_url"] = data
							remaining -= len(data)
						}
					}
					content[i] = image
				}
			}
		}
	}
	p, err := prepare(b, scope, model, &upstreamPolicy{
		sessionID: sid, autoWebSearch: opts.AutoWebSearch,
		baseModelLite: opts.BaseModelLite, reasoningLevels: opts.ReasoningLevels, legacyEffort: opts.LegacyEffort,
		allowImageExpansion: remaining < MaxOutboundBody-(2*maxBody),
	})
	if err != nil {
		return UpstreamRequest{}, err
	}
	p.Compact = opts.Compact
	if p.Compact {
		p.ClientStreams = false
	}
	return UpstreamRequest{Request: p, Format: opts.Format}, nil
}

func responsesImage(part obj) obj {
	image := obj{"type": "input_image", "detail": "auto"}
	if url, ok := part["image_url"].(string); ok {
		image["image_url"] = url
	} else if spec := object(part["image_url"]); spec != nil {
		if url, exists := spec["url"]; exists {
			image["image_url"] = url
		}
		if truthy(spec["detail"]) {
			image["detail"] = spec["detail"]
		}
	}
	return image
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		n, _ := x.Float64()
		return n != 0
	default:
		return true
	}
}

// cutUTF16 bounds JS-style identifiers without cutting a UTF-8 sequence.
func cutUTF16(s string, limit int) string {
	for i, r := range s {
		limit--
		if r > 0xffff {
			limit--
		}
		if limit < 0 {
			return s[:i]
		}
	}
	return s
}

func firstString(values ...any) string {
	for _, v := range values {
		if s := text(v); s != "" {
			return s
		}
	}
	return ""
}

func joinText(parts []any, fields ...string) string {
	var out []string
	for _, part := range parts {
		o := object(part)
		for _, f := range fields {
			if s, ok := o[f].(string); ok {
				if s != "" {
					out = append(out, s)
				}
				break
			}
		}
	}
	return strings.Join(out, "\n")
}
