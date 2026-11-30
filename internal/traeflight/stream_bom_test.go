package traeflight

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/oauthconnection"
	enterprise "github.com/codeasier/go-router/internal/traeenterprisewire"
)

func TestTraeInitialUTF8BOMThroughBoundTLS(t *testing.T) {
	var rows []struct {
		Name, Lane, Wire, Channel, Endpoint string
		Req, Envelope                       json.RawMessage
		Status                              int
		Expected                            []json.RawMessage
	}
	src, err := os.ReadFile("testdata/stream-bom.json")
	if err != nil || json.Unmarshal(src, &rows) != nil || len(rows) != 16 {
		t.Fatal("missing pinned stream-boundary oracle", err)
	}
	for _, v := range rows {
		var input struct{ Stream bool }
		if json.Unmarshal(v.Req, &input) != nil {
			t.Fatal("invalid oracle request")
		}
		mode := "json"
		if input.Stream {
			mode = "sse"
		}
		t.Run(v.Lane+"/"+mode+"/"+v.Name, func(t *testing.T) {
			o := owner(v.Lane)
			secret := token(t, o)
			j, _ := journal(t)
			u, err := url.Parse(v.Endpoint)
			if err != nil {
				t.Fatal(err)
			}
			pub, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			cert := &x509.Certificate{
				SerialNumber: big.NewInt(1), DNSNames: []string{u.Host},
				NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
				KeyUsage:    x509.KeyUsageDigitalSignature,
				ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			}
			der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
			if err != nil {
				t.Fatal(err)
			}
			leaf, err := x509.ParseCertificate(der)
			if err != nil {
				t.Fatal(err)
			}
			roots := x509.NewCertPool()
			roots.AddCert(leaf)
			var sends, tlsCalls atomic.Int32
			peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tlsCalls.Add(1)
				if r.TLS == nil || r.TLS.ServerName != u.Host || r.Host != u.Host ||
					r.Method != "POST" || r.URL.RequestURI() != u.RequestURI() ||
					r.Header.Get("Authorization") != "Bearer "+secret.Reveal() || r.Header.Get("X-Host") != "" {
					t.Error("route/identity changed on local TLS hop")
				}
				var body, want map[string]any
				if json.NewDecoder(r.Body).Decode(&body) != nil || json.Unmarshal(v.Envelope, &want) != nil {
					t.Error("invalid wire body")
				}
				if _, required := want["session_id"]; required {
					session, _ := body["session_id"].(string)
					if len(session) != 36 || session[14] != '4' {
						t.Error("missing enterprise session")
					}
					body["session_id"] = "uuidv4"
				}
				if !reflect.DeepEqual(body, want) {
					t.Error("wire body did not match bound catalog/source")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, v.Wire)
			}))
			peer.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
			peer.StartTLS()
			defer peer.Close()
			transport := &http.Transport{
				TLSClientConfig:   &tls.Config{RootCAs: roots},
				DisableKeepAlives: true,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if addr != u.Host+":443" || network != "tcp" {
						return nil, errors.New("not a fixture authority")
					}
					return (&net.Dialer{}).DialContext(ctx, "tcp4", peer.Listener.Addr().String())
				},
			}
			defer transport.CloseIdleConnections()
			h := handler(t, o, j, func(ctx context.Context, out Outbound, tok oauthconnection.Secret) (*http.Response, error) {
				sends.Add(1)
				attempt, present, err := j.Lookup(out.AttemptID)
				if err != nil || !present || attempt.Intent.Model != "m1" || attempt.Intent.Provider != o.Provider ||
					attempt.Intent.Operation != "chat" || attempt.Intent.BodyDigest != sha256.Sum256(out.Body) ||
					out.URL != v.Endpoint || out.Owner != o || tok != secret {
					return nil, errors.New("fixture observed unbound dispatch")
				}
				req, err := http.NewRequestWithContext(ctx, "POST", out.URL, bytes.NewReader(out.Body))
				if err != nil {
					return nil, err
				}
				req.Header.Set("Authorization", "Bearer "+tok.Reveal())
				req.GetBody = nil
				return transport.RoundTrip(req)
			})
			h, err = h.WithCatalog(time.Now(), []CatalogPage{{Owner: o, Channel: v.Channel, Rows: []enterprise.Row{{ID: "pinned-config", Name: "m1"}}}})
			if err != nil {
				t.Fatal(err)
			}
			front := httptest.NewServer(h)
			defer front.Close()
			code, b, headers := post(t, front.URL, string(v.Req))
			if sends.Load() != 1 || tlsCalls.Load() != 1 || strings.Contains(b, secret.Reveal()) ||
				strings.Contains(b, "fixture-private-error") || code != v.Status {
				t.Fatalf("wrong result: status %d, want %d, sends=%d, TLS peers=%d", code, v.Status, sends.Load(), tlsCalls.Load())
			}
			if code != 200 {
				if strings.Contains(b, "[DONE]") || len(v.Expected) != 0 {
					t.Fatal("upstream failure became a successful terminal")
				}
				return
			}
			frames := []string{b}
			if input.Stream {
				if headers.Get("Content-Type") != "text/event-stream" || !strings.HasSuffix(b, "data: [DONE]\n\n") {
					t.Fatal("missing native SSE terminal")
				}
				frames = nil
				for _, line := range strings.Split(b, "\n") {
					if data, ok := strings.CutPrefix(line, "data: {"); ok {
						frames = append(frames, "{"+data)
					}
				}
			}
			if len(frames) != len(v.Expected) {
				t.Fatalf("got %d frames, want %d", len(frames), len(v.Expected))
			}
			for i, f := range frames {
				var got, want map[string]any
				if json.Unmarshal([]byte(f), &got) != nil || json.Unmarshal(v.Expected[i], &want) != nil {
					t.Fatal("invalid completion")
				}
				delete(got, "created")
				delete(got, "id")
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("projected frame %d = %v, pinned source = %v", i, got, want)
				}
			}
		})
	}
}
