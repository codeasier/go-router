package traeenterprisewire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
)

type oracle struct {
	Chat, Directory string
	Channels        []string
	Rows            [][]struct {
		ID      string `json:"config_name"`
		Usage   string
		Remote  *bool `json:"use_remote_service"`
		Display struct {
			Name string `json:"display_name"`
		} `json:"display_config"`
	}
	Models []struct{ ID, Name, Function string }
	Plans  []struct {
		Requested string
		Fields
	}
	Events []struct {
		Name, Data string
		Result     Event
	}
}

func load(t *testing.T) oracle {
	t.Helper()
	data, err := os.ReadFile("testdata/oracle.json")
	if err != nil {
		t.Fatal(err)
	}
	var o oracle
	if err := json.Unmarshal(data, &o); err != nil {
		t.Fatal(err)
	}
	return o
}
func owner() Owner { return Owner{Provider, "conn-1", "gen-1"} }
func conn(t *testing.T) Connection {
	t.Helper()
	c, err := Bind(owner(), owner())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var uuidRE = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")

func TestReference(t *testing.T) {
	f := load(t)
	c := conn(t)
	ch := Channels()
	if ChatURL != f.Chat || DirectoryURL != f.Directory || !reflect.DeepEqual(ch[:], f.Channels) {
		t.Fatal("enterprise routing differs")
	}
	var pages []Page
	for i, rows := range f.Rows {
		p := Page{Owner: owner(), Channel: ch[i]}
		for _, r := range rows {
			p.Rows = append(p.Rows, Row{r.ID, r.Display.Name, r.Usage, r.Remote})
		}
		pages = append([]Page{p}, pages...)
	}
	cat, err := c.Catalog(pages)
	if err != nil {
		t.Fatal(err)
	}
	var want []Model
	for _, m := range f.Models {
		want = append(want, Model{m.ID, m.Name, m.Function})
	}
	if !reflect.DeepEqual(cat.Models(), want) {
		t.Fatalf("catalog: got %v want %v", cat.Models(), want)
	}
	cat.Models()[0] = Model{}
	for i, plan := range f.Plans {
		t.Run(fmt.Sprintf("plan-%02d", i), func(t *testing.T) {
			got, err := c.NewFields(context.Background(), cat, plan.Requested)
			if err != nil || !uuidRE.MatchString(got.SessionID) {
				t.Fatalf("fields: %v", err)
			}
			got.SessionID = ""
			if got != plan.Fields {
				t.Fatalf("got %#v want %#v", got, plan.Fields)
			}
		})
	}
	for i, e := range f.Events {
		t.Run(fmt.Sprintf("event-%02d", i), func(t *testing.T) {
			got, err := DecodeEvent(e.Name, []byte(e.Data))
			if err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(got)
			b, _ := json.Marshal(e.Result)
			if !bytes.Equal(a, b) {
				t.Fatalf("got %s want %s", a, b)
			}
		})
	}
}

func TestOwnership(t *testing.T) {
	good := owner()
	c := conn(t)
	others := []Owner{{}, {"trae", good.ConnectionID, good.Generation}, {"trae-global", good.ConnectionID, good.Generation},
		{"tre", good.ConnectionID, good.Generation}, {"TRAE-ENTERPRISE", good.ConnectionID, good.Generation}, {Provider, "other", good.Generation}, {Provider, good.ConnectionID, "rotated"},
		{Provider, "", good.Generation}, {Provider, good.ConnectionID, ""}, {Provider, "bad/input", good.Generation}, {Provider, good.ConnectionID, "not metadata\n"}}
	for i, other := range others {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			if _, e := Bind(good, other); e == nil {
				t.Fatal("bound wrong/missing credential")
			}
			if _, e := Bind(other, good); e == nil {
				t.Fatal("selected foreign connection")
			}
			if !other.valid() {
				if _, e := Bind(other, other); e == nil {
					t.Fatal("invalid self bind")
				}
			}
			if _, e := c.Catalog([]Page{{Owner: other, Channel: defaultChannel}}); e == nil {
				t.Fatal("consumed foreign catalog page")
			}
			if got, e := c.NewFields(context.Background(), Catalog{owner: other}, "x"); e == nil || got != (Fields{}) {
				t.Fatal("planned with foreign catalog")
			}
		})
	}
	for _, ch := range []string{"", "other", "https://example.invalid", "TRAE-GLOBAL"} {
		if _, e := c.Catalog([]Page{{Owner: good, Channel: ch}}); e == nil {
			t.Fatal("foreign channel")
		}
	}
	p := Page{Owner: good, Channel: defaultChannel}
	if _, e := c.Catalog([]Page{p, p}); e == nil {
		t.Fatal("duplicate channel")
	}
	if _, e := (Connection{}).Catalog(nil); e == nil {
		t.Fatal("zero connection")
	}
	if _, e := (Connection{}).NewFields(context.Background(), Catalog{}, "x"); e == nil {
		t.Fatal("zero connection + catalog accepted")
	}
	if _, e := c.NewFields(context.Background(), Catalog{}, "x"); e == nil {
		t.Fatal("unscoped empty catalog")
	}
}
func TestFreshSessionAndCancellation(t *testing.T) {
	c := conn(t)
	cat, e := c.Catalog(nil)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, e := c.NewFields(ctx, cat, ""); !errors.Is(e, context.Canceled) || got != (Fields{}) {
		t.Fatal("canceled request produced a session")
	}
	var sessions sync.Map
	var wg sync.WaitGroup
	for i := 0; i < 128; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, e := c.NewFields(context.Background(), cat, "")
			if e != nil || !uuidRE.MatchString(f.SessionID) {
				t.Error("invalid fresh session")
				return
			}
			if _, seen := sessions.LoadOrStore(f.SessionID, true); seen {
				t.Error("session reused")
			}
		}()
	}
	wg.Wait()
}
func TestStreamBoundsAndRedaction(t *testing.T) {
	e, err := DecodeEvent("error", []byte(`{"code":4222,"message":"MUST-NOT-LEAK"}`))
	if err != nil || e.Status != 402 || e.Code == nil || *e.Code != 4222 {
		t.Fatal("quota classification")
	}
	b, _ := json.Marshal(e)
	if strings.Contains(string(b), "MUST-NOT-LEAK") {
		t.Fatal("upstream error disclosed")
	}
	if _, err := DecodeEvent("output", bytes.Repeat([]byte(" "), MaxEventBytes+1)); err == nil {
		t.Fatal("unbounded frame")
	}
}

func TestPreparedEnvelopes(t *testing.T) {
	var f struct {
		Bodies []struct {
			Model, Reasoning string
			Messages, Tools  []json.RawMessage
			Expected         map[string]any
		}
	}
	data, e := os.ReadFile("testdata/oracle.json")
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(data, &f); e != nil {
		t.Fatal(e)
	}
	if len(f.Bodies) == 0 {
		t.Fatal("missing body vectors")
	}
	c := conn(t)
	cat, e := c.Catalog([]Page{{Owner: owner(), Channel: "solo_work_remote", Rows: []Row{{ID: "alpha", Name: "Blue"}}}})
	if e != nil {
		t.Fatal(e)
	}
	for i, v := range f.Bodies {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			b, e := c.Encode(context.Background(), cat, v.Model, Prepared{v.Messages, v.Tools, v.Reasoning})
			if e != nil {
				t.Fatal(e)
			}
			var got map[string]any
			if e = json.Unmarshal(b, &got); e != nil {
				t.Fatal(e)
			}
			if s, _ := got["session_id"].(string); !uuidRE.MatchString(s) {
				t.Fatal("missing fresh session")
			}
			delete(got, "session_id")
			if !reflect.DeepEqual(got, v.Expected) {
				t.Fatalf("envelope differs: %s", b)
			}
		})
	}
	// Raw items are values only; a fragment cannot escape the messages array.
	if b, e := c.Encode(context.Background(), cat, "", Prepared{Messages: []json.RawMessage{json.RawMessage(`{}],"session_id":"injected"`)}}); e == nil || b != nil {
		t.Fatal("invalid embedded JSON escaped")
	}
	if b, e := c.Encode(context.Background(), Catalog{}, "", Prepared{}); e == nil || b != nil {
		t.Fatal("encoded body without same-owner catalog")
	}
}
