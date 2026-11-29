package traeflight

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/oauthconnection"
)

func TestPinnedTextFlights(t *testing.T) {
	var cases []struct {
		Name, Lane, Wire, Endpoint string
		Req, Envelope              json.RawMessage
		Expected                   []map[string]any
	}
	data, err := os.ReadFile("testdata/oracle.json")
	if err != nil || json.Unmarshal(data, &cases) != nil || len(cases) != 12 {
		t.Fatal("bad source oracle")
	}
	for _, v := range cases {
		t.Run(v.Lane+"/"+v.Name, func(t *testing.T) {
			j, _ := journal(t)
			h := handler(t, owner(v.Lane), j, func(ctx context.Context, out Outbound, tok oauthconnection.Secret) (*http.Response, error) {
				var want, got map[string]any
				if json.Unmarshal(v.Envelope, &want) != nil || json.Unmarshal(out.Body, &got) != nil {
					t.Fatal("bad wire")
				}
				if _, ok := want["session_id"]; ok {
					s, valid := got["session_id"].(string)
					if !valid || len(s) != 36 || s[14] != '4' || !strings.ContainsRune("89ab", rune(s[19])) {
						t.Error("invalid session UUID")
					}
					got["session_id"] = "uuidv4"
				}
				if v.Endpoint != out.URL || !reflect.DeepEqual(want, got) {
					t.Error("reference request differs")
				}
				return response(200, v.Wire), nil
			})
			server := httptest.NewServer(h)
			defer server.Close()
			status, body, head := post(t, server.URL, string(v.Req))
			if status != 200 {
				t.Fatal(status, body)
			}
			got := []map[string]any{}
			add := func(raw string) {
				var m map[string]any
				if json.Unmarshal([]byte(raw), &m) != nil {
					t.Fatal("invalid response")
				}
				if m["id"] == nil || m["created"] == nil {
					t.Error("missing metadata")
				}
				delete(m, "id")
				delete(m, "created")
				got = append(got, m)
			}
			if head.Get("Content-Type") == "text/event-stream" {
				for _, line := range strings.Split(body, "\n") {
					if strings.HasPrefix(line, "data: {") {
						add(line[6:])
					}
				}
				if !strings.HasSuffix(body, "data: [DONE]\n\n") {
					t.Fatal("missing terminal")
				}
			} else {
				add(body)
			}
			if !reflect.DeepEqual(got, v.Expected) {
				t.Fatalf("got=%+v expected=%+v", got, v.Expected)
			}
		})
	}
}
