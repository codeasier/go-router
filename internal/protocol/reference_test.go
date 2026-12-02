package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/codeasier/go-router/internal/chatwire"
	"os"
	"reflect"
	"regexp"
	"testing"
)

func TestReferenceRequestMatrix(t *testing.T) {
	checkReferenceRequests(t, "reference.json", 1080)
}
func TestReferenceProviderOverrides(t *testing.T) {
	checkReferenceRequests(t, "policies-reference.json", 108)
}
func checkReferenceRequests(t *testing.T, file string, min int) {
	raw, e := os.ReadFile(file)
	if e != nil {
		t.Fatal(e)
	}
	var data struct {
		Commit   string
		Fixtures []struct {
			Provider, Model, Source, Target, Scenario, Thinking string
			Stream, TranslateOnly                               bool
			Body, Expected                                      json.RawMessage
		}
	}
	if json.Unmarshal(raw, &data) != nil || data.Commit != "dc5081566f5a68d9937690c179f09f211673030a" || len(data.Fixtures) < min {
		t.Fatal("incomplete reference matrix")
	}
	for _, f := range data.Fixtures {
		t.Run(fmt.Sprintf("%s/%s-%s/%v/%s", f.Provider, f.Source, f.Target, f.Stream, f.Scenario), func(t *testing.T) {
			_, got, e := Prepare(t.Context(), Options{Provider: f.Provider, Model: f.Model, Source: f.Source, Target: f.Target, Stream: f.Stream, TranslateOnly: f.TranslateOnly, Thinking: f.Thinking}, f.Body)
			if e != nil {
				t.Fatal(e)
			}
			var actual, expected any
			json.Unmarshal(got, &actual)
			json.Unmarshal(f.Expected, &expected)
			if !reflect.DeepEqual(actual, expected) {
				t.Errorf("got %s\nwant %s", got, f.Expected)
			}
		})
	}
}

func TestReferenceResponseMatrix(t *testing.T) {
	raw, e := os.ReadFile("reference.json")
	if e != nil {
		t.Fatal(e)
	}
	var data struct {
		ResponseFixtures []struct {
			Provider, Model, Source, Target, Scenario string
			JSON, ExpectedJSON                        json.RawMessage
			Chunks, ExpectedEvents                    []json.RawMessage
		}
	}
	if json.Unmarshal(raw, &data) != nil || len(data.ResponseFixtures) != 216 {
		t.Fatal("incomplete response matrix")
	}
	normalize := func(raw []byte) any {
		var v any
		if json.Unmarshal(raw, &v) != nil {
			t.Fatalf("invalid result %s", raw)
		}
		normalizeTime(v)
		return v
	}
	for _, f := range data.ResponseFixtures {
		t.Run(f.Provider+"/"+f.Source+"-"+f.Target+"/"+f.Scenario, func(t *testing.T) {
			c := &Converter{options: Options{Provider: f.Provider, Model: f.Model, Source: f.Source, Target: f.Target}, custom: map[string]bool{}}
			actual, e := c.JSON(t.Context(), f.JSON, false)
			if e != nil || !reflect.DeepEqual(normalize(actual), normalize(f.ExpectedJSON)) {
				t.Errorf("JSON=%s, err=%v, want=%s", actual, e, f.ExpectedJSON)
			}
			stream := []any{}
			for i, chunk := range f.Chunks {
				var b object
				json.Unmarshal(chunk, &b)
				var frame bytes.Buffer
				writeEvent(&frame, text(b["type"]), b)
				out, e := c.Event(t.Context(), frame.Bytes(), i == len(f.Chunks)-1)
				if e != nil {
					t.Fatal(e)
				}
				remaining := len(out)
				reader := bufio.NewReader(bytes.NewReader(out))
				for remaining > 0 {
					ev, ok := chatwire.NextTypedEvent(reader, &remaining)
					if !ok {
						t.Fatal("invalid SSE")
					}
					if ev.HasData && !bytes.Equal(ev.Data, []byte("[DONE]")) {
						stream = append(stream, normalize(ev.Data))
					}
				}
			}
			want := []any{}
			for _, b := range f.ExpectedEvents {
				want = append(want, normalize(b))
			}
			if !reflect.DeepEqual(stream, want) {
				t.Errorf("events=%s\nwant=%s", encode(stream), encode(want))
			}
		})
	}
}
func normalizeTime(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, v := range x {
			if k == "created" || k == "created_at" {
				x[k] = float64(1234)
			} else if k == "id" && regexp.MustCompile(`^(chatcmpl-)?[0-9]{13}$`).MatchString(text(v)) {
				x[k] = "generated-id"
			} else {
				normalizeTime(v)
			}
		}
	case []any:
		for _, v := range x {
			normalizeTime(v)
		}
	}
}
func TestReferenceModelTransports(t *testing.T) {
	raw, e := os.ReadFile("routes-reference.json")
	if e != nil {
		t.Fatal(e)
	}
	var data struct {
		Routes []struct{ Provider, Model, Source, Target string }
	}
	if json.Unmarshal(raw, &data) != nil || len(data.Routes) < 50 {
		t.Fatal("missing route matrix")
	}
	for _, r := range data.Routes {
		if got := Target(r.Provider, r.Model, r.Source, ""); got != r.Target {
			t.Errorf("%s/%s from %s: target %q want %q", r.Provider, r.Model, r.Source, got, r.Target)
		}
	}
}
