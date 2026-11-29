package antigravityimage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

func TestReferenceTLSAndDurableIntent(t *testing.T) {
	for _, v := range vectors(t) {
		if !strings.HasPrefix(v.Label, "refs-") {
			continue
		}
		t.Run(v.Label, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "POST" || r.URL.Path != "/fixture/"+v.Target || r.Header.Get("Authorization") != "" || r.Header.Get("X-Private") != "" {
					t.Error("unbound target or forwarded client headers")
				}
				got, e := io.ReadAll(r.Body)
				if e != nil {
					t.Error(e)
					return
				}
				sameJSON(t, v.Body, got)
				_, _ = w.Write(v.Frame)
			}))
			defer upstream.Close()
			dir, j := journal(t)
			receipts := make(chan Receipt, 1)
			h, e := New("fixture", j, fixtureExchange(upstream), func(r Receipt) { receipts <- r })
			if e != nil {
				t.Fatal(e)
			}
			front := httptest.NewServer(h)
			defer front.Close()
			resp, body := checkLocalClient(t, front.Client(), front.URL+"/v1/images/generations", string(v.Input))
			if resp.StatusCode != 200 || calls.Load() != 1 {
				t.Fatal(resp.StatusCode, calls.Load())
			}
			var result map[string]json.RawMessage
			if json.Unmarshal(body, &result) != nil || len(result) != 2 || result["created"] == nil {
				t.Fatal("bad result")
			}
			sameJSON(t, result["data"], []byte(`[{"b64_json":"`+v.Expected[0]+`"}]`))
			select {
			case r := <-receipts:
				rec, found, err := j.Lookup(r.AttemptID)
				target, canonical, _ := prepare(v.Input)
				if r.Written != 1 || r.Observed != 1 || !found || err != nil || rec.Intent.BodyDigest != sha256.Sum256(append([]byte(target+"\x00"), canonical...)) {
					t.Fatal("wrong output or intent")
				}
			case <-time.After(time.Second):
				t.Fatal("missing receipt")
			}
			raw, e := os.ReadFile(dir + "/dispatch-intents.v1")
			if e != nil || bytes.Contains(raw, []byte("iVBORw0KGgo")) || bytes.Contains(raw, []byte("reference is before text")) || bytes.Contains(raw, []byte("synthetic-client-test")) {
				t.Fatal("payload in journal or unavailable journal", e)
			}
		})
	}
}

func paddedPNG(t *testing.T, original []byte, n int) string {
	t.Helper()
	const split = 33 // PNG magic and one IHDR chunk.
	// A valid ancillary chunk lets a tiny image exercise the exact byte limits.
	payload := bytes.Repeat([]byte{'b'}, n-len(original)-12)
	copy(payload, []byte("Comment\x00"))
	var b bytes.Buffer
	b.Write(original[:split])
	_ = binary.Write(&b, binary.BigEndian, uint32(len(payload)))
	b.WriteString("tEXt")
	b.Write(payload)
	_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(b.Bytes()[split+4:]))
	b.Write(original[split:])
	if b.Len() != n {
		t.Fatal("test size")
	}
	return referencePrefix + base64.StdEncoding.EncodeToString(b.Bytes())
}
func dimensionPNG(t *testing.T, w, h int) string {
	t.Helper()
	var b bytes.Buffer
	if e := png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))); e != nil {
		t.Fatal(e)
	}
	return referencePrefix + base64.StdEncoding.EncodeToString(b.Bytes())
}
func refRequest(t *testing.T, items ...string) string {
	t.Helper()
	b, e := json.Marshal(map[string]any{"model": PublicModel, "prompt": "references", "reference_images": items})
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}

func TestReferenceLimitsAndInvalidNeverDispatch(t *testing.T) {
	v := vectors(t)[0]
	base := `{"model":"` + PublicModel + `","prompt":"p","reference_images":`
	closedJSON := func(s string) string { return base + s + "}" }
	raw, e := base64.StdEncoding.DecodeString(v.Expected[0])
	if e != nil {
		t.Fatal(e)
	}
	small := referencePrefix + v.Expected[0]
	p96 := paddedPNG(t, raw, maxReferenceBytes)
	hugeSide := dimensionPNG(t, 1025, 1)
	maxSide := dimensionPNG(t, 1024, 1024)
	cases := map[string]string{
		"remote URL":                     refRequest(t, "https://invalid.example/file.png"),
		"local path":                     refRequest(t, "/tmp/private.png"),
		"file URI":                       refRequest(t, "file:///tmp/private.png"),
		"URI mime false":                 refRequest(t, strings.Replace(small, "image/png", "image/jpeg", 1)),
		"bad payload":                    refRequest(t, referencePrefix+"NOPE"),
		"bad base64":                     refRequest(t, small+"\n"),
		"trailing data":                  refRequest(t, referencePrefix+base64.StdEncoding.EncodeToString(append(append([]byte(nil), raw...), 0))),
		"uri parameters":                 refRequest(t, strings.Replace(small, ";base64,", ";charset=UTF-8;base64,", 1)),
		"small raw ignored by reference": refRequest(t, v.Expected[0]),
		"url-bearing wrapper":            closedJSON(`{"image_url":{"url":"https://invalid.example/file.png"}}`),
		"duplicate wrapper key":          closedJSON(`{"b64_json":"` + small + `","b64_json":"` + small + `"}`),
		"wrong wrapper field":            closedJSON(`{"data":"` + small + `"}`),
		"null item":                      closedJSON(`[null]`),
		"list instead of member":         closedJSON(`[["` + small + `"]]`),
		"empty array":                    closedJSON(`[]`),
		"invalid later alias":            strings.TrimSuffix(refRequest(t, small), "}") + `,"image":"https://invalid.example"}`,
		"five references":                refRequest(t, small, small, small, small, small),
		"diameter exceeded":              refRequest(t, hugeSide),
		"total pixel limit":              refRequest(t, maxSide, maxSide, maxSide),
		"over per-image bytes":           refRequest(t, paddedPNG(t, raw, maxReferenceBytes+1)),
		"over aggregate bytes":           refRequest(t, p96, p96, small),
		"oversized text-only":            `{"model":"` + PublicModel + `","prompt":"p"` + strings.Repeat(" ", maxRequest) + `}`,
		"oversized wire body":            strings.Repeat(" ", maxReferenceRequest+1),
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			h := newFlight("fixture", func(attemptlog.Intent) error { t.Fatal("invalid request was recorded"); return nil }, func(context.Context, string, []byte) (io.ReadCloser, error) {
				t.Fatal("invalid request dispatched")
				return nil, nil
			}, func(Receipt) { t.Fatal("invalid request counted") }, time.Second)
			w := call(h, "/v1/images/generations", input)
			if w.Code != 400 || strings.Contains(w.Body.String(), "invalid.example") {
				t.Fatal(w.Code, w.Body)
			}
		})
	}
	for name, input := range map[string]string{
		"exact byte limits": refRequest(t, p96, p96),
		"exact pixel limit": refRequest(t, maxSide, maxSide),
	} {
		t.Run(name, func(t *testing.T) {
			records, calls := 0, 0
			h := newFlight("fixture", func(attemptlog.Intent) error { records++; return nil }, func(context.Context, string, []byte) (io.ReadCloser, error) {
				calls++
				return io.NopCloser(bytes.NewReader(v.Frame)), nil
			}, nil, time.Second)
			if w := call(h, "/v1/images/generations", input); w.Code != 200 || records != 1 || calls != 1 {
				t.Fatal(w.Code, records, calls)
			}
		})
	}
}
