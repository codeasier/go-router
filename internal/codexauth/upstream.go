package codexauth

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/codexwire"
	"github.com/codeasier/go-router/internal/oauthconnection"
)

const (
	responsesURL   = "https://chatgpt.com/backend-api/codex/responses"
	tokenURL       = "https://auth.openai.com/oauth/token"
	clientID       = "app_EMoamEEZ73f0CkXaXp7hrann" // public Codex OAuth client
	oauthScope     = "openid profile email offline_access"
	clientVersion  = "0.167.1"
	originator     = "codex_cli_rs"
	refreshTimeout = 30 * time.Second
	errorLimit     = 64 << 10
	maxCooldown    = 30 * time.Minute
)

var ErrUpstream = errors.New("Codex upstream exchange unavailable")

var transport = newTransport()

func newTransport() *http.Transport {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Transport{
		DialContext:            (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		Protocols:              &protocols,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    15 * time.Second,
		ResponseHeaderTimeout:  5 * time.Minute,
		MaxResponseHeaderBytes: 64 << 10,
		DisableKeepAlives:      true,
		DisableCompression:     true,
	}
}

// The caller controls cancellation, but its context values (including
// httptrace callbacks) must not be allowed to inspect credentialed requests.
type transportContext struct{ context.Context }

func (transportContext) Value(any) any { return nil }

func post(ctx context.Context, endpoint string, payload []byte, contentType, accept string) (*http.Request, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(transportContext{ctx}, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, ErrUpstream
	}
	// One fresh HTTP/1.x connection and a non-rewindable, non-idempotent POST.
	// RoundTrip is used directly: no client redirect or cookie processing.
	req.GetBody = nil
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Encoding", "identity")
	return req, nil
}

func roundTrip(req *http.Request) (*http.Response, error) {
	resp, err := transport.RoundTrip(req)
	if err != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, ErrUpstream
	}
	return resp, nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
}

func tokenGrant(ctx context.Context, params url.Values) (tokenResponse, time.Time, error) {
	return exchangeGrant(ctx, []byte(params.Encode()), "application/x-www-form-urlencoded")
}

func exchangeGrant(ctx context.Context, body []byte, media string) (tokenResponse, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	req, err := post(ctx, tokenURL, body, media, "application/json")
	if err != nil {
		return tokenResponse{}, time.Time{}, err
	}
	started := time.Now()
	resp, err := roundTrip(req)
	if err != nil {
		return tokenResponse{}, time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !identityEncoded(resp) {
		return tokenResponse{}, time.Time{}, ErrUpstream
	}
	data := readBounded(resp.Body, fileLimit)
	defer clear(data)
	var tokens tokenResponse
	if json.Unmarshal(data, &tokens) != nil || tokens.TokenType != "" && !strings.EqualFold(tokens.TokenType, "bearer") ||
		tokens.ExpiresIn <= 0 || tokens.ExpiresIn > math.MaxInt64/int64(time.Second) {
		return tokenResponse{}, time.Time{}, ErrUpstream
	}
	expiry := started.Add(time.Duration(tokens.ExpiresIn) * time.Second)
	if !expiry.After(time.Now()) {
		return tokenResponse{}, time.Time{}, ErrUpstream
	}
	return tokens, expiry, nil
}

func (s *laneStore) exchange(ctx context.Context, key oauthconnection.Key, refresh oauthconnection.Secret) (oauthconnection.Credentials, error) {
	if s.key != key {
		return oauthconnection.Credentials{}, oauthconnection.ErrBinding
	}
	// Both lanes use the effective refreshCodexToken JSON path in the pin.
	body, err := json.Marshal(map[string]string{
		"grant_type": "refresh_token", "client_id": clientID, "refresh_token": refresh.Reveal(),
	})
	if err != nil {
		return oauthconnection.Credentials{}, ErrUpstream
	}
	tokens, expiry, err := exchangeGrant(ctx, body, "application/json")
	if err != nil {
		return oauthconnection.Credentials{}, err
	}
	if account := accountClaim(tokens.IDToken); account != "" && account != s.accountID {
		return oauthconnection.Credentials{}, ErrUpstream
	}
	access, err := oauthconnection.NewSecret(tokens.AccessToken)
	if err == nil && tokens.RefreshToken != "" {
		refresh, err = oauthconnection.NewSecret(tokens.RefreshToken)
	}
	if err != nil {
		return oauthconnection.Credentials{}, ErrUpstream
	}
	return oauthconnection.Credentials{Key: key, Access: access, Refresh: refresh, ExpiresAt: expiry}, nil
}

// Send is the adapter for codexflight.New. Use it behind the bridge's intent
// journal, not as a scheduler or retry hook. It never repeats a model POST.
// On success the caller owns the SSE or compact JSON body; ctx controls its lifetime.
func (l Lane) Send(ctx context.Context, key oauthconnection.Key, token oauthconnection.Secret, request codexwire.Request) (*http.Response, error) {
	if ctx == nil || l.store == nil || key != l.key || len(request.Body) == 0 || len(request.Body) > codexwire.MaxOutboundBody || !sessionOK(request.SessionID) {
		return nil, oauthconnection.ErrBinding
	}
	r, err := l.store.Load(ctx, key)
	if err != nil || r.Pending || token != r.Access || token.Reveal() == "" || !r.ExpiresAt.After(time.Now()) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, oauthconnection.ErrUnavailable
	}
	endpoint, media := responsesURL, "text/event-stream"
	if request.Compact {
		endpoint, media = responsesURL+"/compact", "application/json"
	}
	req, err := post(ctx, endpoint, request.Body, "application/json", media)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token.Reveal())
	req.Header.Set("ChatGPT-Account-ID", l.store.accountID)
	req.Header.Set("Originator", originator)
	req.Header.Set("User-Agent", originator+"/"+clientVersion)
	req.Header.Set("Version", clientVersion)
	req.Header.Set("Session_ID", request.SessionID)
	if request.Lite {
		req.Header.Set("X-OpenAI-Internal-Codex-Responses-Lite", "true")
	}
	resp, err := roundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			_ = l.store.invalidate(ctx, key, r)
		}
		return nil, classify(resp, time.Now())
	}
	if !identityEncoded(resp) || !mediaTypeOK(resp.Header, media) || resp.ContentLength > 32<<20 {
		_ = resp.Body.Close()
		return nil, ErrUpstream
	}
	// Never expose resp.Request (it carries the bearer) or arbitrary headers.
	return &http.Response{
		StatusCode: http.StatusOK, ContentLength: resp.ContentLength,
		Header: http.Header{"Content-Type": {media}}, Body: streamBody{resp.Body},
	}, nil
}

func sessionOK(s string) bool {
	if len(s) != 36 || !strings.HasPrefix(s, "ses_") {
		return false
	}
	var b [16]byte
	_, err := hex.Decode(b[:], []byte(s[4:]))
	return err == nil
}

type streamBody struct{ body io.ReadCloser }

func (s streamBody) Read(p []byte) (int, error) {
	n, err := s.body.Read(p)
	if err != nil && err != io.EOF {
		err = ErrUpstream
	}
	return n, err
}

func (s streamBody) Close() error {
	if s.body.Close() != nil {
		return ErrUpstream
	}
	return nil
}

func (streamBody) String() string   { return "[Codex Responses stream]" }
func (streamBody) GoString() string { return "[Codex Responses stream]" }

func identityEncoded(r *http.Response) bool {
	enc := r.Header.Values("Content-Encoding")
	return !r.Uncompressed && (len(enc) == 0 || len(enc) == 1 && strings.EqualFold(enc[0], "identity"))
}

func mediaTypeOK(h http.Header, want string) bool {
	values, present := h["Content-Type"]
	if !present {
		// Regular Responses can omit Content-Type; the bridge still validates SSE.
		return want == "text/event-stream"
	}
	if len(values) != 1 {
		return false
	}
	media, params, err := mime.ParseMediaType(values[0])
	return err == nil && media == want && (len(params) == 0 || len(params) == 1 && strings.EqualFold(params["charset"], "utf-8"))
}

func readBounded(r io.Reader, limit int64) []byte {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(b)) > limit {
		clear(b)
		return nil
	}
	return b
}

// UpstreamError carries only mapped, safe HTTP failure metadata. A nonzero
// RetryAt is an advisory cooldown for the selected lane and model, never a
// resend instruction.
type UpstreamError struct {
	StatusCode int
	Code       string
	RetryAt    time.Time
}

func (e *UpstreamError) Error() string {
	return "Codex Responses upstream HTTP " + strconv.Itoa(e.StatusCode)
}

func classify(r *http.Response, now time.Time) *UpstreamError {
	e := &UpstreamError{StatusCode: r.StatusCode, Code: "upstream_error"}
	switch r.StatusCode {
	case 400:
		e.Code = "bad_request"
		if identityEncoded(r) {
			b := readBounded(r.Body, errorLimit)
			lower := bytes.ToLower(b)
			if bytes.Contains(lower, []byte("model is not supported when using codex with a chatgpt account")) {
				e.RetryAt = now.Add(maxCooldown)
			}
			clear(b)
			clear(lower)
		}
	case 401:
		e.Code = "invalid_api_key"
	case 402:
		e.Code = "payment_required"
	case 403:
		e.Code = "insufficient_quota"
	case 404:
		e.Code = "model_not_found"
	case 406:
		e.Code = "model_not_supported"
	case 429:
		e.Code = "rate_limit_exceeded"
		e.RetryAt = resetTime(r, now)
	case 500:
		e.Code = "internal_server_error"
	case 502:
		e.Code = "bad_gateway"
	case 503:
		e.Code = "service_unavailable"
	case 504:
		e.Code = "gateway_timeout"
	}
	return e
}

func resetTime(r *http.Response, now time.Time) time.Time {
	if identityEncoded(r) {
		b := readBounded(r.Body, errorLimit)
		defer clear(b)
		var body struct {
			Error struct {
				Type     string          `json:"type"`
				ResetsAt json.RawMessage `json:"resets_at"`
				ResetsIn json.RawMessage `json:"resets_in_seconds"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &body) == nil && body.Error.Type == "usage_limit_reached" {
			epoch := float64(now.Unix()) + float64(now.Nanosecond())/float64(time.Second)
			if at := secondsFrom(now, number(body.Error.ResetsAt)-epoch); !at.IsZero() {
				return at
			}
			if at := secondsFrom(now, number(body.Error.ResetsIn)); !at.IsZero() {
				return at
			}
		}
	}
	values := r.Header.Values("Retry-After")
	if len(values) == 1 {
		if secs, err := strconv.ParseUint(values[0], 10, 64); err == nil {
			return secondsFrom(now, float64(secs))
		}
		if at, err := http.ParseTime(values[0]); err == nil && at.After(now) {
			return earlier(at, now.Add(maxCooldown))
		}
	}
	return time.Time{}
}

func number(raw json.RawMessage) float64 {
	var n float64
	if json.Unmarshal(raw, &n) != nil {
		return 0
	}
	return n
}

func secondsFrom(now time.Time, secs float64) time.Time {
	if secs <= 0 {
		return time.Time{}
	}
	return now.Add(time.Duration(min(secs, maxCooldown.Seconds()) * float64(time.Second)))
}
