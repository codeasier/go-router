package antigravitywire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestReferenceQuotaHints(t *testing.T) {
	f, err := os.Open("testdata/quota.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 123000000, time.UTC)
	scan := bufio.NewScanner(f)
	seen := make(map[string]bool)
	for scan.Scan() {
		var row struct {
			Name     string
			Status   int
			Body     string
			Rejected bool
			Reset    int64
		}
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		if row.Name == "" || seen[row.Name] {
			t.Fatalf("missing or duplicate fixture name: %q", row.Name)
		}
		seen[row.Name] = true
		t.Run(row.Name, func(t *testing.T) {
			want := QuotaHint{RequestRejected: row.Rejected}
			if row.Reset != 0 {
				want.ResetAt = time.UnixMilli(row.Reset).UTC()
			}
			if got := InspectQuota(row.Status, []byte(row.Body), now); got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 {
		t.Fatal("empty reference data")
	}
}

func TestInvalidDurationCannotSetReset(t *testing.T) {
	for _, s := range []string{"3dogs", "10ms", "3", "+1s", "1.s", ".1s", "2e5s", "NaNs", "infinitys", "1.1234567890s", "315576000001s", strings.Repeat("9", 1000) + "s"} {
		body, err := json.Marshal(map[string]any{"error": map[string]any{"details": []any{map[string]any{"retryDelay": s}}}})
		if err != nil {
			t.Fatal(err)
		}
		if got := InspectQuota(429, body, time.Unix(1, 0)); got != (QuotaHint{}) {
			t.Errorf("unexpected hint for malformed duration")
		}
	}
}

func TestMalformedTimestampsDoNotBlockLaterEvidence(t *testing.T) {
	for _, s := range []string{"2026-11-29T1:00:00Z", "2026-11-29T12:01:00,123Z", "2026-11-29T12:01:00+01:60", "2026-11-29", "Feb 1 2099", "2026-02-30T00:00:00Z"} {
		body, err := json.Marshal(map[string]any{"error": map[string]any{"details": []any{map[string]any{"metadata": map[string]string{"quotaResetTimeStamp": s}, "retryDelay": "2s"}}}})
		if err != nil {
			t.Fatal(err)
		}
		if got := InspectQuota(409, body, time.UnixMilli(1000)); got.ResetAt != time.UnixMilli(3000).UTC() {
			t.Errorf("unexpected reset for %q: %v", s, got)
		}
	}
}

func TestBoundsAndNoMutation(t *testing.T) {
	raw := []byte(`{"error":{"details":[{"retryDelay":"3s"}]}}`)
	body := append(bytes.Repeat([]byte(" "), maxBodyBytes-len(raw)), raw...)
	original := bytes.Clone(body)
	// Local time, input precision, and a retained slice must not leak into hints.
	now := time.Date(2026, 11, 29, 20, 0, 0, 123456789, time.FixedZone("example", 8*3600))
	want := time.Date(2026, 11, 29, 12, 0, 3, 123000000, time.UTC)
	if got := InspectQuota(429, body, now); got.ResetAt != want || got.RequestRejected {
		t.Fatalf("exact limit: %+v", got)
	}
	if !bytes.Equal(body, original) {
		t.Fatal("input mutated")
	}
	if got := InspectQuota(429, append(body, ' '), now); got != (QuotaHint{}) {
		t.Fatalf("oversize: %+v", got)
	}
	if got := InspectQuota(409, raw, time.UnixMilli(1<<63-1)); got != (QuotaHint{}) {
		t.Fatalf("overflow: %+v", got)
	}
}

func FuzzInspectQuota(f *testing.F) {
	f.Add(429, []byte(`{"error":{"details":[{"retryDelay":"0.5s"}]}}`))
	f.Add(409, []byte("bad"))
	now := time.UnixMilli(10000)
	f.Fuzz(func(t *testing.T, status int, body []byte) {
		got := InspectQuota(status, body, now)
		if (status != 409 && status != 429) || len(body) > maxBodyBytes {
			if got != (QuotaHint{}) {
				t.Fatal("out-of-scope hint")
			}
		}
		if got.RequestRejected && (status != 429 || !got.ResetAt.IsZero()) {
			t.Fatal("inconsistent rejection")
		}
		if !got.ResetAt.IsZero() && !got.ResetAt.After(now) {
			t.Fatal("nonfuture reset")
		}
	})
}
