package openaichat

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"reflect"
	"testing"
)

// Expected wire objects are dictionary-compressed only. They were recorded
// from unmodified 9router chatCore -> translator -> OpenCode Go executor
// at the pinned commit, with a no-network guard and a controlled upstream.
// Omitting model/messages from the dictionary is lossless (constant below).
func TestOpenCodeGoThinkingWire(t *testing.T) {
	raw, err := os.ReadFile("testdata/opencodego_thinking.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Reference string
		Cases     map[string]map[string]any
		Outputs   []map[string]any
		Groups    []struct {
			Models []string
			Expect map[string]int
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Reference != "39a793a282629ad8f1bfd6ce703e5dad26be700a" {
		t.Fatal("unexpected reference")
	}
	seen := map[string]bool{}
	count := 0
	for _, g := range fixture.Groups {
		for _, model := range g.Models {
			if seen[model] || !OpenCodeGoChatModel(model) {
				t.Fatalf("unexpected model %s", model)
			}
			seen[model] = true
			for key, idx := range g.Expect {
				count++
				t.Run(model+"/"+key, func(t *testing.T) {
					opts, ok := fixture.Cases[key]
					if !ok || idx < 0 || idx >= len(fixture.Outputs) {
						t.Fatal("bad reference index")
					}
					messages := []any{map[string]any{"role": "user", "content": "ping"}}
					in, want := maps.Clone(opts), maps.Clone(fixture.Outputs[idx])
					in["model"], in["messages"] = "opencode-go/"+model, messages
					want["model"], want["messages"] = model, messages
					src, err := json.Marshal(in)
					if err != nil {
						t.Fatal(err)
					}
					p, err := PrepareOpenCodeGoChat(model, src, "application/json", OpenCodeGoSession{Native: "fixture"})
					if err != nil {
						t.Fatal(err)
					}
					r, err := p.NewRequest(context.Background(), "inert-fixture")
					if err != nil {
						t.Fatal(err)
					}
					defer r.Body.Close()
					b, err := io.ReadAll(r.Body)
					if err != nil {
						t.Fatal(err)
					}
					var got map[string]any
					if err := json.Unmarshal(b, &got); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("wire body got %s; want %v", b, want)
					}
				})
			}
		}
	}
	if len(seen) != 35 || count != 744 {
		t.Fatalf("unexpected coverage: %d models, %d cases", len(seen), count)
	}
}

func TestOpenCodeGoThinkingIsolation(t *testing.T) {
	in, err := parseRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"yes"}],"request":{"other":12345678901234567890,"generationConfig":{"x":true,"thinkingConfig":{"thinkingBudget":1}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(in.fields)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"hy4-preview", "kimi-k3", "hy3"} {
		if _, err := PrepareOpenCodeGoParsed(m, in, []string{"application/json"}, OpenCodeGoSession{Native: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	after, err := json.Marshal(in.fields)
	if err != nil || string(before) != string(after) {
		t.Fatal("modified parsed input")
	}
	if err := normalizeOpenCodeGoThinking("unverified-model", maps.Clone(in.fields)); err != ErrRequest {
		t.Fatal("unknown model must not be assigned a wire shape")
	}
}

func TestOpenCodeGoBudgetValues(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		want  float64
		valid bool
	}{
		{`{"v":null}`, 0, true}, {`{}`, 0, false}, {`{"v":[[3]]}`, 3, true}, {`{"v":[true]}`, 0, false},
		{`{"v":" 0xff "}`, 255, true}, {`{"v":"0b10"}`, 2, true}, {`{"v":"0o10"}`, 8, true},
		{`{"v":"0x1000000000000180"}`, 1152921504606847488, true}, {`{"v":"1e-3"}`, 0.001, true},
		{`{"v":"0x-1"}`, 0, false}, {`{"v":"0x1_2"}`, 0, false}, {`{"v":"NaN"}`, 0, false}, {`{"v":1e9999}`, 0, false},
	} {
		var f map[string]any
		if !decodeNative([]byte(tc.raw), &f) {
			t.Fatal("invalid test data")
		}
		got, ok := ocBudgetNumber(f, "v")
		if ok != tc.valid || (ok && got != tc.want) {
			t.Errorf("%s: got %v,%t want %v,%t", tc.raw, got, ok, tc.want, tc.valid)
		}
	}
}
