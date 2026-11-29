package embeddingwire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/chatwire"
)

func equalJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

func TestPinnedOracle(t *testing.T) {
	f, err := os.Open("testdata/parity.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	counts := map[string]int{}
	for s.Scan() {
		var v struct {
			Name, Kind      string
			Input, Upstream json.RawMessage
			Status          int
			Usage           *chatwire.Usage
		}
		if err := json.Unmarshal(s.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		counts[v.Kind]++
		t.Run(v.Name, func(t *testing.T) {
			switch v.Kind {
			case "request":
				b, err := ProjectRequest("upstream-embed", bytes.NewReader(v.Input))
				if v.Status == 400 {
					if (!errors.Is(err, ErrInput) && !errors.Is(err, ErrDimensions)) || b != nil {
						t.Fatalf("expected rejected input, got %s %v", b, err)
					}
				} else if v.Status != 200 || err != nil || !equalJSON(b, v.Upstream) {
					t.Fatalf("projection = %s, %v; want %s", b, err, v.Upstream)
				}
			case "response":
				got, err := ReadResponse(bytes.NewReader(v.Input))
				if err != nil || !equalJSON(got.Body, v.Upstream) || !reflect.DeepEqual(got.Usage, v.Usage) {
					t.Fatalf("usage %v want %v; err %v", got.Usage, v.Usage, err)
				}
			default:
				t.Fatal("unknown fixture kind")
			}
		})
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	if counts["request"] != 44 || counts["response"] != 30 {
		t.Fatal(counts)
	}
}

func TestProjectionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, model, body string
		want              error
	}{
		{"empty-model", "", `{"input":"x"}`, ErrModel},
		{"invalid-model", "\xff", `{"input":"x"}`, ErrModel},
		{"oversize-model", strings.Repeat("x", MaxRequest+1), `{"input":"x"}`, ErrLimit},
		{"inbound-limit", "x", strings.Repeat(" ", MaxRequest) + `{"input":"x"}`, ErrLimit},
		{"projected-limit", strings.Repeat("x", MaxRequest), `{"input":"a"}`, ErrLimit},
		{"malformed", "x", `{"input": [}`, ErrBody}, {"trailing", "x", `{"input":"x"}{}`, ErrBody},
		{"non-object", "x", `[]`, ErrBody}, {"invalid-utf8", "x", "{\"input\":\"\xff\"}", ErrBody},
		{"duplicate-input", "x", `{"input":"a","in\u0070ut":"b"}`, ErrBody},
		{"duplicate-dim", "x", `{"input":"a","dimensions":2,"dimensions":3}`, ErrBody},
		{"upper-input", "x", `{"Input":"a"}`, ErrInput},
		{"array-dimension", "x", `{"input":"a","dimensions":[{"toString":"bad"}]}`, ErrDimensions},
		{"object-dimension", "x", `{"input":"a","dimensions":{"toString":false}}`, ErrDimensions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ProjectRequest(tc.model, strings.NewReader(tc.body))
			if !errors.Is(err, tc.want) || got != nil {
				t.Fatalf("%v, %d bytes", err, len(got))
			}
		})
	}
	// Read the entire accepted input even if the JSON object is followed by space.
	prefix := `{"input":"x"}`
	if _, err := ProjectRequest("m", strings.NewReader(prefix+strings.Repeat(" ", MaxRequest-len(prefix)))); err != nil {
		t.Fatal(err)
	}
}

func TestResponseBoundaries(t *testing.T) {
	for _, bad := range []string{"", "null", "false", "[]", "`", "{}{}", "{\"a\":\"\xff\"}"} {
		got, err := ReadResponse(strings.NewReader(bad))
		if !errors.Is(err, ErrBody) || got.Body != nil || got.Usage != nil {
			t.Fatalf("partial or missing error: %v", err)
		}
	}
	v := "{}" + strings.Repeat(" ", MaxResponse-2)
	got, err := ReadResponse(strings.NewReader(v))
	if err != nil || string(got.Body) != v || got.Usage != nil {
		t.Fatal(err)
	}
	r := strings.NewReader(v + " " + strings.Repeat("!", 32))
	got, err = ReadResponse(r)
	if !errors.Is(err, ErrLimit) || got.Body != nil || r.Len() != 32 {
		t.Fatalf("%v; unread=%d", err, r.Len())
	}
	for _, raw := range []string{
		`{ "usage":{"prompt_tokens":2,"total_tokens":2},"\u0075sage":{"prompt_tokens":1,"total_tokens":1} }`,
		`{"usage":{"prompt_tokens":1,"prompt_tokens":1,"total_tokens":1}}`,
		`{"usage":{"input_tokens":1,"total_tokens":1,"estimated":true,"estimated":false}}`,
	} {
		got, err := ReadResponse(strings.NewReader(raw))
		if err != nil || got.Usage != nil || string(got.Body) != raw {
			t.Fatal(err, got.Usage)
		}
	}
	// Exact-case field names only: inert raw metadata must not affect accounting.
	raw := `{"Usage":{},"metadata":{"usage":{"estimated":true}},"usage":{"prompt_tokens":3.0,"completion_tokens":-0,"total_tokens":3e0}}`
	got, err = ReadResponse(strings.NewReader(raw))
	if err != nil || got.Usage == nil || got.Usage.TotalTokens != 3 || string(got.Body) != raw {
		t.Fatal(err, got.Usage)
	}
}

type broken struct{}

func (broken) Read(p []byte) (int, error) {
	return copy(p, `{"private":"redacted"}`), io.ErrUnexpectedEOF
}
func TestReadErrorsRedacted(t *testing.T) {
	for _, r := range []io.Reader{nil, broken{}} {
		b, err := ProjectRequest("x", r)
		if b != nil || err != ErrBody {
			t.Fatal(err)
		}
		got, err := ReadResponse(r)
		if got.Body != nil || got.Usage != nil || err != ErrBody {
			t.Fatal(err)
		}
	}
}
