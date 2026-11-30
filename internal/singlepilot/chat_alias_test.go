package singlepilot

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/catalog"
)

func TestExplicitChatAliasValidation(t *testing.T) {
	r, err := catalog.New([]catalog.ProviderSpec{{ID: "fixture", Transport: "chat", Models: []catalog.ModelSpec{{ID: "m"}}},
		{ID: xiaomiProviderID, Aliases: []string{xiaomiLegacyProvider}, Transport: "chat", Models: []catalog.ModelSpec{{ID: "mimo"}}}})
	if err != nil {
		t.Fatal(err)
	}
	valid := ChatAlias{"work", "fixture/m"}
	for _, tc := range []struct {
		name string
		defs []ChatAlias
	}{
		{"missing name", []ChatAlias{{"", valid.Target}}},
		{"qualified aliases cannot shadow canonical", []ChatAlias{{valid.Target, valid.Target}}},
		{"configured provider name", []ChatAlias{{"fixture", valid.Target}}},
		{"legacy provider name", []ChatAlias{{xiaomiLegacyProvider, valid.Target}}},
		{"legacy destination", []ChatAlias{{"route", xiaomiLegacyProvider + "/mimo"}}},
		{"self", []ChatAlias{{"work", "work"}}},
		{"chain", []ChatAlias{valid, {"more", "work"}}},
		{"unknown", []ChatAlias{{"route", "fixture/other"}}},
		{"different case", []ChatAlias{{"route", "Fixture/m"}}},
		{"empty target", []ChatAlias{{"route", ""}}},
		{"duplicate name", []ChatAlias{valid, valid}},
		{"unicode", []ChatAlias{{"éclair", valid.Target}}},
		{"colon", []ChatAlias{{"tool:choose", valid.Target}}},
		{"overlong", []ChatAlias{{strings.Repeat("x", 129), valid.Target}}},
		{"mirrored credential", []ChatAlias{{"fixture-private-credential", valid.Target}}},
		{"too many", make([]ChatAlias, MaxChatAliases+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := validateChatAliases(r, tc.defs, []Connection{{key: "private-credential"}}); got != nil || !errors.Is(err, errChatAliases) {
				t.Fatal("unsafe alias definitions passed")
			}
		})
	}
	full := make([]ChatAlias, MaxChatAliases)
	for i := range full {
		full[i] = ChatAlias{fmt.Sprintf("a%d", i), valid.Target}
	}
	if got, err := validateChatAliases(r, full, nil); err != nil || len(got) != MaxChatAliases {
		t.Fatal("bounded capacity is not usable")
	}
	if got, err := validateChatAliases(r, nil, nil); got != nil || err != nil {
		t.Fatal("no aliases should remain disabled")
	}
}

func TestExplicitChatAliasesDoNotEnterResponsesOrChangeLegacyXiaomi(t *testing.T) {
	xai := XAIWithResponses([]string{"grok-4"}, "fixture-key-a")
	xiaomi, err := Xiaomi([]string{"mimo-v2.6-flash"}, "cn", "fixture-key-b")
	if err != nil {
		t.Fatal(err)
	}
	var intents []attemptlog.Intent
	dials := 0
	aliases := []ChatAlias{{"work", "xai/grok-4"}, {"mimo", "xiaomi-tokenplan/mimo-v2.6-flash"}}
	h, err := connectionRoutesWithAliases(journalFunc(func(i attemptlog.Intent) error { intents = append(intents, i); return nil }),
		roundTripFunc(func(r *http.Request) (*http.Response, error) {
			dials++
			switch dials {
			case 1:
				if r.URL.Host != "api.x.ai" || r.Header.Get("Authorization") != "Bearer fixture-key-a" {
					t.Error("incorrect xAI route")
				}
			case 2, 3:
				if r.URL.Host != "token-plan-cn.xiaomimimo.com" || r.Header.Get("Authorization") != "Bearer fixture-key-b" {
					t.Error("incorrect Xiaomi region or credential")
				}
			default:
				t.Error("unexpected transport retry")
			}
			return nil, errors.New("synthetic transport error")
		}), time.Second, aliases, xai, xiaomi)
	if err != nil {
		t.Fatal(err)
	}
	aliases[0].Target = "xiaomi-tokenplan/mimo-v2.6-flash"
	test := func(path, body string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("unexpected response: %d want %d %s", w.Code, want, w.Body.String())
		}
	}
	test("/v1/responses", `{"model":"work","input":"hello"}`, 404)
	if dials != 0 || len(intents) != 0 {
		t.Fatal("Chat alias dispatched on Responses")
	}
	test("/v1/chat/completions", `{"model":"work","messages":[{"role":"user","content":"hello"}]}`, 502)
	test("/v1/chat/completions", `{"model":"mimo","messages":[{"role":"user","content":"hello"}]}`, 502)
	test("/v1/chat/completions", `{"model":"xiaomi-tokenplan-cn/mimo-v2.6-flash","messages":[{"role":"user","content":"hello"}]}`, 502)
	test("/v1/chat/completions", `{"model":"Work","messages":[{"role":"user","content":"hello"}]}`, 404)
	if dials != 3 || len(intents) != 3 || intents[0].Model != "xai/grok-4" || intents[1].Model != "xiaomi-tokenplan/mimo-v2.6-flash" ||
		intents[2].Model != intents[1].Model || intents[2].BodyDigest != intents[1].BodyDigest {
		t.Fatal("noncanonical intent, second transport, or Xiaomi legacy change")
	}
	models := h.Models()
	if len(models) != 2 || models[0].ID != "xai/grok-4" || models[1].ID != "xiaomi-tokenplan/mimo-v2.6-flash" {
		t.Fatal("alias appeared in canonical catalog")
	}
}
