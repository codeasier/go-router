package traeflight

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/codeasier/go-router/internal/oauthconnection"
	enterprise "github.com/codeasier/go-router/internal/traeenterprisewire"
)

type catalogOracle struct {
	TTLMillis int64
	Pages     []CatalogPage
	Probes    []struct {
		Query, ConfigName, Function string
		JSONModels, SSEModels       []string
	}
}

func loadCatalogOracle(t *testing.T, o Owner) catalogOracle {
	t.Helper()
	var data catalogOracle
	b, e := os.ReadFile("testdata/catalog.json")
	if e != nil || json.Unmarshal(b, &data) != nil || len(data.Probes) != 14 || len(data.Pages) != 5 || data.TTLMillis != catalogTTL.Milliseconds() {
		t.Fatal("invalid catalog oracle")
	}
	for i := range data.Pages {
		data.Pages[i].Owner = o
	}
	return data
}

func TestCatalogSourceWireThroughFixedRelay(t *testing.T) {
	for _, lane := range []string{"trae", enterprise.Provider} {
		o := owner(lane)
		for _, v := range loadCatalogOracle(t, o).Probes {
			t.Run(lane+"/"+v.Query, func(t *testing.T) {
				j, _ := journal(t)
				var sends, requests atomic.Int32
				relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if r.Method != "POST" || r.URL.RequestURI() != "/api/agent/v3/llm_utils_chat" {
						t.Error("unexpected relay request")
					}
					var body map[string]any
					if json.NewDecoder(r.Body).Decode(&body) != nil || body["model"] != v.ConfigName || body["config_name"] != v.ConfigName || body["function"] != v.Function {
						t.Errorf("target != %s/%s", v.ConfigName, v.Function)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, finite)
				}))
				defer relay.Close()
				expected := "https://trae-api-cn.mchost.guru/api/agent/v3/llm_utils_chat"
				if lane == enterprise.Provider {
					expected = enterprise.ChatURL
				}
				h, e := New(o, v.Query, func(context.Context) (Owner, error) { return o, nil }, func(context.Context, Owner) (Credential, error) { return Credential{o, token(t, o)}, nil }, func(ctx context.Context, out Outbound, tok oauthconnection.Secret) (*http.Response, error) {
					sends.Add(1)
					got, ok, e := j.Lookup(out.AttemptID)
					if out.URL != expected || out.Owner != o || e != nil || !ok || got.Intent.BodyDigest != sha256.Sum256(out.Body) || got.Intent.Model != v.Query {
						t.Error("non-fixed or unjournaled send")
					}
					req, e := http.NewRequestWithContext(ctx, "POST", relay.URL+"/api/agent/v3/llm_utils_chat", bytes.NewReader(out.Body))
					if e != nil {
						return nil, e
					}
					return relay.Client().Do(req)
				}, j, 3*time.Second)
				if e != nil {
					t.Fatal(e)
				}
				pages := loadCatalogOracle(t, o).Pages
				attached, e := h.WithCatalog(time.Now(), pages)
				if e != nil || h.catalog != nil {
					t.Fatal("could not independently bind", e)
				}
				for i := range pages {
					for k := range pages[i].Rows {
						row := &pages[i].Rows[k]
						if row.Remote != nil {
							*row.Remote = !*row.Remote
						}
						*row = enterprise.Row{ID: "postbind"}
					}
					pages[i].Owner.Tenant = "elsewhere"
				}
				server := httptest.NewServer(attached)
				defer server.Close()
				payload := strings.Replace(chat, `"model":"m1"`, `"model":"`+v.Query+`"`, 1)
				for i, stream := range []bool{false, true} {
					raw := payload
					if stream {
						raw = strings.Replace(raw, `"model"`, `"stream":true,"model"`, 1)
					}
					status, body, header := post(t, server.URL, raw)
					if status != 200 || !strings.Contains(body, `"content":"yes"`) || sends.Load() != int32(i+1) || requests.Load() != int32(i+1) {
						t.Fatalf("status %d, sends %d, relay %d", status, sends.Load(), requests.Load())
					}
					want := v.JSONModels
					frames := []string{body}
					if stream {
						if header.Get("Content-Type") != "text/event-stream" || !strings.HasSuffix(body, "data: [DONE]\n\n") {
							t.Fatal("invalid SSE")
						}
						want, frames = v.SSEModels, nil
						for _, s := range strings.Split(body, "\n") {
							if strings.HasPrefix(s, "data: {") {
								frames = append(frames, s[6:])
							}
						}
					}
					var labels []string
					for _, f := range frames {
						var frame struct{ Model string }
						if json.Unmarshal([]byte(f), &frame) != nil || frame.Model == "" {
							t.Fatal("invalid completion model")
						}
						labels = append(labels, frame.Model)
					}
					if !slices.Equal(labels, want) {
						t.Errorf("stream=%t, model labels = %q, pinned executor = %q", stream, labels, want)
					}
				}
			})
		}
	}
}

func TestCatalogSnapshotBoundaries(t *testing.T) {
	for _, lane := range []string{"trae", enterprise.Provider} {
		o := owner(lane)
		j, _ := journal(t)
		h := handler(t, o, j, func(context.Context, Outbound, oauthconnection.Secret) (*http.Response, error) {
			t.Fatal("unexpected send")
			return nil, nil
		})
		now := time.Now()
		newPage := func(rows ...enterprise.Row) CatalogPage { return CatalogPage{o, "chat_v3", rows} }
		bad := func(p []CatalogPage, obs time.Time) {
			t.Helper()
			if h2, e := h.WithCatalog(obs, p); h2 != nil || e == nil {
				t.Fatal("unexpectedly bound invalid snapshot")
			}
		}
		for _, oo := range []Owner{{"other", o.Provider, o.Connection, o.Generation}, {o.Tenant, "other", o.Connection, o.Generation}, {o.Tenant, o.Provider, "other", o.Generation}, {o.Tenant, o.Provider, o.Connection, "next"}} {
			p := newPage()
			p.Owner = oo
			bad([]CatalogPage{p}, now)
		}
		bad(nil, now)
		bad([]CatalogPage{newPage(), newPage()}, now)
		bad([]CatalogPage{{o, "caller-channel", nil}}, now)
		bad([]CatalogPage{newPage()}, now.Add(time.Hour))
		bad([]CatalogPage{newPage()}, now.Add(-catalogTTL))
		bad([]CatalogPage{newPage()}, time.Time{})
		bad(make([]CatalogPage, 6), now)
		bad([]CatalogPage{newPage(make([]enterprise.Row, maxCatalogRows+1)...)}, now)
		for _, v := range []string{strings.Repeat("é", maxCatalogField/2+1), "hello\x00", "\xff"} {
			bad([]CatalogPage{newPage(enterprise.Row{ID: v})}, now)
			bad([]CatalogPage{newPage(enterprise.Row{Name: v})}, now)
			bad([]CatalogPage{newPage(enterprise.Row{Usage: v})}, now)
		}
		rows := make([]enterprise.Row, maxCatalogRows)
		for i := range rows {
			rows[i].Name = strings.Repeat("q", maxCatalogBytes/maxCatalogRows)
		}
		if _, e := h.WithCatalog(now, []CatalogPage{newPage(rows...)}); e != nil {
			t.Fatal("aggregate limit inclusive", e)
		}
		p := newPage(enterprise.Row{ID: "a"})
		p.Channel = "solo_work_lite"
		bad([]CatalogPage{newPage(rows...), p}, now)
		rows[0].ID = "a"
		bad([]CatalogPage{newPage(rows...)}, now)
	}
}

func TestCatalogExpiresBeforeSendWithoutFallback(t *testing.T) {
	for _, lane := range []string{"trae", enterprise.Provider} {
		t.Run(lane, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := owner(lane)
				j, _ := journal(t)
				h := handler(t, o, j, func(context.Context, Outbound, oauthconnection.Secret) (*http.Response, error) {
					t.Fatal("expired catalog reached send")
					return nil, nil
				})
				observed := time.Now()
				next, e := h.WithCatalog(observed, []CatalogPage{{o, "chat_v3", []enterprise.Row{{ID: "real", Name: "m1"}}}})
				if e != nil {
					t.Fatal(e)
				}
				if !next.catalog.valid(o, observed) || !next.catalog.valid(o, observed.Add(catalogTTL-time.Nanosecond)) || next.catalog.valid(o, observed.Add(-1)) || next.catalog.valid(o, observed.Add(catalogTTL)) {
					t.Fatal("wrong exact TTL boundary")
				}
				time.Sleep(catalogTTL - time.Second)
				oldLookup := next.lookup
				next.lookup = func(ctx context.Context, o Owner) (Credential, error) {
					time.Sleep(time.Second)
					return oldLookup(ctx, o)
				}
				req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(chat))
				req.Header.Set("Content-Type", "application/json")
				rr := httptest.NewRecorder()
				next.ServeHTTP(rr, req)
				if rr.Code != 503 {
					t.Fatalf("stale snapshot: %d", rr.Code)
				}
			})
		})
	}
}
