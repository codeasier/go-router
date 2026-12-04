package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDefaultServeMuxHasNoProfiles(t *testing.T) {
	// Importing net/http/pprof through internal/server registers profiles on
	// http.DefaultServeMux. This binary never serves the default mux, and the
	// reset in observability.go keeps an accidental nil Handler from exposing
	// process memory.
	rec := httptest.NewRecorder()
	http.DefaultServeMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/heap", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("the default mux served profiles: HTTP %d", rec.Code)
	}
}
