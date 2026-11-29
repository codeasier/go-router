package minimaxcodewire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestReferenceVectors(t *testing.T) {
	var corpus struct {
		Ref        string
		ModelCases []struct {
			Model, Effort string
			Input, Output json.RawMessage
		}
		QuotaCases []struct {
			Status, Mapped int
			Raw            string
			Rewritten      bool
		}
		StreamCases []struct {
			Frames        []json.RawMessage
			Prompt, Total int64
		}
	}
	b, e := os.ReadFile("testdata/reference.json")
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(b, &corpus); e != nil {
		t.Fatal(e)
	}
	if corpus.Ref != "39a793a282629ad8f1bfd6ce703e5dad26be700a" || len(corpus.ModelCases) != 64 || len(corpus.QuotaCases) != 36 || len(corpus.StreamCases) != 4 {
		t.Fatal("unexpected oracle")
	}
	for i, c := range corpus.ModelCases {
		t.Run(fmt.Sprintf("body_%s_%s_%d", c.Model, c.Effort, i), func(t *testing.T) {
			out, e := PrepareNative(c.Input, c.Model, c.Effort)
			if e != nil {
				t.Fatal(e)
			}
			var a, b any
			if json.Unmarshal(out, &a) != nil || json.Unmarshal(c.Output, &b) != nil || !reflect.DeepEqual(a, b) {
				t.Fatalf("got %s want %s", out, c.Output)
			}
		})
	}
	for i, c := range corpus.QuotaCases {
		t.Run(fmt.Sprintf("quota_%d", i), func(t *testing.T) {
			m, r, e := ClassifyRefusal(c.Status, []byte(c.Raw))
			if e != nil || m != c.Mapped || r != c.Rewritten {
				t.Fatalf("got %d %v %v", m, r, e)
			}
		})
	}
	for i, c := range corpus.StreamCases {
		t.Run(fmt.Sprintf("stream_%d", i), func(t *testing.T) {
			var s StreamUsage
			for _, f := range c.Frames {
				if e := s.Observe(f); e != nil {
					t.Fatal(e)
				}
			}
			u, sealed := s.Completed()
			p, v, ok := u.Totals()
			if !sealed || !ok || p != c.Prompt || v != c.Total {
				t.Fatalf("got %v %v %d %d", sealed, ok, p, v)
			}
		})
	}
}

func TestMetadata(t *testing.T) {
	for _, v := range []struct {
		offset int
		want   string
	}{{0, "0"}, {8 * 3600, "28800"}, {-7 * 3600, "-25200"}, {19800, "19800"}} {
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("test", v.offset))
		h, e := metadata(at, bytes.NewReader(make([]byte, 16)))
		if e != nil || len(h) != 2 || h.Get("X-Mavis-Timezone-Offset") != v.want || h.Get("X-Mavis-Session-Id") != "00000000-0000-4000-8000-000000000000" {
			t.Fatal("bad metadata")
		}
	}
	h, e := RequestMetadata(time.Now())
	if e != nil {
		t.Fatal(e)
	}
	k, e := RequestMetadata(time.Now())
	if e != nil || h.Get("X-Mavis-Session-Id") == k.Get("X-Mavis-Session-Id") {
		t.Fatal("shared session")
	}
	if h, e := metadata(time.Now(), strings.NewReader("")); e == nil || h != nil {
		t.Fatal("entropy failure must fail closed")
	}
}
func TestLimitsAndIsolation(t *testing.T) {
	for _, r := range []string{`{"model":"MiniMax-M3","model":"MiniMax-M3","messages":[]}`, `{"model":"MiniMax-M3","messages":[],"think\u0069ng":{},"thinking":{}}`, `{"model":"MiniMax-M3","messages":[],"thinking":{"display":"a","display":"b"}}`, `{"model":"MiniMax-M3","messages":[],"reasoning":{}}`, `{"model":"MiniMax-M3","messages":null}`, `{"model":"other","messages":[]}`, `{}{}`, strings.Repeat("a", maxBody+1)} {
		if _, e := PrepareNative([]byte(r), "MiniMax-M3", "low"); e == nil {
			t.Fatal("accepted ambiguous or unsupported data")
		}
	}
	r := []byte(`{ "model":"MiniMax-M3", "messages":[{"role":"assistant","content":[{"type":"tool_use","input":{"a":1}}]}], "tools":[{"name":"fixture"}],"extension":"keep","stream":true }`)
	out, e := PrepareNative(r, "MiniMax-M3", "")
	if e != nil || !bytes.Equal(r, out) {
		t.Fatal("native passthrough")
	}
	out[0] = 0
	if r[0] != '{' {
		t.Fatal("input aliased")
	}
	out, e = PrepareNative(r, "MiniMax-M3", "low")
	o, _ := object(out)
	if e != nil || text(o["extension"]) != "keep" || !bytes.Contains(o["messages"], []byte("tool_use")) || !bytes.Contains(o["tools"], []byte("fixture")) {
		t.Fatal("native fields lost")
	}
	if _, _, e := ClassifyRefusal(403, bytes.Repeat([]byte("a"), maxBody+1)); e == nil {
		t.Fatal("quota searchable body unbounded")
	}
}
func TestUsageQuality(t *testing.T) {
	for _, r := range []string{`{"type":"message"}`, `{"type":"message","usage":{"output_tokens":0}}`, `{"type":"message","usage":{"input_tokens":9223372036854775807,"output_tokens":1}}`} {
		v, e := MessageUsage([]byte(r))
		if e != nil {
			t.Fatal(e)
		}
		if _, _, ok := v.Totals(); ok {
			t.Fatal("invented accounting")
		}
	}
	for _, r := range []string{`{"type":"message","usage":{"input_tokens":1,"input_tokens":2}}`, `{"type":"message","usage":{"input_tokens":-1}}`, `{"type":"message","usage":{"output_tokens":null}}`, `{"type":"message","usage":{"input_tokens":1.5}}`, `{"type":"message","usage":{"cache_read_input_tokens":"0"}}`, `{"type":"error","error":{}}`} {
		if _, e := MessageUsage([]byte(r)); e == nil {
			t.Fatalf("accepted %s", r)
		}
	}
	v, e := MessageUsage([]byte(`{"type":"message","usage":{"input_tokens":2,"output_tokens":0,"cache_read_input_tokens":3}}`))
	p, total, ok := v.Totals()
	if e != nil || !ok || p != 5 || total != 5 {
		t.Fatal("zero output or cache lost")
	}
	n := int64(math.MaxInt64)
	u := Usage{Input: &n, Output: &n, CacheRead: &n}
	if _, _, ok := u.Totals(); ok {
		t.Fatal("overflow")
	}
}
func TestStreamFailures(t *testing.T) {
	start := `{"type":"message_start","message":{"type":"message","usage":{"input_tokens":1}}}`
	delta := `{"type":"message_delta","usage":{"output_tokens":3}}`
	stop := `{"type":"message_stop"}`
	for _, frames := range [][]string{{}, {start}, {start, delta}, {delta, stop}, {stop}, {start, start, stop}, {start, `{"type":"error","error":{"message":"bad"}}`, stop}, {start, `{"type":"message_delta","usage":{"output_tokens":"3"}}`, stop}, {start, stop, stop}} {
		var s StreamUsage
		for _, f := range frames {
			_ = s.Observe([]byte(f))
		}
		if _, ok := s.Completed(); ok {
			t.Fatal("invalid/truncated/cancelled stream marked complete")
		}
	}
}
