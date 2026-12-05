package openaichat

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
	"regexp"
	"strings"
	"testing"
)

const nativeDone = "data: [DONE]\n\n"

func fixtureDecode(t *testing.T, p *Prepared, contentType, source string) ([]string, Observation, error) {
	t.Helper()
	body := &countedBody{Reader: strings.NewReader(source)}
	response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: body}
	var out []string
	obs, err := p.Decode(context.Background(), response, func(b []byte) error { out = append(out, string(b)); return nil })
	if body.closes != 1 {
		t.Fatalf("body closed %d times", body.closes)
	}
	return out, obs, err
}

// Golden payloads from codeasier/9router @ 39a793a282629ad8f1bfd6ce703e5dad26be700a:
// native handleChatCore + xAI/Xiaomi executor + response handler, with an
// in-process fixture transport and no network/credentials. Compare decoded
// contents, not JSON property order or whitespace. A separate claim checks
// the unmodified upstream accounting observation.
func TestNativeResponseReference(t *testing.T) {
	f, err := os.Open("testdata/native-response.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	rows := 0
	for scan.Scan() {
		rows++
		var row struct {
			Name, Lane, Model string
			Input             json.RawMessage
			Stream            bool
			Upstream, Want    []json.RawMessage
			Observed          *Usage
		}
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		t.Run(row.Lane+"/"+row.Name, func(t *testing.T) {
			media := "application/json"
			if row.Stream {
				media = "text/event-stream"
			}
			var p *Prepared
			var err error
			switch row.Lane {
			case "xai":
				p, err = PrepareXAIChat(row.Model, row.Input, media)
			case "xiaomi-tokenplan":
				p, err = PrepareXiaomiTokenPlanChat("cn", row.Model, row.Input, media)
			default:
				t.Fatalf("unknown fixture lane: %s", row.Lane)
			}
			if err != nil {
				t.Fatal(err)
			}
			var src strings.Builder
			for _, msg := range row.Upstream {
				if row.Stream {
					fmt.Fprintf(&src, "data: %s\n\n", msg)
				} else {
					src.Write(msg)
				}
			}
			if row.Stream {
				src.WriteString(nativeDone)
			}
			got, obs, err := fixtureDecode(t, p, media, src.String())
			if err != nil || !obs.Complete || !reflect.DeepEqual(obs.Usage, row.Observed) {
				t.Fatalf("err=%v raw usage=%+v want=%+v", err, obs.Usage, row.Observed)
			}
			if row.Stream {
				if len(got) == 0 || got[len(got)-1] != nativeDone {
					t.Fatal("missing terminal frame")
				}
				got = got[:len(got)-1]
			}
			if len(got) != len(row.Want) {
				t.Fatalf("got %d frames; want %d", len(got), len(row.Want))
			}
			for i, raw := range got {
				if row.Stream {
					if !strings.HasPrefix(raw, "data: ") || !strings.HasSuffix(raw, "\n\n") {
						t.Fatal("invalid frame")
					}
					raw = raw[6 : len(raw)-2]
				}
				var actual, expected any
				if json.Unmarshal([]byte(raw), &actual) != nil || json.Unmarshal(row.Want[i], &expected) != nil || !reflect.DeepEqual(expected, actual) {
					t.Fatalf("frame %d: got %s want %s", i, raw, row.Want[i])
				}
			}
		})
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if rows != 18 {
		t.Fatalf("expected 18 reference vectors, got %d", rows)
	}
}

func TestNativeProjectionNotAppliedToGenericOrVolce(t *testing.T) {
	input := []byte(`{"model":"test","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	parsed, err := ParseClientRequest(input)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New("https://example.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	generic, e1 := a.PrepareParsed("test", parsed, nil)
	volce, e2 := PrepareVolceParsed("test", parsed, nil)
	if e1 != nil || e2 != nil {
		t.Fatalf("%v %v", e1, e2)
	}
	const raw = `{"object":"chat.completion","choices":[{"message":{"content":"ok","reasoning_content":"preserve","tool_calls":[{}]},"finish_reason":"other"}],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}}`
	for _, p := range []*Prepared{generic, volce} {
		out, obs, err := fixtureDecode(t, p, "application/json", raw)
		if err != nil || len(out) != 1 || out[0] != raw || obs.Usage == nil || obs.Usage.PromptTokens != 4 {
			t.Fatal("non-native lane changed", err)
		}
	}
}

func TestNativeObservedUsageRejectsConflictingEstimateFlags(t *testing.T) {
	p, err := PrepareXAIChat("grok-4", []byte(`{"stream":false}`), "application/json")
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{`"estimated":true`, `"estimated":true,"estimated":false`, `"Estimated":true,"estimated":false`, `"estimated":null`} {
		s := `{"object":"chat.completion","choices":[{}],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7,` + extra + `}}`
		_, obs, err := fixtureDecode(t, p, "application/json", s)
		if err != nil || obs.Usage != nil {
			t.Fatalf("ambiguous usage accepted; err=%v", err)
		}
	}
}

func TestNativeStreamMintedToolIDAndTruncation(t *testing.T) {
	p, err := PrepareXAIChat("grok-4", []byte(`{"stream":true}`), "text/event-stream")
	if err != nil {
		t.Fatal(err)
	}
	chunk := "data: " + `{"object":"chat.completion.chunk","choices":[{"delta":{"tool_calls":[{"index":3,"function":{"arguments":"x"}}]}}]}` + "\n\n"
	data, obs, err := fixtureDecode(t, p, "text/event-stream", chunk+chunk+nativeDone)
	if err != nil || !obs.Complete || obs.Usage != nil || len(data) != 3 {
		t.Fatal(err, obs)
	}
	re := regexp.MustCompile(`"id":"(call_3_\d+)"`)
	a, b := re.FindStringSubmatch(data[0]), re.FindStringSubmatch(data[1])
	if len(a) != 2 || len(b) != 2 || a[1] != b[1] {
		t.Fatal("tool id not stable across fragments")
	}
	if data[2] != nativeDone {
		t.Fatal("missing terminal frame")
	}
	_, obs, err = fixtureDecode(t, p, "text/event-stream", chunk)
	if !errors.Is(err, ErrIncompleteSSE) || obs.Complete || obs.Usage != nil {
		t.Fatal("truncated stream treated as complete")
	}
}

func TestNativeOutputBoundAcrossToolChoices(t *testing.T) {
	p, err := PrepareXAIChat("grok-4", []byte(`{"stream":true}`), "text/event-stream")
	if err != nil {
		t.Fatal(err)
	}
	sourceID := strings.Repeat("a", 35000)
	mk := func(choices string) string {
		return "data: " + `{"object":"chat.completion.chunk","choices":[` + choices + `],"created":42}` + "\n\n"
	}
	first := mk(`{"delta":{"tool_calls":[{"index":0,"id":"` + sourceID + `"}]}}`)
	references := mk(`{"delta":{"tool_calls":[{"index":0}]}},{"delta":{"tool_calls":[{"index":0}]}}`)
	out, obs, err := fixtureDecode(t, p, "text/event-stream", first+references+nativeDone)
	if !errors.Is(err, ErrInvalidResponse) || obs.Complete || obs.Usage != nil || len(out) != 1 {
		t.Fatal("expanded tool ids did not fail closed", err)
	}
}

// A client write failure stays terminal after projection and does not synthesize
// a usage sample or a successful end-of-stream.
func TestNativeProjectionDeliveryFailure(t *testing.T) {
	p, err := PrepareXAIChat("grok-4", []byte(`{"stream":false}`), "application/json")
	if err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewBufferString(`{"object":"chat.completion","choices":[{}]}`))}
	obs, err := p.Decode(context.Background(), resp, func([]byte) error { return io.ErrClosedPipe })
	if !errors.Is(err, ErrDelivery) || obs.Complete || obs.Usage != nil {
		t.Fatal("delivery failure classified as complete", err)
	}
}

func TestTerminalFrameByProvider(t *testing.T) {
	const media = "text/event-stream"
	const chunk = "data: " + `{"choices":[{"delta":{"content":"ok"}}],"created":1,"object":"chat.completion.chunk"}` + "\n\n"
	pr, err := ParseClientRequest([]byte(`{"model":"test","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	a, err := New("https://example.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	type prepare func(string, *ParsedRequest, []string) (*Prepared, error)
	for _, lane := range []struct {
		name, model string
		prepare     prepare
		native      bool
	}{
		{"generic", "test", a.PrepareParsed, false},
		{"volce", "test", PrepareVolceParsed, false},
		{"xai", "grok-4", PrepareXAIParsed, true},
		{"xiaomi", "mimo-v2.6-flash", func(m string, r *ParsedRequest, a []string) (*Prepared, error) {
			return PrepareXiaomiParsed("cn", m, r, a)
		}, true},
	} {
		t.Run(lane.name, func(t *testing.T) {
			p, err := lane.prepare(lane.model, pr, []string{media})
			if err != nil {
				t.Fatal(err)
			}
			for _, terminal := range []string{"data: [DONE]\r\n\r\n", ": heartbeat\r\ndata: [DONE]\r\n\r\n"} {
				out, obs, err := fixtureDecode(t, p, media, chunk+terminal)
				want := terminal
				if lane.native {
					want = nativeDone
				}
				if err != nil || !obs.Complete || obs.Usage != nil || len(out) != 2 || out[1] != want {
					t.Fatalf("terminal frame: %q, complete=%v err=%v", out, obs.Complete, err)
				}
			}
		})
	}
}

func TestNativeTerminalOutputBudget(t *testing.T) {
	// Pre-charge the bytes already sent; the only remaining upstream events
	// are one ordinary chunk and its completion. No large stream is needed.
	const chunk = "data: " + `{"choices":[{"delta":{"content":"ok"}}],"created":1,"object":"chat.completion.chunk"}` + "\n\n"
	const up = chunk + ": heartbeat\r\ndata: [DONE]\r\n\r\n"
	for _, tc := range []struct {
		name  string
		extra int
	}{{"exact", 0}, {"one_byte_short", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			alreadySent := maxResponse - len(chunk) - len(nativeDone) + tc.extra
			state := &nativeChatResponse{promptTokens: 1, outputBytes: alreadySent}
			var emitted []string
			usage, _, err := decodeStream(context.Background(), strings.NewReader(up), func(b []byte) error { emitted = append(emitted, string(b)); return nil }, state)
			if tc.extra == 0 {
				if err != nil || usage != nil || !reflect.DeepEqual(emitted, []string{chunk, nativeDone}) || alreadySent+len(strings.Join(emitted, "")) != maxResponse {
					t.Fatalf("exact budget: %q %v", emitted, err)
				}
			} else if !errors.Is(err, ErrInvalidResponse) || usage != nil || len(emitted) != 0 {
				t.Fatalf("short budget: %q %v", emitted, err)
			}
		})
	}
}
