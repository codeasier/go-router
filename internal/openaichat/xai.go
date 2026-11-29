package openaichat

// XAIChatBaseURL is the API-key provider in 9router 39a793a, not xAI OAuth.
const XAIChatBaseURL = "https://api.x.ai/v1"

// Native default-executor Chat preserves structured output. The shared Chat
// front end still normalizes roles, tool correlation and stream negotiation.
func prepareNativeChat(endpoint, model string, input *ParsedRequest, accept []string) (*Prepared, error) {
	a := Adapter{endpoint: endpoint + "/chat/completions"}
	p, err := a.prepareChat(model, input, accept, completeNativeChatFilter)
	if err == nil {
		// In the pinned native same-format path translateRequest mutates
		// chatCore's shared body (including its selected upstream model).
		// The finish-chunk estimator sees that body, not the raw ingress.
		var body any
		decodeNative(p.body, &body) // already marshaled and bounded by prepareChat
		p.nativePromptEstimate = (jsonUnits(body) + 3) / 4
	}
	return p, err
}
func PrepareXAIParsed(model string, input *ParsedRequest, accept []string) (*Prepared, error) {
	return prepareNativeChat(XAIChatBaseURL, model, input, accept)
}
func PrepareXAIChat(model string, source []byte, accept string) (*Prepared, error) {
	p, err := parseRequest(source)
	if err != nil {
		return nil, err
	}
	return PrepareXAIParsed(model, p, []string{accept})
}
