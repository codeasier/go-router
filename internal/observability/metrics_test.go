package observability

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/version"
)

var (
	samplePattern = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})? (\S+)$`)
	labelPattern  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*="(?:[^"\\]|\\.)*"$`)
)

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape: HTTP %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("content type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache control = %q", got)
	}
	return rec.Body.String()
}

// parseExposition rejects any line that is not a comment or a well-formed
// sample, and rejects a repeated series.
func parseExposition(t *testing.T, body string) map[string]string {
	t.Helper()
	series := make(map[string]string)
	helped := make(map[string]bool)
	typed := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		if line == "" {
			t.Fatal("empty exposition line")
		}
		if strings.HasPrefix(line, "# HELP ") {
			helped[strings.Fields(line)[2]] = true
			continue
		}
		if strings.HasPrefix(line, "# TYPE ") {
			fields := strings.Fields(line)
			typed[fields[2]] = true
			switch fields[3] {
			case "counter", "gauge", "histogram":
			default:
				t.Fatalf("unknown metric type %q", fields[3])
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			t.Fatalf("unexpected comment %q", line)
		}
		match := samplePattern.FindStringSubmatch(line)
		if match == nil {
			t.Fatalf("malformed sample line %q", line)
		}
		name, labels, value := match[1], match[2], match[3]
		if labels != "" {
			for _, pair := range splitLabels(t, labels) {
				if !labelPattern.MatchString(pair) {
					t.Fatalf("malformed label pair %q in %q", pair, line)
				}
			}
		}
		if _, exists := series[name+"{"+labels+"}"]; exists {
			t.Fatalf("duplicate series %q", line)
		}
		series[name+"{"+labels+"}"] = value
	}
	for name := range series {
		base := name
		if i := strings.IndexByte(base, '{'); i >= 0 {
			base = base[:i]
		}
		base = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(base, "_bucket"), "_sum"), "_count")
		if !helped[base] || !typed[base] {
			t.Fatalf("series %q has no HELP/TYPE for %q", name, base)
		}
	}
	return series
}

// splitLabels splits a label set on commas that are outside quoted values.
func splitLabels(t *testing.T, labels string) []string {
	t.Helper()
	var pairs []string
	depth := false
	start := 0
	for i := 0; i < len(labels); i++ {
		switch labels[i] {
		case '"':
			depth = !depth
		case '\\':
			if depth {
				i++
			}
		case ',':
			if !depth {
				pairs = append(pairs, labels[start:i])
				start = i + 1
			}
		}
	}
	if depth {
		t.Fatalf("unterminated label value in %q", labels)
	}
	return append(pairs, labels[start:])
}

func TestExpositionIsWellFormedAndOrdered(t *testing.T) {
	m := NewMetrics()
	m.ObserveRequest(ListenerInference, "POST", "/v1/chat/completions", 200, 12, 34, 25*time.Millisecond, true)
	m.ObserveRequest(ListenerInference, "GET", "/v1/models", 404, 0, 9, time.Millisecond, false)
	m.ObserveAttemptIntent("volceapi")
	m.ObserveAttemptOutcome("volceapi", "EXECUTED", 200, 30*time.Millisecond, time.Unix(1700000000, 0))
	m.ObserveConfigReload("applied")
	m.SetReady(true)
	m.SetDraining(true)
	m.ObserveDrain(2*time.Second, true)

	body := scrape(t, m)
	series := parseExposition(t, body)

	for _, want := range []string{
		`go_router_requests_total{listener="inference",method="POST",route="/v1/chat/completions",status="2xx"} 1`,
		`go_router_requests_total{listener="inference",method="GET",route="/v1/models",status="4xx"} 1`,
		`go_router_request_bytes_total{listener="inference",route="/v1/chat/completions"} 12`,
		`go_router_response_bytes_total{listener="inference",route="/v1/chat/completions"} 34`,
		`go_router_sse_streams_total{listener="inference",route="/v1/chat/completions"} 1`,
		`go_router_attempts_started_total{provider="volceapi"} 1`,
		`go_router_attempts_total{provider="volceapi",execution="EXECUTED"} 1`,
		`go_router_upstream_responses_total{provider="volceapi",class="2xx"} 1`,
		`go_router_provider_health{provider="volceapi"} 1`,
		`go_router_provider_last_attempt_timestamp_seconds{provider="volceapi"} 1700000000`,
		`go_router_config_reloads_total{result="applied"} 1`,
		`go_router_ready 1`,
		`go_router_draining 1`,
		`go_router_drain_duration_seconds 2`,
		`go_router_drain_forced_total 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("exposition is missing %q\n%s", want, body)
		}
	}
	buildInfo := `go_router_build_info{version="` + version.Version + `",commit="` + version.Commit + `",date="` + version.Date + `"}`
	if got := series[buildInfo]; got != "1" {
		t.Errorf("build info series %q = %q", buildInfo, got)
	}

	// Metric blocks are emitted in name order.
	var previous string
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "# HELP ") {
			continue
		}
		name := strings.Fields(line)[2]
		if previous != "" && name < previous {
			t.Fatalf("metric %q follows %q", name, previous)
		}
		previous = name
	}
}

func TestLabelValuesAreEscaped(t *testing.T) {
	r := newRegistry()
	counter := r.counter("test_escaped_total", "help with \\ and \n newline", "label")
	counter.add(1, "quote\" backslash\\ newline\n end")
	var body strings.Builder
	if err := r.writeTo(&body); err != nil {
		t.Fatal(err)
	}
	got := body.String()
	if !strings.Contains(got, `# HELP test_escaped_total help with \\ and \n newline`) {
		t.Errorf("help was not escaped: %q", got)
	}
	if !strings.Contains(got, `test_escaped_total{label="quote\" backslash\\ newline\n end"} 1`) {
		t.Errorf("label value was not escaped: %q", got)
	}
}

func TestHistogramExpositionIsCumulative(t *testing.T) {
	r := newRegistry()
	histogram := r.histogram("test_duration_seconds", "help", []float64{0.1, 0.5, 1}, "route")
	histogram.observe(0.25, "/v1/models")
	histogram.observe(0.5, "/v1/models")
	var body strings.Builder
	if err := r.writeTo(&body); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`test_duration_seconds_bucket{route="/v1/models",le="0.1"} 0`,
		`test_duration_seconds_bucket{route="/v1/models",le="0.5"} 2`,
		`test_duration_seconds_bucket{route="/v1/models",le="1"} 2`,
		`test_duration_seconds_bucket{route="/v1/models",le="+Inf"} 2`,
		`test_duration_seconds_sum{route="/v1/models"} 0.75`,
		`test_duration_seconds_count{route="/v1/models"} 2`,
	} {
		if !strings.Contains(body.String(), want) {
			t.Errorf("histogram is missing %q\n%s", want, body.String())
		}
	}
}

func TestSeriesBoundDropsNewLabelSets(t *testing.T) {
	r := newRegistry()
	counter := r.counter("test_bounded_total", "help", "provider")
	for i := 0; i < maxSeriesPerMetric+10; i++ {
		counter.add(1, "provider-"+itoa(i))
	}
	var body strings.Builder
	if err := r.writeTo(&body); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(body.String(), "test_bounded_total{"); got != maxSeriesPerMetric {
		t.Fatalf("series = %d, want %d", got, maxSeriesPerMetric)
	}
	if r.dropped == 0 {
		t.Fatal("dropped series were not counted")
	}
}

func TestInconsistentLabelSetsAreCountedNotRecorded(t *testing.T) {
	m := NewMetrics()
	m.ObserveRequest(ListenerInference, "GET", "/v1/models", 200, 0, 0, time.Millisecond, false)
	// A wrong arity is a programming error: it must not create a series.
	m.requests.add(1, ListenerInference)
	body := scrape(t, m)
	if strings.Contains(body, `go_router_requests_total{listener="inference"}`) {
		t.Fatalf("inconsistent label set created a series:\n%s", body)
	}
	if !strings.Contains(body, "go_router_metrics_misuse_total 1") {
		t.Fatalf("misuse was not counted:\n%s", body)
	}
}

func TestMetricsEndpointRefusesMutatingMethods(t *testing.T) {
	m := NewMetrics()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", strings.NewReader("x")))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST /metrics = HTTP %d allow %q", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestStatusClassIsBounded(t *testing.T) {
	for status, want := range map[int]string{
		0: "aborted", 100: "1xx", 204: "2xx", 302: "3xx", 404: "4xx", 503: "5xx", 600: "other", -1: "other",
	} {
		if got := StatusClass(status); got != want {
			t.Errorf("StatusClass(%d) = %q, want %q", status, got, want)
		}
	}
}

func TestProviderHealthFollowsAttemptEvidence(t *testing.T) {
	m := NewMetrics()
	at := time.Unix(1700000000, 0)
	m.ObserveAttemptOutcome("p1", "EXECUTED", 200, time.Second, at)
	if !strings.Contains(scrape(t, m), `go_router_provider_health{provider="p1"} 1`) {
		t.Fatal("EXECUTED did not mark the provider healthy")
	}
	// NOT_SENT proves nothing about the upstream and must not change health.
	m.ObserveAttemptOutcome("p1", "NOT_SENT", 0, time.Second, at)
	if !strings.Contains(scrape(t, m), `go_router_provider_health{provider="p1"} 1`) {
		t.Fatal("NOT_SENT changed provider health")
	}
	// A trusted pre-execution refusal carries no upstream response either.
	m.ObserveAttemptOutcome("p1", "REJECTED_WITHOUT_EXECUTION", 0, time.Second, at)
	if !strings.Contains(scrape(t, m), `go_router_provider_health{provider="p1"} 1`) {
		t.Fatal("REJECTED_WITHOUT_EXECUTION changed provider health")
	}
	m.ObserveAttemptOutcome("p1", "UNKNOWN", 0, time.Second, at)
	if !strings.Contains(scrape(t, m), `go_router_provider_health{provider="p1"} 0`) {
		t.Fatal("UNKNOWN did not mark the provider unhealthy")
	}
	if !strings.Contains(scrape(t, m), `go_router_upstream_responses_total{provider="p1",class="2xx"} 1`) {
		t.Fatal("upstream status class was not counted")
	}
}

func TestDroppedSeriesCounterIsExported(t *testing.T) {
	m := NewMetrics()
	if !strings.Contains(scrape(t, m), "go_router_metrics_series_dropped_total 0") {
		t.Fatal("a fresh registry reported drops")
	}
	for i := 0; i < maxSeriesPerMetric+1; i++ {
		m.requests.add(1, ListenerInference, "GET", "/v1/models", itoa(i))
	}
	if !strings.Contains(scrape(t, m), "go_router_metrics_series_dropped_total 1") {
		t.Fatalf("series bound was not exported:\n%s", scrape(t, m))
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var digits []byte
	for i > 0 {
		digits = append([]byte{byte('0' + i%10)}, digits...)
		i /= 10
	}
	return string(digits)
}
