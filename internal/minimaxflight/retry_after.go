package minimaxflight

import (
	"net/http"
	"time"
)

const maxRetryAfter = 30 * 24 * time.Hour

// retryAfterHint accepts one header field value, not a list. A date's comma
// belongs to IMF-fixdate and is checked by an exact canonical round trip.
func retryAfterHint(headers http.Header, now time.Time) string {
	values := headers.Values("Retry-After")
	if len(values) != 1 || values[0] == "" {
		return ""
	}
	value := values[0]
	if len(value) <= 10 {
		seconds := 0
		for i := 0; i < len(value); i++ {
			if value[i] < '0' || value[i] > '9' {
				return ""
			}
			seconds = seconds*10 + int(value[i]-'0')
			if seconds > int(maxRetryAfter/time.Second) {
				return ""
			}
		}
		return value
	}
	if len(value) != len(http.TimeFormat) {
		return ""
	}
	at, err := time.Parse(http.TimeFormat, value)
	if err != nil || at.Format(http.TimeFormat) != value || !at.After(now) || at.Sub(now) > maxRetryAfter {
		return ""
	}
	return value
}

func setRetryAfterHint(w http.ResponseWriter, headers http.Header) {
	if value := retryAfterHint(headers, time.Now()); value != "" {
		w.Header().Set("Retry-After", value)
	}
}
