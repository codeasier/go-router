package openaichat

// XiaomiTokenPlanChatBaseURL resolves operator connection regions against the
// fixed registry in 9router 39a793a. A missing or unknown region falls back
// to sgp in that registry; no input string is interpolated into a URL.
func XiaomiTokenPlanChatBaseURL(region string) string {
	switch region {
	case "cn":
		return "https://token-plan-cn.xiaomimimo.com/v1"
	case "ams":
		return "https://token-plan-ams.xiaomimimo.com/v1"
	default:
		return "https://token-plan-sgp.xiaomimimo.com/v1"
	}
}

// PrepareXiaomiParsed limits configuration to registered native Chat models.
func PrepareXiaomiParsed(region, model string, input *ParsedRequest, accept []string) (*Prepared, error) {
	if model != "mimo-v2.6-pro" && model != "mimo-v2.6-flash" {
		return nil, ErrRequest
	}
	return prepareNativeChat(XiaomiTokenPlanChatBaseURL(region), model, input, accept)
}
func PrepareXiaomiTokenPlanChat(region, model string, source []byte, accept string) (*Prepared, error) {
	p, err := parseRequest(source)
	if err != nil {
		return nil, err
	}
	return PrepareXiaomiParsed(region, model, p, []string{accept})
}
