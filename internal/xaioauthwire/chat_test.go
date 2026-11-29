package xaioauthwire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/openaichat"
)

func fixtureScope() Scope { return Scope{"xai", "oauth", "fixture-account", "fixture-connection"} }

func parse(t *testing.T, b []byte) *openaichat.ParsedRequest {
	t.Helper()
	p, err := openaichat.ParseClientRequest(b)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestScopeBeforeCredentialHandoff(t *testing.T) {
	selected := fixtureScope()
	parsed := parse(t, []byte(`{"model":"xai/grok-4","messages":[]}`))
	plan, err := Prepare(selected, "grok-4", parsed, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []Scope{
		{"xai", "apikey", selected.Account, selected.Connection},
		{"grok-cli", "oauth", selected.Account, selected.Connection},
		{"xai", "", selected.Account, selected.Connection},
		{"xai", "oauth", "", selected.Connection},
		{"xai", "oauth", selected.Account, ""},
		{"xai", "oauth", "bad\nlabel", selected.Connection},
		{"xai", "oauth", selected.Account, strings.Repeat("a", 129)},
	} {
		if p, e := Prepare(s, "grok-4", parsed, nil); !errors.Is(e, ErrScope) || p != nil {
			t.Fatal("invalid scope accepted")
		}
		if p, e := plan.ForConnection(s); !errors.Is(e, ErrScope) || p != nil {
			t.Fatal("invalid record accepted")
		}
	}
	for _, s := range []Scope{
		{"xai", "oauth", "other", selected.Connection},
		{"xai", "oauth", selected.Account, "other"},
		{"xai", "oauth", selected.Connection, selected.Account},
		{"xai", "oauth", strings.ToUpper(selected.Account), selected.Connection},
	} {
		if p, e := plan.ForConnection(s); !errors.Is(e, ErrScope) || p != nil {
			t.Fatal("cross-connection handoff")
		}
	}
	for _, empty := range []*Plan{nil, {}} {
		if p, e := empty.ForConnection(Scope{}); !errors.Is(e, ErrScope) || p != nil {
			t.Fatal("zero plan accepted")
		}
	}
	for _, str := range []string{fmt.Sprintf("%v", plan), fmt.Sprintf("%#v", plan)} {
		if strings.Contains(str, "fixture") {
			t.Fatal("plan formatting leaked fixture IDs")
		}
	}
}

func TestPinnedChatCatalog(t *testing.T) {
	for _, m := range []string{"grok-4.7", "grok-4.6", "grok-4.5", "grok-4", "grok-4-fast-reasoning", "grok-code-fast-1", "grok-3"} {
		if !ChatModel(m) {
			t.Fatal(m)
		}
	}
	for _, m := range []string{"grok-2-image-1212", "grok-imagine-video", "grok-4.20-reasoning", "grok-cli/grok-4", "GROK-4", "", "undocumented"} {
		if p, e := Prepare(fixtureScope(), m, nil, nil); p != nil || !errors.Is(e, ErrModel) {
			t.Fatal(m)
		}
	}
	if p, e := Prepare(fixtureScope(), "grok-4", nil, nil); p != nil || !errors.Is(e, openaichat.ErrRequest) {
		t.Fatal("empty input accepted")
	}
}

type sample struct {
	Name, Lane, Model string
	Input             json.RawMessage
	Stream            bool
	Upstream, Want    []json.RawMessage
	Observed          *openaichat.Usage
}

func eachJSONLine[T any](t *testing.T, path string, each func(T)) {
	t.Helper()
	f, e := os.Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		var v T
		if e = json.Unmarshal(s.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		each(v)
	}
	if e = s.Err(); e != nil {
		t.Fatal(e)
	}
}

func assertJSON(t *testing.T, got, want []byte) {
	t.Helper()
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal(want, &b) != nil || !reflect.DeepEqual(a, b) {
		t.Errorf("synthetic JSON mismatch: got %s, want %s", got, want)
	}
}

// The generator invokes both modes of pinned 9router against the same
// synthetic replies. Observe native usage independently from client estimates.
func TestReferenceChat(t *testing.T) {
	type vector struct {
		Name string
		Body json.RawMessage
	}
	requests := map[string]json.RawMessage{}
	eachJSONLine(t, "testdata/requests.jsonl", func(v vector) {
		if _, ok := requests[v.Name]; ok {
			t.Fatal("duplicate request fixture")
		}
		requests[v.Name] = v.Body
	})
	if len(requests) != 15 {
		t.Fatal("unexpected fixture set")
	}
	replayed := 0
	eachJSONLine(t, "../openaichat/testdata/native-response.jsonl", func(s sample) {
		if s.Lane != "xai" {
			return
		}
		want, ok := requests[s.Name]
		if !ok {
			t.Fatal("unpaired fixture:", s.Name)
		}
		delete(requests, s.Name)
		replayed++
		t.Run(s.Name, func(t *testing.T) {
			sel := fixtureScope()
			media := "application/json"
			if s.Stream {
				media = "text/event-stream"
			}
			plan, e := Prepare(sel, s.Model, parse(t, s.Input), []string{media})
			if e != nil {
				t.Fatal(e)
			}
			wire, e := plan.ForConnection(sel)
			if e != nil {
				t.Fatal(e)
			}
			r, e := wire.NewRequest(t.Context(), "synthetic-oauth")
			if e != nil {
				t.Fatal(e)
			}
			defer r.Body.Close()
			if r.URL.String() != "https://api.x.ai/v1/chat/completions" || r.Method != http.MethodPost || r.GetBody != nil {
				t.Fatal("wrong destination/method/replay policy")
			}
			accept := "*/*"
			if s.Stream {
				accept = media
			}
			if !reflect.DeepEqual(r.Header, http.Header{"Accept": {accept}, "Authorization": {"Bearer synthetic-oauth"}, "Content-Type": {"application/json"}}) {
				t.Error("headers differ")
			}
			b, e := io.ReadAll(r.Body)
			if e != nil {
				t.Fatal(e)
			}
			assertJSON(t, b, want)
			var upstream bytes.Buffer
			for _, raw := range s.Upstream {
				if s.Stream {
					fmt.Fprintf(&upstream, "data: %s\n\n", raw)
				} else {
					upstream.Write(raw)
				}
			}
			if s.Stream {
				upstream.WriteString("data: [DONE]\n\n")
			}
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(&upstream)}
			var events [][]byte
			obs, e := wire.DecodeMedia(t.Context(), resp, func(m string, b []byte) error {
				if m != media {
					t.Fatal("wrong response media")
				}
				events = append(events, bytes.Clone(b))
				return nil
			})
			if e != nil || !obs.Complete || !reflect.DeepEqual(obs.Usage, s.Observed) {
				t.Fatalf("observation = %+v, error = %v", obs, e)
			}
			if s.Stream {
				if len(events) == 0 || string(events[len(events)-1]) != "data: [DONE]\n\n" {
					t.Fatal("terminal frame")
				}
				events = events[:len(events)-1]
			}
			if len(events) != len(s.Want) {
				t.Fatal("response event count")
			}
			for i, data := range events {
				if s.Stream {
					body, ok := bytes.CutPrefix(data, []byte("data: "))
					if !ok {
						t.Fatal("SSE prefix")
					}
					data, ok = bytes.CutSuffix(body, []byte("\n\n"))
					if !ok {
						t.Fatal("SSE terminator")
					}
				}
				assertJSON(t, data, s.Want[i])
			}
		})
	})
	if len(requests) != 0 || replayed != 15 {
		t.Fatal("fixture coverage")
	}
}

func TestCancellationAndStatusAreNotSuccess(t *testing.T) {
	s := fixtureScope()
	plan, e := Prepare(s, "grok-4", parse(t, []byte(`{"model":"xai/grok-4","stream":true}`)), nil)
	if e != nil {
		t.Fatal(e)
	}
	wire, e := plan.ForConnection(s)
	if e != nil {
		t.Fatal(e)
	}
	for _, tt := range []struct {
		name   string
		code   int
		cancel bool
		want   error
	}{
		{"auth", 401, false, openaichat.ErrHTTPStatus}, {"limited", 429, false, openaichat.ErrHTTPStatus},
		{"canceled", 200, true, context.Canceled}, {"truncated", 200, false, openaichat.ErrIncompleteSSE},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancel {
				cancel()
			}
			obs, e := wire.Decode(ctx, &http.Response{StatusCode: tt.code, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(""))}, nil)
			if !errors.Is(e, tt.want) || obs.Complete || obs.HTTPStatus != tt.code || obs.Usage != nil {
				t.Fatalf("obs=%+v err=%v", obs, e)
			}
		})
	}
}
