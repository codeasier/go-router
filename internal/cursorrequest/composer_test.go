package cursorrequest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type composerFixtureStream struct {
	io.ReadCloser
	closes int
}

func (r *composerFixtureStream) Close() error {
	r.closes++
	return r.ReadCloser.Close()
}

// Pin the intentionally stricter Go boundary against synthetic frames run
// through the reference AgentService consumer. No vendor or credential is used.
func TestComposerResponseDifferentialTLS(t *testing.T) {
	raw, e := os.ReadFile("testdata/composer.json")
	if e != nil {
		t.Fatal(e)
	}
	var rows []struct {
		Name   string
		Frames []string
		Go     struct {
			Text string
			Done bool
		}
	}
	if e = json.Unmarshal(raw, &rows); e != nil || len(rows) != 8 {
		t.Fatal("invalid Composer fixture")
	}
	routes := make(map[string]bool)
	for _, tc := range rows {
		if tc.Name == "" || routes[tc.Name] || len(tc.Frames) == 0 {
			t.Fatal("missing or duplicate Composer fixture")
		}
		routes[tc.Name] = true
		t.Run(tc.Name, func(t *testing.T) {
			var frames [][]byte
			for _, frame := range tc.Frames {
				frames = append(frames, fixture(t, frame))
			}
			var posts atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if posts.Add(1) != 1 || r.ProtoMajor != 2 || r.Method != http.MethodPost ||
					r.URL.RequestURI() != "/composer-fixture" || r.Header.Get("Authorization") != "" ||
					r.Header.Get("Cookie") != "" {
					t.Error("unexpected relay or second dispatch")
					return
				}
				if b, e := io.ReadAll(r.Body); e != nil || len(b) <= 5 {
					t.Error("missing local Run body", e)
					return
				}
				w.WriteHeader(http.StatusOK)
				for _, piece := range frames {
					// A closed error-path client can cancel the peer mid-write.
					if _, e := w.Write(piece); e != nil {
						return
					}
					w.(http.Flusher).Flush()
				}
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			c := srv.Client()
			c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			selection := Selection{"cursor", "cursor", "composer-2.5"}
			body := []byte(strings.Replace(good, "picked-model", selection.Model, 1))
			var stream *composerFixtureStream
			var opens int
			var text strings.Builder
			e := RunText(ctx, selection, body, func(ctx context.Context, frame []byte) (io.ReadCloser, error) {
				opens++
				req, e := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/composer-fixture", bytes.NewReader(frame))
				if e != nil {
					return nil, e
				}
				got, e := c.Do(req)
				if e != nil {
					return nil, e
				}
				if got.StatusCode != http.StatusOK {
					got.Body.Close()
					return nil, ErrSession
				}
				stream = &composerFixtureStream{ReadCloser: got.Body}
				return stream, nil
			}, func(s string) error {
				text.WriteString(s)
				return nil
			})
			if (tc.Go.Done && e != nil) || (!tc.Go.Done && e != ErrReply) || text.String() != tc.Go.Text ||
				opens != 1 || posts.Load() != 1 || stream == nil || stream.closes != 1 {
				t.Fatalf("text match=%t, expected done=%t, error=%v, opens=%d, posts=%d",
					text.String() == tc.Go.Text, tc.Go.Done, e, opens, posts.Load())
			}
		})
	}
}
