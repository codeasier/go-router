package singlepilot

import (
	"context"
	"github.com/codeasier/go-router/internal/openaichat"
	"github.com/codeasier/go-router/internal/protocol"
	"net/http"
)

func (c Connection) prepareProtocol(ctx context.Context, model, source string, raw []byte, input *openaichat.ParsedRequest, headers http.Header, resolver *openaichat.OpenCodeGoSessionResolver) (preparedChat, string, error) {
	target := protocol.Target(c.id, model, source, "")
	endpoint := c.baseURL + "/chat/completions"
	session := ""
	path := "/" + target
	if target == protocol.Chat {
		path = "/chat/completions"
	}
	switch c.id {
	case "volceapi":
		endpoint = openaichat.VolceChatBaseURL + path
	case "xai":
		endpoint = "https://api.x.ai/v1" + path
	case xiaomiProviderID:
		endpoint = openaichat.XiaomiTokenPlanChatBaseURL(c.region) + path
	case "opencode-go":
		base := "https://opencode.ai/inference/go/openai/v1"
		if target == protocol.Messages {
			base = "https://opencode.ai/inference/go/anthropic/v1"
		}
		endpoint = base + path
		s, err := resolver.Resolve(c.openCodeConnection, headers, input)
		if err != nil {
			return nil, target, err
		}
		session, err = s.HeaderValue()
		if err != nil {
			return nil, target, err
		}
	}
	p, err := openaichat.PrepareProviderConverted(ctx, protocol.Options{Provider: c.id, Model: model, Source: source, Target: target}, endpoint, raw, input, headers, session)
	return p, target, err
}
