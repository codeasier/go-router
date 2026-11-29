package traewire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
)

func asJSON(t *testing.T, a any) any {
	t.Helper()
	b, e := json.Marshal(a)
	if e != nil {
		t.Fatal(e)
	}
	var o any
	if e = json.Unmarshal(b, &o); e != nil {
		t.Fatal(e)
	}
	return o
}
func equalJSON(t *testing.T, a any, raw json.RawMessage) {
	t.Helper()
	if want, got := asJSON(t, raw), asJSON(t, a); !reflect.DeepEqual(want, got) {
		t.Fatalf("want %#v; got %#v", want, got)
	}
}
func TestFixedSource(t *testing.T) {
	var oracle struct {
		SHA, Chat, Directory string
		Channels             [5]string
		Dirs                 [5]json.RawMessage
		TextBodies           []struct {
			Input    json.RawMessage
			Target   Target
			Expected json.RawMessage
		}
		Catalog []struct {
			Query    string
			Expected Target
		}
		Events []struct {
			Name, Data string
			Expected   json.RawMessage
		}
	}
	raw, e := os.ReadFile("testdata/oracle.json")
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(raw, &oracle); e != nil {
		t.Fatal(e)
	}
	if oracle.SHA != "39a793a282629ad8f1bfd6ce703e5dad26be700a" || len(oracle.Events) != 36 || len(oracle.Catalog) != 22 || len(oracle.TextBodies) != 5 {
		t.Fatalf("unexpected oracle %s %d/%d/%d", oracle.SHA, len(oracle.Events), len(oracle.Catalog), len(oracle.TextBodies))
	}
	lane, e := Bind("trae", "trae")
	if e != nil {
		t.Fatal(e)
	}
	chat, dir, e := lane.Endpoints()
	if e != nil || chat != oracle.Chat || dir != oracle.Directory || Channels() != oracle.Channels {
		t.Fatal("CN gateway/channel mismatch")
	}
	for i, c := range oracle.Catalog {
		t.Run(fmt.Sprintf("catalog-%02d", i), func(t *testing.T) {
			got, e := lane.Resolve(oracle.Dirs, c.Query)
			if got != c.Expected || e != nil {
				t.Errorf("%q: want %+v; got %+v %v", c.Query, c.Expected, got, e)
			}
		})
	}
	for i, c := range oracle.TextBodies {
		t.Run(fmt.Sprintf("text-%02d", i), func(t *testing.T) {
			got, e := lane.PrepareText(c.Target, c.Input)
			if e != nil {
				t.Fatal(e)
			}
			equalJSON(t, json.RawMessage(got), c.Expected)
		})
	}
	for i, c := range oracle.Events {
		t.Run(fmt.Sprintf("event-%02d", i), func(t *testing.T) {
			got, e := lane.DecodeEvent(c.Name, []byte(c.Data))
			if e != nil {
				t.Fatal(e)
			}
			o := map[string]any{"type": got.Type}
			switch got.Type {
			case "error":
				o["status"] = got.Status
				if got.Code != nil {
					o["code"] = got.Code
				}
			case "delta":
				o["text"] = got.Text
				o["reasoning"] = got.Reasoning
				o["toolCalls"] = got.Calls
			case "usage":
				o["usage"] = got.Usage
			case "done":
				o["finishReason"] = got.Finish
			}
			equalJSON(t, o, c.Expected)
		})
	}
}

func TestBindingAndBounds(t *testing.T) {
	for _, provider := range []string{"trae-enterprise", "trae-global", "Trae", "", "trae"} {
		for _, owner := range []string{"trae-enterprise", "trae-global", "Trae", "", "trae"} {
			if owner == "trae" && provider == "trae" {
				continue
			}
			p, e := Bind(provider, owner)
			if !errors.Is(e, ErrBinding) {
				t.Fatalf("accepted %q + %q", provider, owner)
			}
			if c, d, e := p.Endpoints(); e != ErrBinding || c != "" || d != "" {
				t.Fatal("route escaped")
			}
			if _, e := p.Resolve([5]json.RawMessage{}, ""); e != ErrBinding {
				t.Fatal("catalog escaped")
			}
			if _, e := p.DecodeEvent("", []byte("[DONE]")); e != ErrBinding {
				t.Fatal("event escaped")
			}
			if _, e := p.PrepareText(Target{}, nil); e != ErrBinding {
				t.Fatal("body escaped")
			}
		}
	}
	p, _ := Bind("trae", "trae")
	huge := bytes.Repeat([]byte{' '}, maxDocument+1)
	var d [5]json.RawMessage
	d[4] = huge
	if _, e := p.Resolve(d, "x"); e != ErrSize {
		t.Fatal(e)
	}
	if _, e := p.DecodeEvent("output", huge); e != ErrSize {
		t.Fatal(e)
	}
	if _, e := p.PrepareText(Target{}, huge); e != ErrSize {
		t.Fatal(e)
	}
}

func TestTextScope(t *testing.T) {
	p, _ := Bind("trae", "trae")
	target, _ := p.Resolve([5]json.RawMessage{}, "")
	for _, s := range []string{`null`, `{"messages":null}`, `{"messages":[{"role":"tool","content":"x","tool_call_id":"s"}]}`, `{"messages":[{"role":"user","content":[{"type":"image_url"}]}]}`, `{"messages":[{"role":"assistant","content":"","tool_calls":[]}]}`, `{"messages":[],"tools":[{}]}`, `{"messages":[],"tool_choice":"auto"}`, `{"messages":[{"role":"developer","content":"x","session_id":"ent"}]}`} {
		if b, e := p.PrepareText(target, []byte(s)); b != nil || !errors.Is(e, ErrUnsupported) {
			t.Errorf("unexpected downgrade: %s: %s %v", s, b, e)
		}
	}
	if _, e := p.PrepareText(Target{"id", "arbitrary"}, []byte(`{"messages":[]}`)); e != ErrUnsupported {
		t.Fatal(e)
	}
}
