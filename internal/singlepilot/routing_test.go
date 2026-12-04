package singlepilot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/dispatcher"
	"github.com/codeasier/go-router/internal/oauthconnection"
	codec "github.com/codeasier/go-router/internal/protocol"
	"github.com/codeasier/go-router/internal/routing"
)

type routedTransport struct {
	mu     sync.Mutex
	calls  map[string]int
	reply  func(host string, r *http.Request) (*http.Response, error)
	closed map[string]int
}

func (t *routedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.calls[r.URL.Host]++
	t.mu.Unlock()
	return t.reply(r.URL.Host, r)
}

func (t *routedTransport) count(host string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls[host]
}

func routedChatReply(host string) *http.Response {
	body := `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"from-` + host + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func routedJournal(t *testing.T) (*attemptlog.Journal, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	j, err := attemptlog.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j, dir
}

// routedRecords returns every durable record in append order. These tests stay
// inside one segment; rotation is covered by the journal's own suite.
func routedRecords(t *testing.T, dir string) []attemptlog.Record {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "dispatch-intents.v1"))
	if err != nil {
		t.Fatal(err)
	}
	var out []attemptlog.Record
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n")[1:] {
		_, raw, ok := strings.Cut(line, "\t")
		var record attemptlog.Record
		if !ok || json.Unmarshal([]byte(raw), &record) != nil {
			t.Fatal("unreadable journal record")
		}
		out = append(out, record)
	}
	return out
}

func routedConn(t *testing.T, provider, connectionID, model, host, key string, priority uint32, active bool) Connection {
	t.Helper()
	c, err := GenericConnection(provider, connectionID, []string{model}, "https://"+host+"/v1", key, codec.Chat, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err = c.Scheduled(priority, active)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func routedPost(t *testing.T, h http.Handler, ctx context.Context, model string, headers http.Header, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hello"}],"stream":` + map[bool]string{true: "true", false: "false"}[stream] + `}`
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	for name, values := range headers {
		for _, value := range values {
			r.Header.Add(name, value)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func routedServe(t *testing.T, j *attemptlog.Journal, transport http.RoundTripper, options RouteOptions, connections ...Connection) Routes {
	t.Helper()
	routes, err := routedConnectionRoutes(j, transport, 2*time.Second, nil, make(chan struct{}, 8), nil, options, connections...)
	if err != nil {
		t.Fatal(err)
	}
	return routes
}

// classify returns each attempt's durable class, in attempt order.
func routedClasses(t *testing.T, dir string) []attemptlog.Execution {
	t.Helper()
	var out []attemptlog.Execution
	for _, record := range routedRecords(t, dir) {
		if record.Outcome != nil {
			out = append(out, record.Outcome.Execution)
		}
	}
	return out
}

func routedIntents(t *testing.T, dir string) []attemptlog.Intent {
	t.Helper()
	var out []attemptlog.Intent
	for _, record := range routedRecords(t, dir) {
		if record.Outcome == nil {
			out = append(out, record.Intent)
		}
	}
	return out
}

func TestRoutedAccountPriorityAttemptsOnce(t *testing.T) {
	j, dir := routedJournal(t)
	transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) { return routedChatReply(host), nil }}
	var summary routing.Summary
	h := routedServe(t, j, transport, RouteOptions{Observe: func(s routing.Summary) { summary = s }},
		routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true),
		routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true))
	w := routedPost(t, h, t.Context(), "custom/m", nil, false)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "from-a.invalid") {
		t.Fatal("priority did not select the first connection", w.Code, w.Body.String())
	}
	if transport.count("a.invalid") != 1 || transport.count("b.invalid") != 0 {
		t.Fatal("second connection was attempted without proof of non-execution")
	}
	intents := routedIntents(t, dir)
	if len(intents) != 1 || intents[0].ConnectionID != "custom-a" || intents[0].Model != "custom/m" {
		t.Fatal("wrong durable attempt", intents)
	}
	if classes := routedClasses(t, dir); len(classes) != 1 || classes[0] != attemptlog.Executed {
		t.Fatal("wrong durable class", classes)
	}
	if routing.Executed(summary.Facts) != 1 || len(summary.Facts) != 1 || summary.Usage == nil ||
		*summary.Usage.InputTokens != 1 || *summary.Usage.OutputTokens != 2 || *summary.Usage.TotalTokens != 3 {
		t.Fatal("wrong observed summary", summary)
	}
}

func TestFallbackOnlyAfterProvenNonExecution(t *testing.T) {
	t.Run("trusted-refusal", func(t *testing.T) {
		j, dir := routedJournal(t)
		transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) {
			if host == "a.invalid" {
				return nil, dispatcher.ErrRejectedWithoutExecution
			}
			return routedChatReply(host), nil
		}}
		h := routedServe(t, j, transport, RouteOptions{},
			routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true),
			routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true))
		w := routedPost(t, h, t.Context(), "custom/m", nil, false)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "from-b.invalid") {
			t.Fatal("proven refusal did not fall back", w.Code, w.Body.String())
		}
		if transport.count("a.invalid") != 1 || transport.count("b.invalid") != 1 {
			t.Fatal("wrong dispatch count")
		}
		intents := routedIntents(t, dir)
		if len(intents) != 2 || intents[0].ConnectionID != "custom-a" || intents[1].ConnectionID != "custom-b" || intents[0].AttemptID == intents[1].AttemptID {
			t.Fatal("each attempt needs its own receipt", intents)
		}
		classes := routedClasses(t, dir)
		if len(classes) != 2 || classes[0] != attemptlog.RejectedWithoutExecution || classes[1] != attemptlog.Executed {
			t.Fatal("wrong durable classes", classes)
		}
	})
	t.Run("credential-unavailable", func(t *testing.T) {
		j, dir := routedJournal(t)
		manager := testOAuthManager(t, "xai", func(context.Context, oauthconnection.Key) (oauthconnection.Record, error) {
			return oauthconnection.Record{}, errors.New("synthetic credential store failure")
		})
		transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) { return routedChatReply(host), nil }}
		h := routedServe(t, j, transport, RouteOptions{Combos: []routing.Combo{{Name: "combo/resilient", Targets: []string{"xai/grok-4", "custom/m"}}}},
			testOAuthConn(t, manager), routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true))
		w := routedPost(t, h, t.Context(), "combo/resilient", nil, false)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "from-a.invalid") {
			t.Fatal("credential failure before send did not fall back", w.Code, w.Body.String())
		}
		if transport.count("a.invalid") != 1 || transport.count("api.x.ai") != 0 {
			t.Fatal("unavailable credential must not reach a transport")
		}
		classes := routedClasses(t, dir)
		if len(classes) != 2 || classes[0] != attemptlog.NotSent || classes[1] != attemptlog.Executed {
			t.Fatal("wrong durable classes", classes)
		}
		intents := routedIntents(t, dir)
		if len(intents) != 2 || intents[0].Provider != "xai" || intents[0].ConnectionID != fixtureBinding.Connection {
			t.Fatal("first attempt must still be recorded", intents)
		}
	})
	t.Run("prepare-failure", func(t *testing.T) {
		j, dir := routedJournal(t)
		oc, err := OpenCodeGo("slot-a", []string{"glm-5"}, "oc-key")
		if err != nil {
			t.Fatal(err)
		}
		transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) { return routedChatReply(host), nil }}
		h := routedServe(t, j, transport, RouteOptions{Combos: []routing.Combo{{Name: "combo/resilient", Targets: []string{"opencode-go/glm-5", "custom/m"}}}},
			oc, routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true))
		// Ambiguous session headers cannot be prepared for the first target.
		w := routedPost(t, h, t.Context(), "combo/resilient", http.Header{"X-Session-Id": {"one", "two"}}, false)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "from-a.invalid") {
			t.Fatal("unpreparable target blocked a routable one", w.Code, w.Body.String())
		}
		if transport.count("opencode.ai") != 0 || transport.count("a.invalid") != 1 {
			t.Fatal("unpreparable target must not dispatch")
		}
		intents := routedIntents(t, dir)
		if len(intents) != 1 || intents[0].ConnectionID != "custom-a" {
			t.Fatal("an unpreparable target must not record an attempt", intents)
		}
	})
	t.Run("all-unpreparable", func(t *testing.T) {
		j, dir := routedJournal(t)
		oc, err := OpenCodeGo("slot-a", []string{"glm-5"}, "oc-key")
		if err != nil {
			t.Fatal(err)
		}
		transport := &routedTransport{calls: map[string]int{}, reply: func(string, *http.Request) (*http.Response, error) { t.Fatal("dispatched"); return nil, nil }}
		h := routedServe(t, j, transport, RouteOptions{Combos: []routing.Combo{{Name: "combo/only", Targets: []string{"opencode-go/glm-5"}}}}, oc)
		w := routedPost(t, h, t.Context(), "combo/only", http.Header{"X-Session-Id": {"one", "two"}}, false)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "invalid Chat body") || len(routedRecords(t, dir)) != 0 {
			t.Fatal("unroutable request must fail without an attempt", w.Code, w.Body.String())
		}
	})
	t.Run("exhausted-without-execution", func(t *testing.T) {
		j, dir := routedJournal(t)
		transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) {
			if host == "a.invalid" {
				return nil, dispatcher.ErrRejectedWithoutExecution
			}
			return nil, dispatcher.ErrRejectedWithoutExecution
		}}
		h := routedServe(t, j, transport, RouteOptions{},
			routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true),
			routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true))
		w := routedPost(t, h, t.Context(), "custom/m", nil, false)
		if w.Code != 502 || !strings.Contains(w.Body.String(), "without execution") {
			t.Fatal("exhausted plan must report the refusal class", w.Code, w.Body.String())
		}
		if classes := routedClasses(t, dir); len(classes) != 2 || classes[0] != attemptlog.RejectedWithoutExecution || classes[1] != attemptlog.RejectedWithoutExecution {
			t.Fatal("wrong durable classes", classes)
		}
	})
}

func TestNoFallbackAfterPossibleExecution(t *testing.T) {
	t.Run("transport-error", func(t *testing.T) {
		j, dir := routedJournal(t)
		transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) {
			if host == "a.invalid" {
				return nil, errors.New("synthetic transport failure")
			}
			return routedChatReply(host), nil
		}}
		h := routedServe(t, j, transport, RouteOptions{},
			routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true),
			routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true))
		w := routedPost(t, h, t.Context(), "custom/m", nil, false)
		if w.Code != 502 || transport.count("a.invalid") != 1 || transport.count("b.invalid") != 0 {
			t.Fatal("ambiguous attempt was retried on another connection", w.Code)
		}
		if classes := routedClasses(t, dir); len(classes) != 1 || classes[0] != attemptlog.Unknown {
			t.Fatal("wrong durable class", classes)
		}
	})
	t.Run("http-429-is-not-refusal-proof", func(t *testing.T) {
		j, dir := routedJournal(t)
		transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) {
			if host == "a.invalid" {
				return &http.Response{StatusCode: 429, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"private"}`))}, nil
			}
			return routedChatReply(host), nil
		}}
		h := routedServe(t, j, transport, RouteOptions{},
			routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true),
			routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true))
		w := routedPost(t, h, t.Context(), "custom/m", nil, false)
		if w.Code != 429 || !strings.Contains(w.Body.String(), "rate limited") || transport.count("b.invalid") != 0 {
			t.Fatal("a status code was treated as proof of non-execution", w.Code, w.Body.String())
		}
		if classes := routedClasses(t, dir); len(classes) != 1 || classes[0] != attemptlog.Unknown {
			t.Fatal("wrong durable class", classes)
		}
	})
	t.Run("cancelled-mid-stream", func(t *testing.T) {
		j, dir := routedJournal(t)
		reader, writer := io.Pipe()
		closed := make(chan struct{})
		go func() {
			_, _ = io.WriteString(writer, "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
			<-closed
			_ = writer.Close()
		}()
		transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) {
			if host == "a.invalid" {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
			}
			return routedChatReply(host), nil
		}}
		h := routedServe(t, j, transport, RouteOptions{},
			routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true),
			routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- routedPost(t, h, ctx, "custom/m", nil, true) }()
		deadline := time.After(3 * time.Second)
		for transport.count("a.invalid") == 0 {
			select {
			case <-deadline:
				t.Fatal("first target was never attempted")
			case <-time.After(5 * time.Millisecond):
			}
		}
		time.Sleep(50 * time.Millisecond)
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("cancelled request did not finish")
		}
		close(closed)
		if transport.count("a.invalid") != 1 || transport.count("b.invalid") != 0 {
			t.Fatal("cancelled attempt was continued on another connection")
		}
		if classes := routedClasses(t, dir); len(classes) != 1 || classes[0] != attemptlog.Unknown {
			t.Fatal("wrong durable class", classes)
		}
	})
}

func TestRoutingSnapshotValidation(t *testing.T) {
	transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) { return routedChatReply(host), nil }}
	one := func(t *testing.T) Connection {
		return routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true)
	}
	for name, tc := range map[string]struct {
		options     RouteOptions
		connections func(*testing.T) []Connection
	}{
		"missing-priority": {RouteOptions{}, func(t *testing.T) []Connection {
			a, err := GenericConnection("custom", "custom-a", []string{"m"}, "https://a.invalid/v1", "key-a", codec.Chat, nil)
			if err != nil {
				t.Fatal(err)
			}
			return []Connection{a, routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true)}
		}},
		"equal-priority": {RouteOptions{}, func(t *testing.T) []Connection {
			return []Connection{one(t), routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 1, true)}
		}},
		"duplicate-connection": {RouteOptions{}, func(t *testing.T) []Connection {
			return []Connection{one(t), routedConn(t, "custom", "custom-a", "m", "b.invalid", "key-b", 2, true)}
		}},
		"unknown-combo-target": {RouteOptions{Combos: []routing.Combo{{Name: "combo/x", Targets: []string{"custom/absent"}}}}, func(t *testing.T) []Connection {
			return []Connection{one(t)}
		}},
		"combo-name-is-model": {RouteOptions{Combos: []routing.Combo{{Name: "custom/m", Targets: []string{"custom/m"}}}}, func(t *testing.T) []Connection {
			return []Connection{one(t)}
		}},
		"combo-name-is-alias": {RouteOptions{ModelAliases: []ChatAlias{{"work", "custom/m"}}, Combos: []routing.Combo{{Name: "work", Targets: []string{"custom/m"}}}}, func(t *testing.T) []Connection {
			return []Connection{one(t)}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			j, _ := routedJournal(t)
			if h, err := routedConnectionRoutes(j, transport, time.Second, tc.options.ModelAliases, make(chan struct{}, 8), nil, tc.options, tc.connections(t)...); err == nil || h != nil {
				t.Fatal("ambiguous routing snapshot accepted")
			}
		})
	}
}

func TestInactiveConnectionIsNeverAttempted(t *testing.T) {
	j, dir := routedJournal(t)
	transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) { return routedChatReply(host), nil }}
	h := routedServe(t, j, transport, RouteOptions{},
		routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, false),
		routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true))
	if w := routedPost(t, h, t.Context(), "custom/m", nil, false); w.Code != 200 || transport.count("a.invalid") != 0 || transport.count("b.invalid") != 1 {
		t.Fatal("inactive connection was attempted", w.Code)
	}
	only, err := GenericConnection("custom", "custom-c", []string{"solo"}, "https://c.invalid/v1", "key-c", codec.Chat, nil)
	if err != nil {
		t.Fatal(err)
	}
	only, err = only.Scheduled(1, false)
	if err != nil {
		t.Fatal(err)
	}
	h = routedServe(t, j, transport, RouteOptions{}, only)
	if w := routedPost(t, h, t.Context(), "custom/solo", nil, false); w.Code != 404 || len(routedIntents(t, dir)) != 1 {
		t.Fatal("inactive-only model must be unroutable", w.Code)
	}
}

func TestComboIsListedWithoutChangingModels(t *testing.T) {
	j, _ := routedJournal(t)
	transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) { return routedChatReply(host), nil }}
	h := routedServe(t, j, transport, RouteOptions{Combos: []routing.Combo{{Name: "combo/resilient", Targets: []string{"custom/m"}}}},
		routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/models", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `{"id":"combo/resilient","object":"model","owned_by":"combo"}`) ||
		!strings.Contains(w.Body.String(), `{"id":"custom/m","object":"model","owned_by":"custom"}`) {
		t.Fatal("combo or canonical model missing from the directory", w.Body.String())
	}
}

func TestFallbackStopsWhenTheNextReceiptCannotBeRecorded(t *testing.T) {
	j, dir := routedJournal(t)
	log := &secondIntentLog{Journal: j, failAt: 2}
	transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) {
		if host == "a.invalid" {
			return nil, dispatcher.ErrRejectedWithoutExecution
		}
		return routedChatReply(host), nil
	}}
	h, err := routedConnectionRoutes(log, transport, 2*time.Second, nil, make(chan struct{}, 8), nil, RouteOptions{},
		routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true),
		routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true))
	if err != nil {
		t.Fatal(err)
	}
	w := routedPost(t, h, t.Context(), "custom/m", nil, false)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "dispatch journal unavailable") || transport.count("b.invalid") != 0 {
		t.Fatal("an unrecordable next attempt must fail closed", w.Code, w.Body.String())
	}
	if classes := routedClasses(t, dir); len(classes) != 1 || classes[0] != attemptlog.RejectedWithoutExecution {
		t.Fatal("first attempt must keep its own durable class", classes)
	}
}

type secondIntentLog struct {
	*attemptlog.Journal
	mu      sync.Mutex
	intents int
	failAt  int
}

func (l *secondIntentLog) RecordIntent(in attemptlog.Intent) error {
	l.mu.Lock()
	l.intents++
	n := l.intents
	l.mu.Unlock()
	if n == l.failAt {
		return attemptlog.ErrUnavailable
	}
	return l.Journal.RecordIntent(in)
}

func TestEveryTargetUnsentReportsConfigurationFailure(t *testing.T) {
	j, dir := routedJournal(t)
	manager := testOAuthManager(t, "xai", func(context.Context, oauthconnection.Key) (oauthconnection.Record, error) {
		return oauthconnection.Record{}, errors.New("synthetic credential store failure")
	})
	first, err := XAIOAuth([]string{"grok-4"}, oauthconnection.Key{Provider: "xai", Account: "account-a", Connection: "slot-a"}, manager)
	if err != nil {
		t.Fatal(err)
	}
	second, err := XAIOAuth([]string{"grok-4"}, oauthconnection.Key{Provider: "xai", Account: "account-b", Connection: "slot-b"}, manager)
	if err != nil {
		t.Fatal(err)
	}
	first, err = first.Scheduled(1, true)
	if err != nil {
		t.Fatal(err)
	}
	second, err = second.Scheduled(2, true)
	if err != nil {
		t.Fatal(err)
	}
	transport := &routedTransport{calls: map[string]int{}, reply: func(string, *http.Request) (*http.Response, error) { t.Fatal("dispatched"); return nil, nil }}
	h := routedServe(t, j, transport, RouteOptions{}, first, second)
	w := routedPost(t, h, t.Context(), "xai/grok-4", nil, false)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "upstream configuration unavailable") {
		t.Fatal("exhausted unsent plan must report configuration failure", w.Code, w.Body.String())
	}
	classes := routedClasses(t, dir)
	if len(classes) != 2 || classes[0] != attemptlog.NotSent || classes[1] != attemptlog.NotSent {
		t.Fatal("each unsent attempt needs its own durable class", classes)
	}
}

func TestComboResolvesOnNativeProtocol(t *testing.T) {
	j, dir := routedJournal(t)
	transport := &routedTransport{calls: map[string]int{}, reply: func(host string, _ *http.Request) (*http.Response, error) {
		if host == "a.invalid" {
			return nil, dispatcher.ErrRejectedWithoutExecution
		}
		return routedChatReply(host), nil
	}}
	h := routedServe(t, j, transport, RouteOptions{Combos: []routing.Combo{{Name: "combo/resilient", Targets: []string{"custom/m"}}}},
		routedConn(t, "custom", "custom-a", "m", "a.invalid", "key-a", 1, true),
		routedConn(t, "custom", "custom-b", "m", "b.invalid", "key-b", 2, true))
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"combo/resilient","input":"hello","stream":false}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "from-b.invalid") {
		t.Fatal("combo did not resolve on the Responses endpoint", w.Code, w.Body.String())
	}
	if classes := routedClasses(t, dir); len(classes) != 2 || classes[0] != attemptlog.RejectedWithoutExecution || classes[1] != attemptlog.Executed {
		t.Fatal("wrong durable classes", classes)
	}
}

func TestManagedVolceRejectsRoutingOptions(t *testing.T) {
	j, _ := routedJournal(t)
	if _, err := ManagedVolceWithOptions("native-secret", j, RouteOptions{Combos: []routing.Combo{{Name: "combo/x", Targets: []string{"volceapi/kimi-k3"}}}}); err == nil {
		t.Fatal("managed VolceAPI accepted a combo")
	}
	if _, err := ManagedVolceWithOptions("native-secret", j, RouteOptions{Observe: func(routing.Summary) {}}); err == nil {
		t.Fatal("managed VolceAPI accepted an observer")
	}
}
