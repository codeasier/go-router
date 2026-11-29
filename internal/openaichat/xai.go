package openaichat

// XAIChatBaseURL is the API-key provider in 9router 39a793a, not xAI OAuth.
const XAIChatBaseURL = "https://api.x.ai/v1"

// Native default-executor Chat preserves structured output. The shared Chat
// front end still normalizes roles, tool correlation and stream negotiation.
func prepareNativeChat(endpoint, model string, input *ParsedRequest, accept []string) (*Prepared, error) {
	a := Adapter{endpoint: endpoint + "/chat/completions"}
	return a.prepareChat(model, input, accept, completeNativeChatFilter)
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
