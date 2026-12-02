package codexauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/codeasier/go-router/internal/oauthconnection"
)

const (
	authorizeURL = "https://auth.openai.com/oauth/authorize"
	callbackHost = "localhost:1455"
	callbackPath = "/auth/callback"
	redirectURI  = "http://" + callbackHost + callbackPath
)

var (
	ErrLogin       = errors.New("Codex browser login failed")
	ErrLoginDenied = errors.New("Codex browser authorization was denied")
)

// Login performs one explicit browser authorization in the operator's local
// session. showURL is called once with the authorization URL and must return
// promptly after showing or opening it. The callback and token exchange are
// bounded by ctx and an overall five-minute timeout. Login creates only a
// missing lane in the existing private directory; it never replaces a file.
func Login(ctx context.Context, directory string, lane LaneID, showURL func(string) error) error {
	if ctx == nil || showURL == nil || (lane != Primary && lane != Backup) {
		return ErrConfiguration
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	name := string(lane) + ".json"
	identity, err := loginDestination(ctx, directory, name)
	if err != nil {
		return err
	}
	var randomness [64]byte
	if _, err := rand.Read(randomness[:]); err != nil {
		return ErrLogin
	}
	state := base64.RawURLEncoding.EncodeToString(randomness[:32])
	verifier := base64.RawURLEncoding.EncodeToString(randomness[32:])
	clear(randomness[:])
	challenge := sha256.Sum256([]byte(verifier))
	params := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
		"scope": {oauthScope}, "state": {state}, "code_challenge_method": {"S256"},
		"code_challenge":             {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"id_token_add_organizations": {"true"}, "codex_cli_simplified_flow": {"true"},
		"originator": {originator},
	}
	code, err := receiveCode(ctx, state, authorizeURL+"?"+strings.ReplaceAll(params.Encode(), "+", "%20"), showURL)
	if err != nil {
		return err
	}
	tokens, expiry, err := tokenGrant(ctx, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
		"code": {code}, "code_verifier": {verifier},
	})
	if err != nil {
		return err
	}
	accountID := accountClaim(tokens.IDToken)
	if accountID == "" {
		return ErrLogin
	}
	now := time.Now().UTC()
	expiry = expiry.UTC()
	r := diskRecord{
		AccountID: accountID, AccessToken: tokens.AccessToken, RefreshToken: tokens.RefreshToken,
		ExpiresAt: &expiry, LastRefresh: &now, Revision: 1,
	}
	if _, err := r.credentials(oauthconnection.Key{}); err != nil || r.AccessToken == "" {
		return ErrLogin
	}
	return createLane(ctx, directory, identity, lane, name, r)
}

func loginDestination(ctx context.Context, directory, name string) (os.FileInfo, error) {
	dir, err := openDirectory(ctx, directory, nil)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if _, err := dir.root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return nil, ErrLaneExists
		}
		return nil, ErrConfiguration
	}
	st, err := dir.Stat()
	if err != nil {
		return nil, ErrConfiguration
	}
	return st, nil
}

func createLane(ctx context.Context, directory string, identity os.FileInfo, lane LaneID, name string, r diskRecord) error {
	dir, err := openDirectory(ctx, directory, identity)
	if err != nil {
		return err
	}
	defer dir.Close()
	peer := Primary
	if lane == Primary {
		peer = Backup
	}
	other, err := readRecord(dir, string(peer)+".json")
	if err != nil && !errors.Is(err, os.ErrNotExist) || other.RefreshToken == r.RefreshToken {
		return ErrConfiguration
	}
	return writePrivate(ctx, dir, name, r, true)
}

type callbackResult struct {
	code string
	err  error
}

func receiveCode(ctx context.Context, state, authURL string, showURL func(string) error) (string, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp4", "127.0.0.1:1455")
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", ErrLogin
	}
	result := make(chan callbackResult, 1)
	server := &http.Server{
		Handler: callbackHandler(state, result), ErrorLog: log.New(io.Discard, "", 0),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8 << 10,
	}
	server.SetKeepAlivesEnabled(false)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = server.Serve(ln)
	}()
	closeListener := func() {
		_ = server.Close()
		_ = ln.Close()
	}
	stopOnCancel := context.AfterFunc(ctx, closeListener)
	defer func() {
		stopOnCancel()
		closeListener()
		<-stopped
	}()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if showURL(authURL) != nil {
		return "", ErrLogin
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-stopped:
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", ErrLogin
	case received := <-result:
		return received.code, received.err
	}
}

func callbackHandler(state string, result chan<- callbackResult) http.HandlerFunc {
	var used atomic.Bool
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method != http.MethodGet || r.Host != callbackHost || r.URL.EscapedPath() != callbackPath {
			http.Error(w, "Invalid callback.", http.StatusBadRequest)
			return
		}
		params, err := url.ParseQuery(r.URL.RawQuery)
		states, codes, failures := params["state"], params["code"], params["error"]
		if err != nil || len(states) != 1 || subtle.ConstantTimeCompare([]byte(states[0]), []byte(state)) != 1 {
			http.Error(w, "Invalid callback.", http.StatusBadRequest)
			return
		}
		var received callbackResult
		switch {
		case len(codes) == 1 && len(codes[0]) > 0 && len(codes[0]) <= 4096 && len(failures) == 0:
			received.code = codes[0]
		case len(failures) == 1 && failures[0] != "" && len(codes) == 0:
			received.err = ErrLoginDenied
		default:
			http.Error(w, "Invalid callback.", http.StatusBadRequest)
			return
		}
		if !used.CompareAndSwap(false, true) {
			http.Error(w, "Callback already received.", http.StatusConflict)
			return
		}
		const message = "Authorization callback received. Return to the operator terminal.\n"
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(message)))
		_, _ = io.WriteString(w, message)
		_ = http.NewResponseController(w).Flush()
		result <- received
	}
}

// Only use this metadata from the direct HTTPS token-exchange response. The
// claim selects the issuer's account header; it is not local identity proof.
func accountClaim(idToken string) string {
	parts := strings.SplitN(idToken, ".", 4)
	if len(parts) != 3 {
		return ""
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	defer clear(data)
	var claims struct {
		AccountID string `json:"account_id"`
		Auth      struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(data, &claims) != nil {
		return ""
	}
	account := claims.Auth.AccountID
	if account == "" {
		account = claims.AccountID
	}
	if !accountIDOK(account) {
		return ""
	}
	return account
}
