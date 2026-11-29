package codexwire

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
)

var selected = Model{Upstream: "gpt-6.2-astra", DefaultInstructions: "default instruction for fixture"}
var lane = Scope{"codex", "fixture", ""}

func refScope(s Scope, h string) string {
	b, _ := json.Marshal([]string{"codexwire:v1", s.Provider, s.Connection, h})
	id := sha256.Sum256(b)
	return "ses_" + hex.EncodeToString(id[:16])
}
func TestPinnedRequestOracle(t *testing.T) {
	f, e := os.Open("testdata/requests.jsonl")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	n := 0
	s := bufio.NewScanner(f)
	for s.Scan() {
		var v struct {
			Name, Model, RefCache string
			Lite, Max             bool
			Request, Want         json.RawMessage
		}
		if e := json.Unmarshal(s.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		for _, provider := range []string{"codex", "codex-backup"} {
			t.Run(v.Name+"/"+provider, func(t *testing.T) {
				sc := Scope{provider, "fixture", "fixture-session"}
				got, e := Prepare(v.Request, sc, Model{Upstream: v.Model, Lite: v.Lite, SupportsMax: v.Max, DefaultInstructions: selected.DefaultInstructions})
				if e != nil {
					t.Fatal(e)
				}
				work, e := parseObject(got.Body)
				if e != nil {
					t.Fatal(e)
				}
				want, e := parseObject(v.Want)
				if e != nil {
					t.Fatal(e)
				}
				expectedHint := v.RefCache
				if expectedHint == "<scoped-session>" {
					expectedHint = sc.SessionHint
				}
				if ck := text(work["prompt_cache_key"]); ck != refScope(sc, expectedHint) || got.SessionID != refScope(sc, sc.SessionHint) {
					t.Fatal("unscoped cache/session")
				}
				delete(work, "prompt_cache_key")
				if !reflect.DeepEqual(work, want) {
					t.Errorf("got %s; want %s", got.Body, v.Want)
				}
				request, _ := parseObject(v.Request)
				if got.ClientStreams != (request["stream"] == true) {
					t.Error("lost client streaming preference")
				}
				if got.Lite != (want["tools"] == nil && len(arr(want["input"])) > 0 && text(object(arr(want["input"])[0])["type"]) == "additional_tools") {
					t.Error("incorrect transport")
				}
			})
			n++
		}
	}
	if s.Err() != nil || n != 54 {
		t.Fatalf("read %d: %v", n, s.Err())
	}
}
func TestConcurrentIsolation(t *testing.T) {
	for _, hint := range []string{"", "same session", "a\x00:b"} {
		var wg sync.WaitGroup
		var mu sync.Mutex
		byCache := map[string]string{}
		for _, provider := range []string{"codex", "codex-backup"} {
			for _, conn := range []string{"one", "two", "shared:chars\x00"} {
				for range 10 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						got, e := Prepare([]byte(`{"input":"test","prompt_cache_key":"same explicit cache"}`), Scope{provider, conn, hint}, selected)
						if e != nil {
							t.Error(e)
							return
						}
						out, _ := parseObject(got.Body)
						cache := text(out["prompt_cache_key"])
						group := provider + ":" + conn
						mu.Lock()
						defer mu.Unlock()
						for _, id := range []string{"key:" + cache, "session:" + got.SessionID} {
							if v, ok := byCache[id]; ok && v != group {
								t.Errorf("cross-lane/account collision")
							}
							byCache[id] = group
						}
					}()
				}
			}
		}
		wg.Wait()
		if len(byCache) != 12 {
			t.Errorf("got %d identities", len(byCache))
		}
	}
}
func TestInvalidBodiesScopes(t *testing.T) {
	for _, raw := range []string{`{}` + " false", `{"input":{},"stream":false}`, `{"input":"x","stream":"false"}`, `{"tools":true}`, `{"reasoning":123}`, `{"input":"first","input":"second"}`, `{"input":[{"x":1,"x":2}]}`, `{"prompt_cache_key":42}`, strings.Repeat("[", 70) + strings.Repeat("]", 70), string(bytes.Repeat([]byte(" "), maxBody+1))} {
		if _, e := Prepare([]byte(raw), lane, selected); !errors.Is(e, ErrShape) {
			t.Errorf("expected invalid body (%d bytes)", len(raw))
		}
	}
	for _, sc := range []Scope{{"codex", "", ""}, {"codex:new", "ok", ""}, {"codex", "ok", strings.Repeat("s", 4097)}, {"codex", string([]byte{0xff}), ""}} {
		if _, e := Prepare([]byte("{}"), sc, selected); e != ErrShape {
			t.Error("invalid lane accepted")
		}
	}
	for _, p := range []Model{{DefaultInstructions: "abc"}, {Upstream: "model"}} {
		if _, e := Prepare([]byte("{}"), lane, p); e != ErrShape {
			t.Error("missing catalog policy accepted")
		}
	}
}
