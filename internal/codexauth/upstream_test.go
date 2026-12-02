package codexauth

import (
	"net/http"
	"testing"
)

func TestResponsesMediaType(t *testing.T) {
	const sse = "text/event-stream"
	const json = "application/json"
	for _, tc := range []struct {
		name   string
		header http.Header
		media  string
		ok     bool
	}{
		{"responses-omitted", nil, sse, true},
		{"responses-sse", http.Header{"Content-Type": {sse}}, sse, true},
		{"responses-utf8", http.Header{"Content-Type": {sse + "; charset=UTF-8"}}, sse, true},
		{"responses-empty", http.Header{"Content-Type": {""}}, sse, false},
		{"responses-valueless-key", http.Header{"Content-Type": nil}, sse, false},
		{"responses-malformed", http.Header{"Content-Type": {sse + "; charset"}}, sse, false},
		{"responses-conflicting", http.Header{"Content-Type": {sse, json}}, sse, false},
		{"responses-duplicate", http.Header{"Content-Type": {sse, sse}}, sse, false},
		{"responses-wrong-media", http.Header{"Content-Type": {json}}, sse, false},
		{"responses-wrong-charset", http.Header{"Content-Type": {sse + "; charset=iso-8859-1"}}, sse, false},
		{"compact-omitted", nil, json, false},
		{"compact-json", http.Header{"Content-Type": {json}}, json, true},
		{"compact-sse", http.Header{"Content-Type": {sse}}, json, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mediaTypeOK(tc.header, tc.media); got != tc.ok {
				t.Errorf("mediaTypeOK(%v, %q) = %t, want %t", tc.header, tc.media, got, tc.ok)
			}
		})
	}
}
