package openaichat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
)

// Goldens are native handleChatCore→translator→executor and JSON/SSE formatter
// observations from codeasier/9router @ 39a793a282629ad8f1bfd6ce703e5dad26be700a
// with injected in-process transport. Synthetic data; session selection itself
// is tested by the resolver, not these already-resolved-session vectors.
func TestOpenCodeGoNativeWireReference(t *testing.T) {
	testOpenCodeGoWireReference(t, "testdata/opencodego_wire.jsonl")
}

func TestOpenCodeGoReviewedWireReference(t *testing.T) {
	testOpenCodeGoWireReference(t, "testdata/opencodego_review_wire.jsonl")
}

func testOpenCodeGoWireReference(t *testing.T, path string) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	rows := 0
	for scan.Scan() {
		var v struct {
			Name, Model, Accept, Tool, WireAccept, Type, Up, Strict string
			Input, Body                                             json.RawMessage
			Status                                                  int
			Want                                                    []json.RawMessage
			RawUsage                                                *Usage
		}
		if err := json.Unmarshal(scan.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		rows++
		t.Run(v.Name, func(t *testing.T) {
			raw, err := ParseClientRequest(v.Input)
			if err != nil {
				t.Fatal(err)
			}
			session := OpenCodeGoSession{Native: "fixture-native", ClientTool: v.Tool}
			p, err := PrepareOpenCodeGoParsed(v.Model, raw, []string{v.Accept}, session)
			if err != nil {
				t.Fatal(err)
			}
			r, err := p.NewRequest(context.Background(), "fixture-key")
			if err != nil {
				t.Fatal(err)
			}
			if r.Method != "POST" || r.URL.String() != OpenCodeGoChatBaseURL+"/chat/completions" || r.Header.Get("Accept") != v.WireAccept || r.Header.Get("X-Opencode-Session") != "fixture-native" || r.Header.Get("Authorization") != "Bearer fixture-key" {
				t.Error("wrong wire")
			}
			wire, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			eq := func(a, b []byte) bool {
				var x, y any
				return decodeNative(a, &x) && decodeNative(b, &y) && reflect.DeepEqual(x, y)
			}
			if !eq(wire, v.Body) {
				t.Errorf("outgoing JSON mismatch: %s", wire)
			}
			resp := &http.Response{StatusCode: v.Status, Header: http.Header{"Content-Type": []string{v.Type}}, Body: io.NopCloser(strings.NewReader(v.Up))}
			var got [][]byte
			obs, err := p.Decode(context.Background(), resp, func(b []byte) error { got = append(got, bytes.Clone(b)); return nil })
			if v.Strict != "" {
				want := map[string]error{"incomplete": ErrIncompleteSSE, "status": ErrHTTPStatus, "invalid": ErrInvalidResponse}[v.Strict]
				if !errors.Is(err, want) || obs.Complete || obs.Usage != nil {
					t.Errorf("expected scoped rejection %s got %+v %v", v.Strict, obs, err)
				}
				if v.Strict == "incomplete" {
					for _, b := range got {
						if bytes.Equal(b, []byte(nativeTerminalFrame)) {
							t.Error("reported missing terminal as success")
						}
					}
				} else if len(got) != 0 {
					t.Error("error body leaked")
				}
				return
			}
			if err != nil || !obs.Complete || !reflect.DeepEqual(obs.Usage, v.RawUsage) {
				t.Errorf("raw observed usage got %+v want %+v err=%v", obs, v.RawUsage, err)
				return
			}
			if v.Type == "text/event-stream" {
				if len(got) == 0 || string(got[len(got)-1]) != nativeTerminalFrame {
					t.Fatal("missing native terminal")
				}
				got = got[:len(got)-1]
				for i, b := range got {
					if !bytes.HasPrefix(b, []byte("data: ")) {
						t.Fatal("invalid SSE frame")
					}
					got[i] = bytes.TrimSpace(b[len("data: "):])
				}
			}
			if len(got) != len(v.Want) {
				t.Fatalf("received %d client payloads, want %d", len(got), len(v.Want))
			}
			for i, b := range got {
				if !eq(b, v.Want[i]) {
					t.Errorf("wrong client output at %d:\n%s\nwant %s", i, b, v.Want[i])
				}
			}
		})
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if rows == 0 {
		t.Fatal("empty OpenCode Go references")
	}
}

func TestOpenCodeGoReusableInputAndDeliveryBounds(t *testing.T) {
	raw := []byte(`{"model":"client","stream":true,"response_format":{"type":"json_object"},"messages":[{"role":"developer","content":"rules"},{"role":"assistant","content":"prior"}]}`)
	input, err := ParseClientRequest(raw)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(input.fields)
	s := OpenCodeGoSession{Native: "fixture-session"}
	p, err := PrepareOpenCodeGoParsed("deepseek-v4-flash", input, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	other, err := PrepareOpenCodeGoParsed("glm-5", input, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(input.fields)
	if !bytes.Equal(before, after) || bytes.Contains(p.body, []byte("response_format")) || !bytes.Contains(other.body, []byte("response_format")) {
		t.Fatal("input normalization crossed prepared requests")
	}
	if p.BodyDigest() == other.BodyDigest() {
		t.Fatal("different wire objects share digest")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var emitted int
	resp := func(s string) *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(s))}
	}
	out, e := p.Decode(ctx, resp("unused"), func(_ []byte) error { emitted++; return nil })
	if !errors.Is(e, context.Canceled) || out.Complete || out.Usage != nil || emitted != 0 {
		t.Fatal("cancelled stream delivered")
	}
	oversized := "data: " + strings.Repeat("x", maxResponse+1) + "\n\n"
	out, e = p.Decode(context.Background(), resp(oversized), func(_ []byte) error { emitted++; return nil })
	if e == nil || out.Complete || out.Usage != nil || emitted != 0 {
		t.Fatal("oversized stream accepted")
	}
}

func TestOpenCodeGoDefaultObjectNeverSalvagesInvalidPayload(t *testing.T) {
	resp := func(stream bool, object, choices string, extra string) *http.Response {
		body := "{" + object + `"choices":` + choices + extra + "}"
		media := "application/json"
		if stream {
			media, body = "text/event-stream", "data: "+body+"\n\ndata: [DONE]\n\n"
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(body))}
	}
	for _, stream := range []bool{false, true} {
		choice := `[{"index":0,"message":{"role":"assistant","content":"ok"}}]`
		if stream {
			choice = `[{"index":0,"delta":{"content":"ok"}}]`
		}
		kind := "chat.completion"
		if stream {
			kind = "chat.completion.chunk"
		}
		const missing = ""
		native := &Prepared{endpoint: OpenCodeGoChatBaseURL, stream: stream, nativePromptEstimate: 3, openCodeGo: true}
		for _, tc := range []struct{ obj, choices, extra string }{
			{`"object":42,`, choice, ""}, {`"object":null,`, choice, ""}, {`"object":false,`, choice, ""},
			{`"object":"invalid",`, choice, ""}, {`"object":"wrong","object":"",`, choice, ""},
			{`"OBJECT":"` + kind + `",`, `[{}]`, ""}, {`"object":null,"OBJECT":"` + kind + `",`, choice, ""},
			{missing, choice, `,"ERROR":null`}, {missing, `[7]`, ""}, {missing, `[{}]`, ""}, {missing, `null`, ""}, {missing, `[]`, ""},
		} {
			n := 0
			o, err := native.Decode(context.Background(), resp(stream, tc.obj, tc.choices, tc.extra), func([]byte) error { n++; return nil })
			if err == nil || o.Complete || o.Usage != nil || n != 0 {
				t.Fatalf("salvaged invalid response: stream=%v obj=%q choices=%s", stream, tc.obj, tc.choices)
			}
		}
		for _, estimate := range []int{0, 3} { // generic and other projected native Chat
			strict := &Prepared{endpoint: "https://fixture.invalid", stream: stream, nativePromptEstimate: estimate}
			for _, object := range []string{missing, `"object":"",`} {
				n := 0
				o, err := strict.Decode(context.Background(), resp(stream, object, choice, ""), func([]byte) error { n++; return nil })
				if err == nil || o.Complete || n != 0 {
					t.Fatal("other lane unexpectedly accepted missing/empty object")
				}
			}
		}
	}
}
