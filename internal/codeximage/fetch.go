// Package codeximage inlines a remote Codex input image as a base64 data URL.
package codeximage

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	fetchTimeout   = 15 * time.Second
	maxImageBytes  = 10 << 20
	maxURLBytes    = 16 << 10
	maxHeaderBytes = 64 << 10
	sniffBytes     = 512
)

// Keep cancellation and deadlines, but do not inherit caller transport hooks.
type fetchContext struct{ context.Context }

func (fetchContext) Value(any) any { return nil }

// Fetch retrieves one public HTTP(S) image. On rejection, failure, or
// cancellation it returns ("", false), so the caller can keep the original URL.
// The caller owns input shape validation and the aggregate prefetch budget.
func Fetch(ctx context.Context, url string) (dataURL string, ok bool) {
	u, port := parseImageURL(url)
	if u == nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(fetchContext{ctx}, fetchTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return "", false
	}
	ip, ok := resolvePublicIP(ctx, u.Hostname())
	if !ok {
		return "", false
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("Accept-Encoding", "identity")

	// Dial only the vetted numeric address, retaining the original HTTP Host
	// and TLS verification name. Use the fetch context because Transport may
	// detach its dial context from the request's cancellation.
	pinned := net.JoinHostPort(ip.String(), port)
	dialer := &net.Dialer{}
	tlsDialer := &tls.Dialer{
		NetDialer: dialer,
		Config:    &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12},
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	transport := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", pinned)
		},
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return tlsDialer.DialContext(ctx, "tcp", pinned)
		},
		Protocols:              &protocols,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: maxHeaderBytes,
	}
	defer transport.CloseIdleConnections()
	// A fresh transport has no proxy; RoundTrip does not follow redirects or
	// apply a cookie jar. The new request carries no caller headers.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxImageBytes {
		return "", false
	}
	if enc := resp.Header.Values("Content-Encoding"); len(enc) != 0 &&
		(len(enc) != 1 || !strings.EqualFold(strings.TrimSpace(enc[0]), "identity")) {
		return "", false
	}

	var declared string
	if types := resp.Header.Values("Content-Type"); len(types) != 0 {
		if len(types) != 1 {
			return "", false
		}
		declared, _, err = mime.ParseMediaType(types[0])
		if err != nil || (declared != "application/octet-stream" && !isImageMIME(declared)) {
			return "", false
		}
	}

	body := bufio.NewReaderSize(resp.Body, sniffBytes)
	peek, err := body.Peek(sniffBytes)
	if err != nil && err != io.EOF {
		return "", false
	}
	sniffed := http.DetectContentType(peek)
	if !isImageMIME(sniffed) || (declared != "" && declared != "application/octet-stream" && declared != sniffed) {
		return "", false
	}

	var out strings.Builder
	out.WriteString("data:")
	out.WriteString(sniffed)
	out.WriteString(";base64,")
	encoder := base64.NewEncoder(base64.StdEncoding, &out)
	n, err := io.Copy(encoder, io.LimitReader(body, maxImageBytes+1))
	if err != nil || n > maxImageBytes {
		return "", false
	}
	if err := encoder.Close(); err != nil || ctx.Err() != nil {
		return "", false
	}
	return out.String(), true
}

func parseImageURL(raw string) (*url.URL, string) {
	if len(raw) > maxURLBytes {
		return nil, ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" {
		return nil, ""
	}
	var port string
	switch u.Scheme {
	case "http":
		port = "80"
	case "https":
		port = "443"
	default:
		return nil, ""
	}
	// Require a well-formed authority and only the scheme's standard port.
	host := u.Hostname()
	authority := host
	if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	if explicit := u.Port(); explicit != "" {
		if explicit != port {
			return nil, ""
		}
		authority = net.JoinHostPort(host, port)
	}
	if u.Host != authority {
		return nil, ""
	}
	return u, port
}

func isImageMIME(mediaType string) bool {
	switch mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp":
		return true
	default:
		return false
	}
}
