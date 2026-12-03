package singlepilot

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/protocol"
)

const genericResponseJSON = `{"id":"resp_one","object":"response","status":"completed","model":"fixture","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":4,"output_tokens":3,"total_tokens":7}}`

const genericResponseSSE = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_one\",\"object\":\"response\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
	"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"answer\"}\n\n" +
	"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + genericResponseJSON + "}\n\n"

func TestGenericResponsesUpstream(t *testing.T) {
	for _, source := range []string{protocol.Chat, protocol.Responses, protocol.Messages} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", source, stream), func(t *testing.T) {
				const key = "generic-fixture-credential"
				headers := `{"X-Tenant":"connection-bound"}`
				connection, err := GenericWithProtocol("compatible", []string{"fixture"}, "https://fixed.invalid/custom/v2", key, protocol.Responses, &headers)
				if err != nil {
					t.Fatal(err)
				}
				var intents []attemptlog.Intent
				calls := 0
				transport := volcePolicyTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					body, err := io.ReadAll(r.Body)
					r.Body.Close()
					var fields map[string]json.RawMessage
					if err != nil || json.Unmarshal(body, &fields) != nil || fields["input"] == nil || fields["messages"] != nil || string(fields["model"]) != `"fixture"` || string(fields["stream"]) != fmt.Sprint(stream) {
						t.Fatalf("wrong Responses request: %s", body)
					}
					if r.URL.String() != "https://fixed.invalid/custom/v2/responses" || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("X-Tenant") != "connection-bound" || r.Header.Get("Cookie") != "" || r.GetBody != nil {
						t.Fatal("endpoint, credentials or connection binding changed")
					}
					if len(intents) != 1 || intents[0].Operation != protocol.Responses || intents[0].BodyDigest != sha256.Sum256(body) {
						t.Fatal("dispatch was not fenced by the actual Responses body")
					}
					media, reply := "application/json", genericResponseJSON
					if stream {
						media, reply = "text/event-stream", genericResponseSSE
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
				})
				routes, err := connectionRoutes(journalFunc(func(in attemptlog.Intent) error { intents = append(intents, in); return nil }), transport, time.Second, connection)
				if err != nil {
					t.Fatal(err)
				}
				input := `"messages":[{"role":"user","content":"question"}],"max_tokens":64`
				if source == protocol.Responses {
					input = `"input":"question"`
				}
				r := httptest.NewRequest("POST", protocol.Path(source), strings.NewReader(fmt.Sprintf(`{"model":"compatible/fixture","stream":%v,%s}`, stream, input)))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Cookie", "ingress-only")
				// An explicit body flag wins over conflicting Accept negotiation.
				r.Header.Set("Accept", "text/event-stream")
				w := httptest.NewRecorder()
				routes.ServeHTTP(w, r)
				want := "application/json"
				if stream {
					want = "text/event-stream"
				}
				if calls != 1 || w.Code != 200 || w.Header().Get("Content-Type") != want || !strings.Contains(w.Body.String(), "answer") {
					t.Fatalf("calls=%d, HTTP %d: %s", calls, w.Code, w.Body.String())
				}
			})
		}
	}
}

func TestGenericResponsesFailureDoesNotSwitchProtocol(t *testing.T) {
	for _, reply := range []struct {
		media, body string
		status      int
	}{
		{"application/json", `{"error":"private-details"}`, 429},
		{"text/event-stream", strings.Split(genericResponseSSE, "event: response.completed")[0], 200},
	} {
		t.Run(fmt.Sprint(reply.status), func(t *testing.T) {
			connection, err := GenericWithProtocol("compatible", []string{"fixture"}, "https://fixed.invalid/v1", "fixture-key", protocol.Responses, nil)
			if err != nil {
				t.Fatal(err)
			}
			calls, intents := 0, 0
			transport := volcePolicyTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				r.Body.Close()
				if r.URL.Path != "/v1/responses" || intents != 1 {
					t.Fatal("dispatch changed protocol or skipped the journal")
				}
				return &http.Response{StatusCode: reply.status, Header: http.Header{"Content-Type": {reply.media}}, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
			})
			routes, err := connectionRoutes(journalFunc(func(attemptlog.Intent) error { intents++; return nil }), transport, time.Second, connection)
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"compatible/fixture","stream":false,"messages":[{"role":"user","content":"question"}]}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, r)
			want := 429
			if reply.status == 200 {
				want = 502
			}
			if calls != 1 || intents != 1 || w.Code != want || strings.Contains(w.Body.String(), "private-details") || strings.Contains(w.Body.String(), "answer") {
				t.Fatalf("calls=%d intents=%d HTTP %d: %s", calls, intents, w.Code, w.Body.String())
			}
		})
	}
}

func TestGenericResponsesTruncatedStreamAborts(t *testing.T) {
	for _, source := range []string{protocol.Chat, protocol.Responses, protocol.Messages} {
		t.Run(source, func(t *testing.T) {
			connection, err := GenericWithProtocol("compatible", []string{"fixture"}, "https://fixed.invalid/v1", "fixture-key", protocol.Responses, nil)
			if err != nil {
				t.Fatal(err)
			}
			calls, intents := 0, 0
			transport := volcePolicyTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				r.Body.Close()
				body := strings.Split(genericResponseSSE, "event: response.completed")[0]
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			routes, err := connectionRoutes(journalFunc(func(attemptlog.Intent) error { intents++; return nil }), transport, time.Second, connection)
			if err != nil {
				t.Fatal(err)
			}
			input := `"messages":[{"role":"user","content":"question"}],"max_tokens":64`
			if source == protocol.Responses {
				input = `"input":"question"`
			}
			r := httptest.NewRequest("POST", protocol.Path(source), strings.NewReader(`{"model":"compatible/fixture","stream":true,`+input+`}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			var aborted any
			func() { defer func() { aborted = recover() }(); routes.ServeHTTP(w, r) }()
			if aborted != http.ErrAbortHandler || calls != 1 || intents != 1 || !strings.Contains(w.Body.String(), "answer") || strings.Contains(w.Body.String(), "response.completed") || strings.Contains(w.Body.String(), "message_stop") || strings.Contains(w.Body.String(), "[DONE]") {
				t.Fatalf("abort=%v calls=%d intents=%d: %s", aborted, calls, intents, w.Body.String())
			}
		})
	}
}
