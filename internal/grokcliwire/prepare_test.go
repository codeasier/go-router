package grokcliwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestReference(t *testing.T) {
	raw, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		ID, Model string
		Raw, Want json.RawMessage
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors) != 44 {
		t.Fatalf("reference vector count: %d", len(vectors))
	}
	for _, v := range vectors {
		t.Run(v.ID, func(t *testing.T) {
			before := bytes.Clone(v.Raw)
			raw, err := Prepare(v.Model, v.Raw)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, v.Raw) {
				t.Fatal("mutated caller input")
			}
			var got, want any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(v.Want, &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %s; want %s", raw, v.Want)
			}
		})
	}
}
func TestGuard(t *testing.T) {
	for _, tc := range []struct {
		id, model, raw string
		err            error
	}{
		{"duplicate", "grok-build", `{"input":"a","in\u0070ut":"b"}`, ErrInvalid},
		{"nested-duplicate", "grok-build", `{"metadata":{"x":1,"x":2}}`, ErrInvalid},
		{"trailing-json", "grok-build", "{}{}", ErrInvalid}, {"invalid", "grok-build", `{"input":`, ErrInvalid}, {"top-array", "grok-build", "[]", ErrInvalid},
		{"invalid-utf8", "grok-build", string([]byte{0xff}), ErrInvalid}, {"lone-high", "grok-build", `{"input":"\ud83d"}`, ErrInvalid}, {"lone-low", "grok-build", `{"input":"\udc00"}`, ErrInvalid},
		{"number-overflow", "grok-build", `{"temperature":1e999}`, ErrInvalid},
		{"input-size", "grok-build", strings.Repeat(" ", MaxBody+1), ErrLimit},
		{"output-size", "grok-build", `{"input":"` + strings.Repeat("<", MaxBody/2) + `"}`, ErrLimit},
		{"depth", "grok-build", `{"input":` + strings.Repeat("[", maxDepth+1) + "0" + strings.Repeat("]", maxDepth+1) + "}", ErrLimit},
		{"model", "unregistered", `{}`, ErrUnsupported}, {"misrouted", "grok-build", `{"model":"grok-4.5"}`, ErrInvalid},
		{"chat-instead", "grok-build", `{"messages":[{"role":"user","content":"no silent conversion"}]}`, ErrUnsupported},
		{"input-object", "grok-build", `{"input":{"role":"user"}}`, ErrUnsupported},
		{"reason-invalid", "grok-build", `{"reasoning":"high"}`, ErrUnsupported},
		{"bad-tool-boundary", "grok-build", `{"tools":[{"name":"` + strings.Repeat("A", 127) + "🐦" + `"}]}`, ErrUnsupported},
	} {
		t.Run(tc.id, func(t *testing.T) {
			got, e := Prepare(tc.model, []byte(tc.raw))
			if got != nil || !errors.Is(e, tc.err) {
				t.Fatalf("got %s / %v", got, e)
			}
		})
	}
}
func TestLiteralEscapes(t *testing.T) {
	for _, src := range []string{`{"input":"\ud83e\uddea"}`, `{"input":"\\ud800"}`, `{"input":"\\u1234"}`} {
		if _, err := Prepare("grok-build", []byte(src)); err != nil {
			t.Fatal(err)
		}
	}
}
func FuzzPrepare(f *testing.F) {
	f.Add([]byte(`{"input":"fixture"}`))
	f.Add([]byte(`{"input":[{"type":"function_call","call_id":"a","name":"b","arguments":{"1":1}}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := Prepare("grok-4.5", b)
		if err != nil {
			if got != nil {
				t.Fatalf("bytes on error")
			}
			return
		}
		if !json.Valid(got) || len(got) > MaxBody {
			t.Fatalf("output bound/JSON")
		}
	})
}
