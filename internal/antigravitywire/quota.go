// Package antigravitywire interprets a bounded subset of Antigravity wire data.
// It does not make requests or decide whether a request may be retried.
package antigravitywire

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxBodyBytes = 64 << 10

// time.Parse alone accepts non-wire formats such as "T1:00:00" or UTC
// offsets with 60 minutes; restrict the shape before interpreting an instant.
var timestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T(?:[01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](?:\.[0-9]+)?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])$`)

// QuotaHint contains only structured, non-sensitive observations. A zero value
// means no recognized hint, not that the caller may retry or rotate accounts.
type QuotaHint struct {
	RequestRejected bool
	ResetAt         time.Time
}

// InspectQuota examines a single 409/429 response, relative to the supplied
// observation time. Only a bare, specific 429 is classified as a request
// rejection. Within details, the first usable future hint wins: timestamp
// before duration within one entry, not timestamps globally before durations.
func InspectQuota(status int, body []byte, now time.Time) QuotaHint {
	if (status != 409 && status != 429) || len(body) == 0 || len(body) > maxBodyBytes {
		return QuotaHint{}
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil {
		return QuotaHint{}
	}
	errObject := object(root["error"])
	var details []json.RawMessage
	_ = json.Unmarshal(errObject["details"], &details)
	if status == 429 && len(details) == 0 && text(errObject["status"]) == "RESOURCE_EXHAUSTED" {
		// ECMAScript trim includes BOM but not U+0085 (NEXT LINE).
		m := strings.Trim(text(errObject["message"]), " \t\r\n\v\f\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
		if strings.TrimSuffix(m, ".") == "Resource has been exhausted (e.g. check quota)" {
			return QuotaHint{RequestRejected: true}
		}
	}
	observed := now.UnixMilli()
	for _, raw := range details {
		d := object(raw)
		if stamp := text(object(d["metadata"])["quotaResetTimeStamp"]); timestamp.MatchString(stamp) {
			if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil && t.UnixMilli() > observed {
				return QuotaHint{ResetAt: time.UnixMilli(t.UnixMilli()).UTC()}
			}
		}
		if ms := delayMillis(text(d["retryDelay"])); ms > 0 {
			// Preserve the millisecond precision of both the observation and
			// upstream reset hints, not local monotonic or sub-ms components.
			// Refuse an unrepresentable sum instead of wrapping.
			if observed <= (1<<63-1)-ms {
				return QuotaHint{ResetAt: time.UnixMilli(observed + ms).UTC()}
			}
		}
	}
	return QuotaHint{}
}

func object(data json.RawMessage) map[string]json.RawMessage {
	if len(data) == 0 || data[0] != '{' {
		return nil
	}
	var v map[string]json.RawMessage
	_ = json.Unmarshal(data, &v)
	return v
}

func text(data json.RawMessage) string {
	if len(data) == 0 || data[0] != '"' {
		return ""
	}
	var s string
	_ = json.Unmarshal(data, &s)
	return s
}

// Accept positive protobuf JSON durations only. In particular "10ms", "3dogs"
// and enormous numbers must not become account-wide reset times. Parse the
// validated seconds using binary64 before rounding, as in the pinned executor.
func delayMillis(s string) int64 {
	if !strings.HasSuffix(s, "s") {
		return 0
	}
	whole, frac, dot := strings.Cut(s[:len(s)-1], ".")
	if len(whole) == 0 || len(whole) > 12 || (dot && (len(frac) == 0 || len(frac) > 9)) {
		return 0
	}
	for _, digits := range []string{whole, frac} {
		for i := 0; i < len(digits); i++ {
			if digits[i] < '0' || digits[i] > '9' {
				return 0
			}
		}
	}
	sec, _ := strconv.ParseInt(whole, 10, 64)
	// google.protobuf.Duration permits at most 10,000 years in seconds.
	if sec > 315576000000 {
		return 0
	}
	f, err := strconv.ParseFloat(s[:len(s)-1], 64)
	if err != nil {
		return 0
	}
	return int64(math.Round(f * 1000))
}
