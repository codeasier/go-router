package singlepilot

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

func golden(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func serveRoute(t *testing.T, body, upstream, media string) (*httptest.ResponseRecorder, int) {
	t.Helper()
	calls := 0
	h, err := routes("custom", []string{"a"}, "https://provider.invalid/v1/", "fixture",
		journalFunc(func(attemptlog.Intent) error { return nil }),
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {media}},
				Body:       io.NopCloser(strings.NewReader(upstream)),
			}, nil
		}), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w, calls
}

func TestChatRouteGoldenIsByteIdenticalToTheUpstream(t *testing.T) {
	for _, tc := range []struct {
		name, request, fixture, media string
		terminate                     bool
	}{
		{"non-streaming", `{"model":"custom/a"}`, "route-completion.json", "application/json", false},
		{"streaming", `{"model":"custom/a","stream":true}`, "route-completion.sse", "text/event-stream", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := golden(t, tc.fixture)
			if tc.terminate {
				// The fixture stores the frames without the final blank line,
				// which the repository whitespace check refuses at EOF. An SSE
				// frame is only complete with its terminator, so it is added here.
				want = append(want, '\n')
			}
			w, calls := serveRoute(t, tc.request, string(want), tc.media)
			if w.Code != http.StatusOK || calls != 1 || w.Header().Get("Content-Type") != tc.media {
				t.Fatalf("status %d calls %d media %q", w.Code, calls, w.Header().Get("Content-Type"))
			}
			if !bytes.Equal(w.Body.Bytes(), want) {
				t.Fatalf("client body is not byte-identical to the upstream body:\n got %q\nwant %q", w.Body.Bytes(), want)
			}
		})
	}
}

func TestChatRouteDoesNotRelayUpstreamComments(t *testing.T) {
	upstream := ": leading comment\n\n" + streamChunk + "data: [DONE]\n\n: trailing comment\n\n"
	w, calls := serveRoute(t, `{"model":"custom/a","stream":true}`, upstream, "text/event-stream")
	want := streamChunk + "data: [DONE]\n\n"
	if w.Code != http.StatusOK || calls != 1 || w.Body.String() != want {
		t.Fatalf("status %d calls %d body %q, want %q", w.Code, calls, w.Body.String(), want)
	}
}

func TestChatRoutePreservesImageInputsAndUnknownFields(t *testing.T) {
	const dataURL = "data:image/png;base64,iVBORw0KGgo="
	request := `{"model":"custom/a","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"describe"},` +
		`{"type":"image_url","image_url":{"url":"` + dataURL + `","detail":"high"}},` +
		`{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}],"vendor_hint":{"trace":7}}`
	var outbound []byte
	h, err := routes("custom", []string{"a"}, "https://provider.invalid/v1/", "fixture",
		journalFunc(func(attemptlog.Intent) error { return nil }),
		roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var err error
			if outbound, err = io.ReadAll(r.Body); err != nil {
				t.Fatal(err)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(golden(t, "route-completion.json")))),
			}, nil
		}), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(request))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
	if !bytes.Contains(outbound, []byte(dataURL)) {
		t.Fatalf("image data URL was rewritten or dropped: %q", outbound)
	}
	var sent struct {
		Model    string `json:"model"`
		Messages []struct {
			Content []struct {
				Type       string          `json:"type"`
				ImageURL   json.RawMessage `json:"image_url"`
				InputAudio json.RawMessage `json:"input_audio"`
			} `json:"content"`
		} `json:"messages"`
		VendorHint struct {
			Trace int `json:"trace"`
		} `json:"vendor_hint"`
	}
	if err := json.Unmarshal(outbound, &sent); err != nil {
		t.Fatalf("unreadable outbound body %q: %v", outbound, err)
	}
	if sent.Model != "a" || sent.VendorHint.Trace != 7 || len(sent.Messages) != 1 || len(sent.Messages[0].Content) != 3 {
		t.Fatalf("outbound body lost structure: %s", outbound)
	}
	parts := sent.Messages[0].Content
	if parts[1].Type != "image_url" || !bytes.Contains(parts[1].ImageURL, []byte(`"detail":"high"`)) {
		t.Fatalf("image part changed: %s", parts[1].ImageURL)
	}
	if parts[2].Type != "input_audio" || !bytes.Contains(parts[2].InputAudio, []byte(`"format":"wav"`)) {
		t.Fatalf("audio part changed: %s", parts[2].InputAudio)
	}
}
