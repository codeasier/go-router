package antigravityimage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

type vector struct {
	Input, Body, Frame json.RawMessage
	Target, Label      string
	Expected           []string
	Visibility         []bool
}

type intentFunc func(attemptlog.Intent) error

func (f intentFunc) RecordIntent(in attemptlog.Intent) error        { return f(in) }
func (f intentFunc) RecordOutcome(string, attemptlog.Outcome) error { return nil }
func newFlight(connection string, record func(attemptlog.Intent) error, exchange Exchange, observe func(Receipt), timeout time.Duration) http.Handler {
	return flightWithLog(connection, intentFunc(record), exchange, observe, timeout)
}

func vectors(t *testing.T) []vector {
	t.Helper()
	b, e := os.ReadFile("testdata/oracle.json")
	var v []vector
	if e != nil || json.Unmarshal(b, &v) != nil || len(v) != 23 {
		t.Fatal("oracle")
	}
	return v
}

// The reference adapter returns every inline image. Explicit visibility
// flags document where the local safety policy intentionally differs.
func (v vector) visible(t *testing.T) []string {
	t.Helper()
	if v.Visibility == nil {
		return v.Expected
	}
	if len(v.Expected) != len(v.Visibility) {
		t.Fatal("pinned oracle did not project all PNGs")
	}
	var out []string
	for i, show := range v.Visibility {
		if show {
			out = append(out, v.Expected[i])
		}
	}
	return out
}

func sameJSON(t *testing.T, a, b []byte) {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil || !reflect.DeepEqual(x, y) {
		t.Fatalf("different JSON: %s / %s", a, b)
	}
}
func TestFixedImageAdapter(t *testing.T) {
	for i, v := range vectors(t) {
		name := v.Label
		if name == "" {
			name = fmt.Sprint(i)
		}
		t.Run(name, func(t *testing.T) {
			m, b, e := prepare(v.Input)
			if e != nil || m != v.Target {
				t.Fatal(m, e)
			}
			sameJSON(t, b, v.Body)
			want := v.visible(t)
			images, e := project(v.Frame)
			if len(want) == 0 {
				if e == nil || len(images) != 0 {
					t.Fatal("hidden-only frame produced a result")
				}
				return
			}
			if e != nil || len(images) != len(want) {
				t.Fatal(e)
			}
			for i, img := range images {
				if base64.StdEncoding.EncodeToString(img) != want[i] {
					t.Fatal("output not exact")
				}
			}
		})
	}
}
func journal(t *testing.T) (string, *attemptlog.Journal) {
	t.Helper()
	d := t.TempDir()
	if os.Chmod(d, 0700) != nil {
		t.Fatal("chmod")
	}
	j, e := attemptlog.Create(d)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = j.Close() })
	return d, j
}
func checkLocalClient(t *testing.T, c *http.Client, path, body string) (*http.Response, []byte) {
	t.Helper()
	req, e := http.NewRequest("POST", path, strings.NewReader(body))
	if e != nil {
		t.Fatal(e)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer synthetic-client-test")
	req.Header.Set("X-Private", "synthetic")
	resp, e := c.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(resp.Body)
	if e != nil {
		t.Fatal(e)
	}
	return resp, b
}

// The single fixture target is fixed before the public request exists.
// RoundTrip does not follow redirects. No factory for vendor URLs exists.
func fixtureExchange(server *httptest.Server) Exchange {
	return func(ctx context.Context, m string, b []byte) (io.ReadCloser, error) {
		req, e := http.NewRequestWithContext(ctx, "POST", server.URL+"/fixture/"+m, bytes.NewReader(b))
		if e != nil {
			return nil, e
		}
		req.GetBody = nil
		req.Header.Set("Content-Type", "application/json")
		res, e := server.Client().Transport.RoundTrip(req)
		if e != nil {
			return nil, e
		}
		if res.StatusCode != 200 {
			_ = res.Body.Close()
			return nil, errors.New("fixture exchange failed")
		}
		return res.Body, nil
	}
}
func TestLoopbackTLSFlow(t *testing.T) {
	v := vectors(t)[3]
	var count atomic.Int64
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.Method != "POST" || r.URL.Path != "/fixture/"+v.Target || r.Header.Get("Authorization") != "" || r.Header.Get("X-Private") != "" {
			t.Error("bad target/headers")
		}
		raw, e := io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
			return
		}
		sameJSON(t, raw, v.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(v.Frame)
	}))
	defer upstream.Close()
	dir, j := journal(t)
	receipts := make(chan Receipt, 2)
	h, e := New("media-fixture", j, fixtureExchange(upstream), func(r Receipt) { receipts <- r })
	if e != nil {
		t.Fatal(e)
	}
	front := httptest.NewServer(h)
	defer front.Close()
	ids := []string{}
	for i, suffix := range []string{"", "?response_format=binary"} {
		resp, b := checkLocalClient(t, front.Client(), front.URL+"/v1/images/generations"+suffix, string(v.Input))
		if resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, b)
		}
		if i == 0 {
			var reply struct {
				Created int64 `json:"created"`
				Data    []struct {
					B64 string `json:"b64_json"`
				} `json:"data"`
			}
			if json.Unmarshal(b, &reply) != nil || reply.Created <= 0 || len(reply.Data) != 2 || reply.Data[0].B64 != v.Expected[0] || reply.Data[1].B64 != v.Expected[1] || bytes.Contains(b, []byte("usage")) {
				t.Fatal("json not exact")
			}
		} else if base64.StdEncoding.EncodeToString(b) != v.Expected[0] || resp.Header.Get("Content-Type") != "image/png" {
			t.Fatal("binary not exact")
		}
		r := <-receipts
		if r.Observed != 2 || r.Written != 2-i || len(r.AttemptID) != 32 {
			t.Fatal(r)
		}
		ids = append(ids, r.AttemptID)
	}
	if count.Load() != 2 || ids[0] == ids[1] {
		t.Fatal("wrong attempts")
	}
	front.Close()
	_ = j.Close()
	restored, e := attemptlog.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer restored.Close()
	m, b, _ := prepare(v.Input)
	digest := sha256.Sum256(append([]byte(m+"\x00"), b...))
	for _, id := range ids {
		r, ok, e := restored.Lookup(id)
		if !ok || e != nil || r.Intent.Operation != "image.generate" || r.Intent.Provider != "antigravity" || r.Intent.Model != PublicModel || r.Intent.BodyDigest != digest {
			t.Fatal(r, ok, e)
		}
	}
}
func call(h http.Handler, target, b string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", target, strings.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func TestRefuseBeforeRecord(t *testing.T) {
	_, j := journal(t)
	calls := 0
	h, _ := New("fixture", j, func(context.Context, string, []byte) (io.ReadCloser, error) { calls++; return nil, nil }, nil)
	valid := `{"model":"` + PublicModel + `","prompt":"ok"}`
	for _, s := range []string{`{"model":"x","prompt":"ok"}`, `{"model":"` + PublicModel + `","prompt":"wrong","prompt":"ok"}`, strings.Replace(valid, `"prompt"`, `"Prompt"`, 1), strings.Replace(valid, "ok", strings.Repeat("x", maxRequest), 1), `{}`, strings.Replace(valid, `"ok"`, `null`, 1)} {
		if call(h, "/v1/images/generations", s).Code != 400 {
			t.Fatal("bad input accepted")
		}
	}
	for _, extra := range []string{`"n":2`, `"size":"999x999"`, `"aspect_ratio":"00:00"`, `"images":["https://invalid.example/"]`, `"url":"http://localhost"`, `"response_format":"url"`, `"stream":true`, `"model":"x"`} {
		if call(h, "/v1/images/generations", strings.TrimSuffix(valid, "}")+","+extra+"}").Code != 400 {
			t.Fatal(extra)
		}
	}
	for _, path := range []string{"/v1/images/edits", "/v1/images/tasks", "/v1/images/generations?url=x", "/v1/images/generations?response_format=binary&response_format=binary"} {
		if call(h, path, valid).Code < 400 {
			t.Fatal(path)
		}
	}
	if calls != 0 {
		t.Fatal(calls)
	}
}

type closed struct {
	io.Reader
	n atomic.Int32
}

func (c *closed) Close() error { c.n.Add(1); return nil }
func TestRejectInvalidImagesCloseOnce(t *testing.T) {
	v := vectors(t)[1]
	b64 := v.Expected[0]
	mk := func(x string) string { return `{"candidates":[{"content":{"parts":[` + x + `]}}]}` }
	in := func(m, b string) string { return `{"inlineData":{"mimeType":"` + m + `","data":"` + b + `"}}` }
	raw, _ := base64.StdEncoding.DecodeString(b64)
	for _, frame := range []string{"", strings.Repeat(" ", maxReply+1), mk(""), mk(`{"text":"empty"}`), mk(`{"fileData":{"fileUri":"https://invalid.test/x"}}`), mk(in("image/png", "not-base64!")), mk(in("image/png", base64.StdEncoding.EncodeToString(raw[:24]))), mk(in("image/png", base64.StdEncoding.EncodeToString(append(raw, 1)))), mk(in("image/jpeg", b64)), mk(strings.Repeat(in("image/png", b64)+",", 4) + in("image/png", b64)), strings.Replace(string(v.Frame), `"STOP"`, `"SAFETY"`, 1), `{"error":{},"response":` + mk(in("image/png", b64)) + "}", `{"candidates":[],"candidates":[]}`} {
		seen := 0
		r := &closed{Reader: strings.NewReader(frame)}
		h := newFlight("fixture", func(attemptlog.Intent) error { return nil }, func(context.Context, string, []byte) (io.ReadCloser, error) { seen++; return r, nil }, func(Receipt) { t.Fatal("false success") }, time.Second)
		w := call(h, "/v1/images/generations", string(v.Input))
		if seen != 1 || r.n.Load() != 1 || w.Code != 502 || w.Body.Len() > 96 {
			t.Fatalf("invalid response: seen=%d closed=%d code=%d bytes=%d", seen, r.n.Load(), w.Code, w.Body.Len())
		}
	}
}
func TestNoRedirectReplay(t *testing.T) {
	var hits, dstHits atomic.Int32
	dst := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dstHits.Add(1) }))
	defer dst.Close()
	src := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); http.Redirect(w, r, dst.URL, 307) }))
	defer src.Close()
	_, j := journal(t)
	h, _ := New("fixture", j, fixtureExchange(src), nil)
	v := vectors(t)[0]
	w := call(h, "/v1/images/generations", string(v.Input))
	if hits.Load() != 1 || dstHits.Load() != 0 || w.Code != 502 {
		t.Fatal(hits.Load(), dstHits.Load(), w.Code)
	}
}
func TestClientCancelReleasesUpstream(t *testing.T) {
	rows := vectors(t)
	t.Run("without-reference", func(t *testing.T) { cancelFixture(t, rows[0]) })
	for _, v := range rows {
		if v.Label == "refs-all-fields" {
			t.Run("with-references", func(t *testing.T) { cancelFixture(t, v) })
			return
		}
	}
	t.Fatal("missing reference fixture")
}

func cancelFixture(t *testing.T, v vector) {
	t.Helper()
	entered, done := make(chan struct{}), make(chan struct{})
	var hits atomic.Int32
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		got, e := io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
			return
		}
		sameJSON(t, got, v.Body)
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		close(entered)
		<-r.Context().Done()
		close(done)
	}))
	defer s.Close()
	_, j := journal(t)
	h, _ := New("fixture", j, fixtureExchange(s), func(Receipt) { t.Error("false delivery") })
	front := httptest.NewServer(h)
	defer front.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", front.URL+"/v1/images/generations", bytes.NewReader(v.Input))
	req.Header.Set("Content-Type", "application/json")
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		if res, _ := front.Client().Do(req); res != nil {
			_ = res.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("not dispatched")
	}
	cancel()
	for _, ch := range []chan struct{}{done, clientDone} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("resources not released")
		}
	}
	if hits.Load() != 1 {
		t.Fatal(hits.Load())
	}
}
func TestJournalRejectsBeforeExchange(t *testing.T) {
	v := vectors(t)[0]
	h := newFlight("fixture", func(attemptlog.Intent) error { return errors.New("unavailable") }, func(context.Context, string, []byte) (io.ReadCloser, error) { t.Fatal("dispatched"); return nil, nil }, nil, time.Second)
	if call(h, "/v1/images/generations", string(v.Input)).Code != 503 {
		t.Fatal("journal gate")
	}
}

type shortWriter struct{ *httptest.ResponseRecorder }

func (w shortWriter) Write(b []byte) (int, error) { return len(b) / 2, io.ErrClosedPipe }
func TestPartialWriteIsNotDelivered(t *testing.T) {
	v := vectors(t)[1]
	var receipt Receipt
	h := newFlight("fixture", func(attemptlog.Intent) error { return nil }, func(context.Context, string, []byte) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(v.Frame)), nil
	}, func(r Receipt) { receipt = r }, time.Second)
	req := httptest.NewRequest("POST", "/v1/images/generations", bytes.NewReader(v.Input))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(shortWriter{httptest.NewRecorder()}, req)
	if receipt.Observed != 2 || receipt.Written != 0 {
		t.Fatal(receipt)
	}
}
func TestDeadlineClosesStalledReader(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	var dispatch atomic.Int32
	h := newFlight("fixture", func(attemptlog.Intent) error { return nil }, func(context.Context, string, []byte) (io.ReadCloser, error) { dispatch.Add(1); return reader, nil }, nil, 50*time.Millisecond)
	v := vectors(t)[0]
	w := call(h, "/v1/images/generations", string(v.Input))
	if w.Code != 502 || dispatch.Load() != 1 {
		t.Fatal(w.Code, dispatch.Load())
	}
}
func TestConcurrencyBoundAndRecovery(t *testing.T) {
	v := vectors(t)[0]
	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	done := make(chan struct{}, 2)
	h := newFlight("fixture", func(attemptlog.Intent) error { return nil }, func(ctx context.Context, _ string, _ []byte) (io.ReadCloser, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return io.NopCloser(bytes.NewReader(v.Frame)), nil
	}, nil, 3*time.Second)
	for i := 0; i < 2; i++ {
		go func() {
			if w := call(h, "/v1/images/generations", string(v.Input)); w.Code != 200 {
				t.Errorf("admitted: %d", w.Code)
			}
			done <- struct{}{}
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("not entered")
		}
	}
	if w := call(h, "/v1/images/generations", string(v.Input)); w.Code != 503 {
		t.Fatal("did not limit concurrent image decodes", w.Code)
	}
	close(release)
	<-done
	<-done
	if w := call(h, "/v1/images/generations", string(v.Input)); w.Code != 200 {
		t.Fatal("slot not returned", w.Code)
	}
}

func TestLoopbackTLSDiscardThoughtMetadata(t *testing.T) {
	count := 0
	for _, v := range vectors(t) {
		if !strings.Contains(v.Label, "thought") && !strings.Contains(v.Label, "hidden") && !strings.Contains(v.Label, "signed-image") {
			continue
		}
		count++
		t.Run(v.Label, func(t *testing.T) {
			var hits atomic.Int32
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.URL.Path != "/fixture/"+v.Target {
					t.Error("wrong target")
				}
				b, e := io.ReadAll(r.Body)
				if e != nil {
					t.Error(e)
					return
				}
				sameJSON(t, b, v.Body)
				_, _ = w.Write(v.Frame)
			}))
			defer upstream.Close()
			dir, j := journal(t)
			receipts := make(chan Receipt, 2)
			h, e := New("media-fixture", j, fixtureExchange(upstream), func(r Receipt) { receipts <- r })
			if e != nil {
				t.Fatal(e)
			}
			frontend := httptest.NewServer(h)
			defer frontend.Close()
			want := v.visible(t)
			for _, q := range []string{"", "?response_format=binary"} {
				resp, b := checkLocalClient(t, frontend.Client(), frontend.URL+"/v1/images/generations"+q, string(v.Input))
				if len(want) == 0 {
					if resp.StatusCode != 502 || resp.Header.Get("Content-Type") != "application/json" {
						t.Fatal("hidden-only frame was delivered", resp.StatusCode)
					}
					sameJSON(t, b, []byte(`{"error":{"message":"image request could not be completed"}}`))
					continue
				}
				if resp.StatusCode != 200 {
					t.Fatalf("not a success: %d %s", resp.StatusCode, b)
				}
				if len(want) != 1 {
					t.Fatal("wrong visible vector count")
				}
				if q == "" {
					var out map[string]json.RawMessage
					if e := json.Unmarshal(b, &out); e != nil || len(out) != 2 || out["created"] == nil {
						t.Fatalf("unexpected output: %s", b)
					}
					sameJSON(t, out["data"], []byte(`[{"b64_json":"`+want[0]+`"}]`))
				} else if base64.StdEncoding.EncodeToString(b) != want[0] {
					t.Fatal("wrong delivered PNG")
				}
				r := <-receipts
				if r.Observed != 1 || r.Written != 1 {
					t.Fatal(r)
				}
			}
			select {
			case r := <-receipts:
				t.Fatal("unexpected counted output", r)
			default:
			}
			raw, e := os.ReadFile(dir + "/dispatch-intents.v1")
			if e != nil {
				t.Fatal(e)
			}
			for _, marker := range append([]string{"thought", "c3ludGhldGljLWZpeHR1cmUtc2ln", "dGV4dC1zaWc="}, v.Expected...) {
				if bytes.Contains(raw, []byte(marker)) {
					t.Fatal("metadata or image was persisted")
				}
			}
			if hits.Load() != 2 {
				t.Fatal("request was repeated")
			}
		})
	}
	if count != 8 {
		t.Fatal("thought fixtures incomplete")
	}
}

func TestRejectMalformedThoughtMetadataFailClosed(t *testing.T) {
	v := vectors(t)[0]
	pngPart := `"inlineData":{"mimeType":"image/png","data":"` + v.Expected[0] + `"}`
	wrap := func(p string) string { return `{"candidates":[{"content":{"parts":[` + p + `]}}]}` }
	for name, parts := range map[string]string{
		"string thought":                 `{"text":"x","thought":"true"},{` + pngPart + `}`,
		"null thought":                   `{"text":"x","thought":null},{` + pngPart + `}`,
		"numeric thought":                `{"text":"x","thought":1},{` + pngPart + `}`,
		"unsigned hidden image only":     `{` + pngPart + `,"thought":true}`,
		"hidden image invalid PNG":       `{"inlineData":{"mimeType":"image/png","data":"QQ=="},"thought":true},{` + pngPart + `}`,
		"hidden image wrong mime":        `{` + strings.Replace(pngPart, "image/png", "image/jpeg", 1) + `,"thought":true},{` + pngPart + `}`,
		"hidden image over encoded cap":  `{"inlineData":{"mimeType":"image/png","data":"` + strings.Repeat("A", (3<<20)+4) + `"},"thought":true},{` + pngPart + `}`,
		"hidden images share decode cap": strings.Repeat(`{`+pngPart+`,"thought":true},`, 4) + `{` + pngPart + `}`,
		"hidden additional URL":          `{` + pngPart + `,"thought":true,"url":"https://invalid.example/file"},{` + pngPart + `}`,
		"hidden additional file":         `{` + pngPart + `,"thought":true,"fileData":{"fileUri":"https://invalid.example/file"}},{` + pngPart + `}`,
		"hidden mixed payloads":          `{` + pngPart + `,"thought":true,"text":"x"},{` + pngPart + `}`,
		"image thought wrong type":       `{` + pngPart + `,"thought":"false"}`,
		"signature object":               `{` + pngPart + `,"thoughtSignature":{}}`,
		"signature null":                 `{` + pngPart + `,"thoughtSignature":null}`,
		"signature empty":                `{` + pngPart + `,"thoughtSignature":""}`,
		"duplicate signature":            `{` + pngPart + `,"thoughtSignature":"1","thoughtSignature":"2"}`,
		"case alias":                     `{` + pngPart + `,"ThoughtSignature":"sig"}`,
		"signature over cap":             `{` + pngPart + `,"thoughtSignature":"` + strings.Repeat("A", maxThoughtSignature+1) + `"}`,
		"two payloads":                   `{` + pngPart + `,"thoughtSignature":"sig","text":"x"}`,
		"additional URL":                 `{` + pngPart + `,"thoughtSignature":"sig","url":"https://invalid.example/file"}`,
		"additional file":                `{` + pngPart + `,"thoughtSignature":"sig","fileData":{"fileUri":"https://invalid.example/file"}}`,
		"signature without content":      `{"thoughtSignature":"sig"},{` + pngPart + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			frames := &closed{Reader: strings.NewReader(wrap(parts))}
			h := newFlight("fixture", func(attemptlog.Intent) error { return nil }, func(context.Context, string, []byte) (io.ReadCloser, error) { return frames, nil }, func(Receipt) { t.Error("failure counted as successful") }, time.Second)
			w := call(h, "/v1/images/generations", string(v.Input))
			if w.Code != 502 || frames.n.Load() != 1 || strings.Contains(w.Body.String(), "invalid.example") {
				t.Fatalf("code=%d closed=%d unexpected output=%s", w.Code, frames.n.Load(), w.Body)
			}
		})
	}
	if got, e := project([]byte(wrap(`{` + pngPart + `,"thoughtSignature":"` + strings.Repeat("A", maxThoughtSignature) + `"}`))); e != nil || len(got) != 1 {
		t.Fatal("size exactly at cap", e)
	}
}
