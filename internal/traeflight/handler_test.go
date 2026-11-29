package traeflight

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/oauthconnection"
	enterprise "github.com/codeasier/go-router/internal/traeenterprisewire"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const chat = `{"model":"m1","messages":[{"role":"developer","content":"private prompt"},{"role":"user","content":"hi"}]}`
const finite = "event: output\r\ndata: {\"response\":\"yes\",\"reasoning_content\":\"think\"}\r\n\r\nevent: token_usage\r\ndata: {\"completion_tokens\":2,\"prompt_tokens\":0}\r\n\r\nevent: done\r\ndata: {}\r\n\r\n"

func owner(lane string) Owner { return Owner{"org1", lane, "shared", "v1"} }
func token(t *testing.T, o Owner) oauthconnection.Secret {
	t.Helper()
	s, err := oauthconnection.NewSecret("fixture-" + o.Tenant + "-" + o.Provider + "-" + o.Connection + "-" + o.Generation)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func journal(t *testing.T) (*attemptlog.Journal, string) {
	t.Helper()
	path := t.TempDir()
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	j, err := attemptlog.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j, path
}
func handler(t *testing.T, o Owner, j *attemptlog.Journal, s Send) *Handler {
	t.Helper()
	h, err := New(o, "m1", func(context.Context) (Owner, error) { return o, nil }, func(context.Context, Owner) (Credential, error) { return Credential{o, token(t, o)}, nil }, s, j, time.Second*3)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func post(t *testing.T, url, data string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest("POST", url+"/v1/chat/completions", strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer untrusted")
	req.Header.Set("X-Host", "elsewhere.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b), resp.Header
}

func TestTwoLocalHTTPHopsAndBoundJournal(t *testing.T) {
	j, path := journal(t)
	ids := map[string]string{}
	for _, lane := range []string{"trae", enterprise.Provider} {
		t.Run(lane, func(t *testing.T) {
			o := owner(lane)
			var planned atomic.Int32
			var calls atomic.Int32
			sessions := make(chan string, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/api/agent/v3/llm_utils_chat" || r.Header.Get("Authorization") != token(t, o).Reveal() || r.Header.Get("X-Host") != "" || r.Method != "POST" {
					t.Error("wrong upstream scope")
				}
				var m map[string]any
				if json.NewDecoder(r.Body).Decode(&m) != nil {
					t.Error("bad body")
					return
				}
				if m["model"] != "m1" || m["config_name"] != "m1" || m["function"] != "solo_work_lite" || m["stream"] != true {
					t.Error("bad wire target")
				}
				msg := m["messages"].([]any)[0].(map[string]any)
				if msg["role"] != "system" || msg["content"].([]any)[0].(map[string]any)["text"] != "private prompt" {
					t.Error("bad text translation")
				}
				session, _ := m["session_id"].(string)
				sessions <- session
				if (lane == "trae" && session != "") || (lane == enterprise.Provider && len(session) != 36) {
					t.Error("bad session")
				}
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				_, _ = io.WriteString(w, finite)
			}))
			defer upstream.Close()
			h := handler(t, o, j, func(ctx context.Context, out Outbound, tok oauthconnection.Secret) (*http.Response, error) {
				planned.Add(1)
				url := "https://trae-api-cn.mchost.guru/api/agent/v3/llm_utils_chat"
				if lane == enterprise.Provider {
					url = enterprise.ChatURL
				}
				got, ok, err := j.Lookup(out.AttemptID)
				if err != nil || !ok || out.Owner != o || got.Intent.Provider != lane || got.Intent.BodyDigest != sha256.Sum256(out.Body) || out.URL != url {
					t.Error("unfenced or misrouted")
				}
				ids[lane] = got.Intent.ConnectionID
				req, err := http.NewRequestWithContext(ctx, "POST", upstream.URL+"/api/agent/v3/llm_utils_chat", bytes.NewReader(out.Body))
				if err != nil {
					return nil, err
				}
				req.Header.Set("Authorization", tok.Reveal()) // synthetic test dialect only
				return upstream.Client().Do(req)
			})
			server := httptest.NewServer(h)
			defer server.Close()
			status, b, heads := post(t, server.URL, chat)
			if status != 200 || !strings.Contains(heads.Get("Content-Type"), "application/json") {
				t.Fatalf("%d %s", status, b)
			}
			var obj struct {
				Choices []struct {
					Message map[string]any
					Finish  string `json:"finish_reason"`
				}
				Usage map[string]any
			}
			if json.Unmarshal([]byte(b), &obj) != nil || len(obj.Choices) != 1 || obj.Choices[0].Message["content"] != "yes" || obj.Choices[0].Message["reasoning_content"] != "think" || obj.Choices[0].Finish != "stop" || obj.Usage["completion_tokens"] != float64(2) || obj.Usage["prompt_tokens"] != float64(0) || obj.Usage["total_tokens"] != nil {
				t.Fatal(b)
			}
			status, b, heads = post(t, server.URL, strings.Replace(chat, `"model"`, `"stream":true,"model"`, 1))
			if status != 200 || heads.Get("Content-Type") != "text/event-stream" || !strings.Contains(b, `"object":"chat.completion.chunk"`) || !strings.Contains(b, `"role":"assistant"`) || !strings.Contains(b, `"prompt_tokens":0`) || !strings.HasSuffix(b, "data: [DONE]\n\n") {
				t.Fatal(b)
			}
			if a, b := <-sessions, <-sessions; lane == enterprise.Provider && a == b {
				t.Fatal("reused enterprise session")
			}
			if planned.Load() != 2 || calls.Load() != 2 {
				t.Fatal("retry")
			}
		})
	}
	if ids["trae"] == ids[enterprise.Provider] {
		t.Fatal("cross-lane journal")
	}
	b, e := os.ReadFile(path + "/dispatch-intents.v1")
	if e != nil || bytes.Contains(b, []byte("private prompt")) || bytes.Contains(b, []byte("fixture-")) {
		t.Fatal("journal contains private data or missing")
	}
}

func response(status int, s string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(s))}
}

func TestInputAndOwnerFences(t *testing.T) {
	j, _ := journal(t)
	o := owner("trae")
	var calls atomic.Int32
	h := handler(t, o, j, func(context.Context, Outbound, oauthconnection.Secret) (*http.Response, error) {
		calls.Add(1)
		return response(200, finite), nil
	})
	for _, field := range []string{"Tenant", "Provider", "Connection", "Generation"} {
		wrong := o
		switch field {
		case "Tenant":
			wrong.Tenant = "org2"
		case "Provider":
			wrong.Provider = enterprise.Provider
		case "Connection":
			wrong.Connection = "other"
		case "Generation":
			wrong.Generation = "v2"
		}
		t.Run(field, func(t *testing.T) {
			cp := *h
			cp.identify = func(context.Context) (Owner, error) { return wrong, nil }
			cp.lookup = func(context.Context, Owner) (Credential, error) {
				t.Fatal("looked up another principal")
				return Credential{}, nil
			}
			a := httptest.NewServer(&cp)
			s, _, _ := post(t, a.URL, chat)
			a.Close()
			if s != 403 {
				t.Fatal(s)
			}
			cp = *h
			cp.lookup = func(context.Context, Owner) (Credential, error) { return Credential{wrong, token(t, wrong)}, nil }
			a = httptest.NewServer(&cp)
			s, _, _ = post(t, a.URL, chat)
			a.Close()
			if s != 503 {
				t.Fatal(s)
			}
		})
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	for _, req := range []string{
		strings.Replace(chat, "m1", "m2", 1), strings.Replace(chat, `"model"`, `"session_id":"forged","model"`, 1),
		strings.Replace(chat, `"model"`, `"url":"https://wrong.example","model"`, 1),
		strings.Replace(chat, `"model"`, `"tools":[{}],"model"`, 1),
		strings.Replace(chat, `"content":"hi"`, `"content":[{"type":"image_url"}]`, 1),
		strings.Replace(chat, `"model"`, `"model":"m2","model"`, 1),
	} {
		s, _, _ := post(t, srv.URL, req)
		if s != 400 {
			t.Fatal(s, req)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("unexpected dispatch")
	}
}

func TestBoundedFailureNoRetry(t *testing.T) {
	for _, lane := range []string{"trae", enterprise.Provider} {
		for _, tc := range []struct {
			name    string
			status  int
			wire    string
			client  int
			stream  bool
			warning bool
		}{
			{"early", 200, "event: error\ndata: {\"code\":4017,\"message\":\"private-fixture\"}\n\n", 429, true, false},
			{"late", 200, "event: output\ndata: {\"response\":\"x\"}\n\nevent: error\ndata: {\"code\":4008,\"message\":\"private-fixture\"}\n\n", 200, true, true},
			{"eof", 200, "event: output\ndata: {\"response\":\"x\"}\n\n", 502, false, false},
			{"invalid", 200, "event: error\ndata: broken\n\n", 502, false, false},
			{"tool", 200, "event: output\ndata: {\"tool_calls\":[{\"index\":0}]}\n\n", 502, false, false},
			{"redirect", 302, "private-fixture", 502, false, false}, {"forbidden", 403, "private-fixture", 401, false, false},
			{"limit", 200, "data: " + strings.Repeat("x", maxEvent+4) + "\n\n", 502, false, false},
			{"unknownUsage", 200, "event: done\ndata: {}\n\n", 200, false, false},
		} {
			t.Run(lane+"/"+tc.name, func(t *testing.T) {
				j, _ := journal(t)
				var n atomic.Int32
				h := handler(t, owner(lane), j, func(context.Context, Outbound, oauthconnection.Secret) (*http.Response, error) {
					n.Add(1)
					return response(tc.status, tc.wire), nil
				})
				srv := httptest.NewServer(h)
				defer srv.Close()
				request := chat
				if tc.stream {
					request = strings.Replace(chat, `"model"`, `"stream":true,"model"`, 1)
				}
				status, b, _ := post(t, srv.URL, request)
				if n.Load() != 1 || status != tc.client || strings.Contains(b, "private-fixture") || strings.Contains(b, "[DONE]") || tc.warning && !strings.Contains(b, `"error"`) || tc.name == "unknownUsage" && strings.Contains(b, `"usage"`) {
					t.Fatal(status, b)
				}
			})
		}
	}
}

type closeSignal struct {
	io.ReadCloser
	done chan struct{}
}

func (c *closeSignal) Close() error { err := c.ReadCloser.Close(); close(c.done); return err }

func TestCancellationClosesUpstream(t *testing.T) {
	j, _ := journal(t)
	o := owner("trae")
	start := make(chan struct{})
	closed := make(chan struct{})
	var calls atomic.Int32
	h := handler(t, o, j, func(ctx context.Context, out Outbound, tok oauthconnection.Secret) (*http.Response, error) {
		calls.Add(1)
		r, w := io.Pipe()
		go func() {
			_, _ = w.Write([]byte("event: output\n"))
			close(start)
			// Block on the next read of the pipe until the handler closes it.
			<-closed
			_ = w.Close()
		}()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: &closeSignal{r, closed}}, nil
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/chat/completions", strings.NewReader(chat))
	req.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, _ := srv.Client().Do(req)
		if res != nil {
			res.Body.Close()
		}
	}()
	<-start
	cancel()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream body did not close")
	}
	<-done
	if calls.Load() != 1 {
		t.Fatal("retry")
	}
}
func TestJournalAndTransportFailure(t *testing.T) {
	for _, fenced := range []bool{true, false} {
		t.Run(fmt.Sprint(fenced), func(t *testing.T) {
			j, _ := journal(t)
			var n atomic.Int32
			h := handler(t, owner("trae"), j, func(context.Context, Outbound, oauthconnection.Secret) (*http.Response, error) {
				n.Add(1)
				return nil, errors.New("private-fixture")
			})
			if fenced {
				j.Close()
			}
			srv := httptest.NewServer(h)
			defer srv.Close()
			s, b, _ := post(t, srv.URL, chat)
			if strings.Contains(b, "private-fixture") || fenced && (s != 503 || n.Load() != 0) || !fenced && (s != 502 || n.Load() != 1) {
				t.Fatal(s, b)
			}
		})
	}
}
