// Package observability owns the node's operator-facing signals: a
// dependency-free Prometheus text exposition, request and attempt identifiers
// for structured logs, a liveness/readiness split and drain state.
//
// Nothing here may influence dispatch, retry, fallback or settlement. Every
// signal is derived from evidence that already exists (an HTTP response, a
// durable dispatch intent, a published configuration snapshot) and every label
// value comes from a bounded enumeration or from operator-configured route
// metadata. No request or response body, header, query value or credential is
// ever recorded.
package observability

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/codeasier/go-router/internal/version"
)

// maxSeriesPerMetric bounds one metric's label combinations. Every label in
// this package is drawn from a fixed enumeration, an allowlisted route template
// or an operator-configured provider namespace, so this is a guard against a
// misconfiguration turning one scrape into unbounded memory, not a normal limit.
const maxSeriesPerMetric = 512

var (
	metricNamePattern = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelNamePattern  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

	// Escaping runs once per label and per HELP line on every scrape, so the
	// replacers are built once.
	labelValueEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	helpEscaper       = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
)

// requestDurationBuckets covers a loopback node's inference latencies, including
// the longest configured upstream attempt budget.
var requestDurationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

type metricKind string

const (
	kindCounter   metricKind = "counter"
	kindGauge     metricKind = "gauge"
	kindHistogram metricKind = "histogram"
)

type metric interface {
	name() string
	help() string
	kind() metricKind
	write(w io.Writer)
}

// Registry holds a fixed set of metrics. It is safe for concurrent use; one
// mutex serializes updates and exposition so a scrape never observes a torn
// series.
type Registry struct {
	mu      sync.Mutex
	metrics map[string]metric
	dropped int64
	misuse  int64
}

func newRegistry() *Registry {
	r := &Registry{metrics: make(map[string]metric)}
	// The registry's own drop counters are metrics too, so a scrape always
	// reports whether signals were lost instead of silently shrinking.
	r.add(registryCounter{
		metricName: "go_router_metrics_series_dropped_total",
		metricHelp: "Observations dropped because a metric reached its series bound.",
		registry:   r,
		value:      func(r *Registry) int64 { return r.dropped },
	})
	r.add(registryCounter{
		metricName: "go_router_metrics_misuse_total",
		metricHelp: "Observations dropped because a caller passed an inconsistent label set.",
		registry:   r,
		value:      func(r *Registry) int64 { return r.misuse },
	})
	return r
}

// registryCounter exposes one of the registry's internal counters as a metric.
type registryCounter struct {
	metricName, metricHelp string
	registry               *Registry
	value                  func(*Registry) int64
}

func (c registryCounter) name() string     { return c.metricName }
func (c registryCounter) help() string     { return c.metricHelp }
func (c registryCounter) kind() metricKind { return kindCounter }

// write is called with the registry mutex held.
func (c registryCounter) write(w io.Writer) {
	fmt.Fprintf(w, "%s %s\n", c.metricName, formatValue(float64(c.value(c.registry))))
}

func (r *Registry) add(m metric) {
	if !metricNamePattern.MatchString(m.name()) {
		panic("observability: invalid metric name " + m.name())
	}
	if _, exists := r.metrics[m.name()]; exists {
		panic("observability: duplicate metric " + m.name())
	}
	r.metrics[m.name()] = m
}

func (r *Registry) counter(name, help string, labels ...string) *counterVec {
	validateLabels(labels)
	v := &counterVec{metricName: name, metricHelp: help, labels: labels, series: make(map[string]*counterSeries), registry: r}
	r.add(v)
	return v
}

func (r *Registry) gauge(name, help string, labels ...string) *gaugeVec {
	validateLabels(labels)
	v := &gaugeVec{metricName: name, metricHelp: help, labels: labels, series: make(map[string]*gaugeSeries), registry: r}
	r.add(v)
	return v
}

func (r *Registry) histogram(name, help string, buckets []float64, labels ...string) *histogramVec {
	validateLabels(labels)
	ordered := append([]float64(nil), buckets...)
	sort.Float64s(ordered)
	v := &histogramVec{metricName: name, metricHelp: help, labels: labels, buckets: ordered, series: make(map[string]*histogramSeries), registry: r}
	r.add(v)
	return v
}

// writeTo renders the whole registry in the Prometheus text exposition format
// (version 0.0.4). Metric names and series are emitted in a stable order so a
// scrape diff shows only real changes.
func (r *Registry) writeTo(w io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.metrics))
	for name := range r.metrics {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf strings.Builder
	for _, name := range names {
		m := r.metrics[name]
		fmt.Fprintf(&buf, "# HELP %s %s\n", name, escapeHelp(m.help()))
		fmt.Fprintf(&buf, "# TYPE %s %s\n", name, m.kind())
		m.write(&buf)
	}
	_, err := io.WriteString(w, buf.String())
	return err
}

func (r *Registry) dropSeries() {
	r.mu.Lock()
	r.dropped++
	r.mu.Unlock()
}

func (r *Registry) dropMisuse() {
	r.mu.Lock()
	r.misuse++
	r.mu.Unlock()
}

func validateLabels(labels []string) {
	for _, label := range labels {
		if !labelNamePattern.MatchString(label) {
			panic("observability: invalid label name " + label)
		}
	}
	if len(labels) > 8 {
		panic("observability: too many labels")
	}
}

func seriesKey(values []string) string { return strings.Join(values, "\x00") }

type counterSeries struct {
	labels []string
	value  float64
}

type counterVec struct {
	metricName, metricHelp string
	labels                 []string
	series                 map[string]*counterSeries
	registry               *Registry
}

func (v *counterVec) name() string     { return v.metricName }
func (v *counterVec) help() string     { return v.metricHelp }
func (v *counterVec) kind() metricKind { return kindCounter }

func (v *counterVec) add(delta float64, values ...string) {
	if len(values) != len(v.labels) || math.IsNaN(delta) {
		v.registry.dropMisuse()
		return
	}
	v.registry.mu.Lock()
	defer v.registry.mu.Unlock()
	key := seriesKey(values)
	series, ok := v.series[key]
	if !ok {
		if len(v.series) >= maxSeriesPerMetric {
			v.registry.dropped++
			return
		}
		series = &counterSeries{labels: append([]string(nil), values...)}
		v.series[key] = series
	}
	series.value += delta
}

func (v *counterVec) write(w io.Writer) {
	keys := make([]string, 0, len(v.series))
	for key := range v.series {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		series := v.series[key]
		fmt.Fprintf(w, "%s%s %s\n", v.metricName, labelPairs(v.labels, series.labels, "", ""), formatValue(series.value))
	}
}

type gaugeSeries struct {
	labels []string
	value  float64
}

type gaugeVec struct {
	metricName, metricHelp string
	labels                 []string
	series                 map[string]*gaugeSeries
	registry               *Registry
}

func (v *gaugeVec) name() string     { return v.metricName }
func (v *gaugeVec) help() string     { return v.metricHelp }
func (v *gaugeVec) kind() metricKind { return kindGauge }

func (v *gaugeVec) set(value float64, values ...string) {
	if len(values) != len(v.labels) || math.IsNaN(value) {
		v.registry.dropMisuse()
		return
	}
	v.registry.mu.Lock()
	defer v.registry.mu.Unlock()
	key := seriesKey(values)
	series, ok := v.series[key]
	if !ok {
		if len(v.series) >= maxSeriesPerMetric {
			v.registry.dropped++
			return
		}
		series = &gaugeSeries{labels: append([]string(nil), values...)}
		v.series[key] = series
	}
	series.value = value
}

func (v *gaugeVec) add(delta float64, values ...string) {
	if len(values) != len(v.labels) || math.IsNaN(delta) {
		v.registry.dropMisuse()
		return
	}
	v.registry.mu.Lock()
	defer v.registry.mu.Unlock()
	key := seriesKey(values)
	series, ok := v.series[key]
	if !ok {
		if len(v.series) >= maxSeriesPerMetric {
			v.registry.dropped++
			return
		}
		series = &gaugeSeries{labels: append([]string(nil), values...)}
		v.series[key] = series
	}
	series.value += delta
}

func (v *gaugeVec) write(w io.Writer) {
	keys := make([]string, 0, len(v.series))
	for key := range v.series {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		series := v.series[key]
		fmt.Fprintf(w, "%s%s %s\n", v.metricName, labelPairs(v.labels, series.labels, "", ""), formatValue(series.value))
	}
}

type histogramSeries struct {
	labels []string
	counts []uint64
	sum    float64
	count  uint64
}

type histogramVec struct {
	metricName, metricHelp string
	labels                 []string
	buckets                []float64
	series                 map[string]*histogramSeries
	registry               *Registry
}

func (v *histogramVec) name() string     { return v.metricName }
func (v *histogramVec) help() string     { return v.metricHelp }
func (v *histogramVec) kind() metricKind { return kindHistogram }

func (v *histogramVec) observe(value float64, values ...string) {
	if len(values) != len(v.labels) || math.IsNaN(value) {
		v.registry.dropMisuse()
		return
	}
	v.registry.mu.Lock()
	defer v.registry.mu.Unlock()
	key := seriesKey(values)
	series, ok := v.series[key]
	if !ok {
		if len(v.series) >= maxSeriesPerMetric {
			v.registry.dropped++
			return
		}
		series = &histogramSeries{labels: append([]string(nil), values...), counts: make([]uint64, len(v.buckets))}
		v.series[key] = series
	}
	series.count++
	series.sum += value
	for i, bound := range v.buckets {
		if value <= bound {
			series.counts[i]++
		}
	}
}

func (v *histogramVec) write(w io.Writer) {
	keys := make([]string, 0, len(v.series))
	for key := range v.series {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		series := v.series[key]
		for i, bound := range v.buckets {
			fmt.Fprintf(w, "%s_bucket%s %d\n", v.metricName, labelPairs(v.labels, series.labels, "le", formatBound(bound)), series.counts[i])
		}
		fmt.Fprintf(w, "%s_bucket%s %d\n", v.metricName, labelPairs(v.labels, series.labels, "le", "+Inf"), series.count)
		fmt.Fprintf(w, "%s_sum%s %s\n", v.metricName, labelPairs(v.labels, series.labels, "", ""), formatValue(series.sum))
		fmt.Fprintf(w, "%s_count%s %d\n", v.metricName, labelPairs(v.labels, series.labels, "", ""), series.count)
	}
}

// labelPairs renders one label set in the metric's declared order. An extra
// name/value pair (the histogram's le) is appended last.
func labelPairs(names, values []string, extraName, extraValue string) string {
	if len(names) == 0 && extraName == "" {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, name := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(name)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(values[i]))
		b.WriteByte('"')
	}
	if extraName != "" {
		if len(names) > 0 {
			b.WriteByte(',')
		}
		b.WriteString(extraName)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(extraValue))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func escapeLabelValue(value string) string { return labelValueEscaper.Replace(value) }

func escapeHelp(help string) string { return helpEscaper.Replace(help) }

func formatBound(bound float64) string {
	return strconv.FormatFloat(bound, 'g', -1, 64)
}

func formatValue(value float64) string {
	switch {
	case math.IsInf(value, 1):
		return "+Inf"
	case math.IsInf(value, -1):
		return "-Inf"
	case math.IsNaN(value):
		return "NaN"
	case value == math.Trunc(value) && math.Abs(value) < 1e15:
		return strconv.FormatInt(int64(value), 10)
	default:
		return strconv.FormatFloat(value, 'g', -1, 64)
	}
}

// Metrics is the node's fixed metric set. It exposes request, attempt, provider
// health, configuration and drain signals and nothing else: no identifier,
// header, query value, body or credential ever becomes a label.
type Metrics struct {
	registry *Registry

	requests        *counterVec
	requestDuration *histogramVec
	requestBytes    *counterVec
	responseBytes   *counterVec
	sseStreams      *counterVec
	inFlight        *gaugeVec

	attemptsStarted     *counterVec
	attempts            *counterVec
	attemptDuration     *histogramVec
	upstreamResponses   *counterVec
	providerHealth      *gaugeVec
	providerLastAttempt *gaugeVec
	unattributed        *counterVec
	trackingDropped     *counterVec

	configReloads *counterVec

	ready         *gaugeVec
	draining      *gaugeVec
	drainDuration *gaugeVec
	drainForced   *counterVec

	buildInfo *gaugeVec
}

// NewMetrics builds the node metric set and publishes build information.
func NewMetrics() *Metrics {
	r := newRegistry()
	m := &Metrics{
		registry: r,
		requests: r.counter("go_router_requests_total",
			"HTTP requests answered by listener, method, route template and status class.",
			"listener", "method", "route", "status"),
		requestDuration: r.histogram("go_router_request_duration_seconds",
			"Wall-clock duration of one HTTP request, including streamed responses.",
			requestDurationBuckets, "listener", "route"),
		requestBytes: r.counter("go_router_request_bytes_total",
			"Request body bytes read by listener and route template.",
			"listener", "route"),
		responseBytes: r.counter("go_router_response_bytes_total",
			"Response body bytes written by listener and route template.",
			"listener", "route"),
		sseStreams: r.counter("go_router_sse_streams_total",
			"Responses that streamed text/event-stream by listener and route template.",
			"listener", "route"),
		inFlight: r.gauge("go_router_inflight_requests",
			"Requests currently being served by listener.",
			"listener"),

		attemptsStarted: r.counter("go_router_attempts_started_total",
			"Durable dispatch intents recorded per provider.",
			"provider"),
		attempts: r.counter("go_router_attempts_total",
			"Finished dispatch attempts per provider and evidence class.",
			"provider", "execution"),
		attemptDuration: r.histogram("go_router_attempt_duration_seconds",
			"Time from a durable dispatch intent to its final observation, per provider.",
			requestDurationBuckets, "provider"),
		upstreamResponses: r.counter("go_router_upstream_responses_total",
			"Upstream HTTP responses per provider and status class.",
			"provider", "class"),
		providerHealth: r.gauge("go_router_provider_health",
			"1 when the provider's latest finished attempt executed, 0 when it was ambiguous; unchanged otherwise.",
			"provider"),
		providerLastAttempt: r.gauge("go_router_provider_last_attempt_timestamp_seconds",
			"Unix time of the provider's latest finished attempt.",
			"provider"),
		unattributed: r.counter("go_router_attempt_outcomes_unattributed_total",
			"Finished attempts whose intent was not tracked in this process, by evidence class.",
			"execution"),
		trackingDropped: r.counter("go_router_attempt_tracking_dropped_total",
			"Dispatch intents not tracked for outcome attribution because the bound was reached."),

		configReloads: r.counter("go_router_config_reloads_total",
			"Node configuration reload attempts by result.",
			"result"),

		ready:         r.gauge("go_router_ready", "1 when the node reports readiness, 0 otherwise."),
		draining:      r.gauge("go_router_draining", "1 while the node drains in-flight requests."),
		drainDuration: r.gauge("go_router_drain_duration_seconds", "Duration of the last completed drain."),
		drainForced:   r.counter("go_router_drain_forced_total", "Drains that reached the deadline before every response finished."),

		buildInfo: r.gauge("go_router_build_info",
			"Build information; always 1.", "version", "commit", "date"),
	}
	m.buildInfo.set(1, version.Version, version.Commit, version.Date)
	m.ready.set(0)
	m.draining.set(0)
	return m
}

// Handler serves the Prometheus text exposition. Only GET is answered; every
// other method is refused so a scraper cannot mutate anything.
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var buf strings.Builder
		if err := m.registry.writeTo(&buf); err != nil {
			http.Error(w, "metrics unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, buf.String())
	})
}

// StatusClass maps an HTTP status to a bounded label value.
func StatusClass(status int) string {
	switch {
	case status == 0:
		return "aborted"
	case status >= 100 && status < 200:
		return "1xx"
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500 && status < 600:
		return "5xx"
	default:
		return "other"
	}
}

// ObserveRequest records one finished HTTP request.
func (m *Metrics) ObserveRequest(listener, method, route string, status int, requestBytes, responseBytes int64, duration time.Duration, stream bool) {
	m.requests.add(1, listener, method, route, StatusClass(status))
	m.requestDuration.observe(duration.Seconds(), listener, route)
	if requestBytes > 0 {
		m.requestBytes.add(float64(requestBytes), listener, route)
	}
	if responseBytes > 0 {
		m.responseBytes.add(float64(responseBytes), listener, route)
	}
	if stream {
		m.sseStreams.add(1, listener, route)
	}
}

// TrackInFlight adjusts the in-flight gauge for one listener.
func (m *Metrics) TrackInFlight(listener string, delta float64) { m.inFlight.add(delta, listener) }

// ObserveAttemptIntent records one durable dispatch intent.
func (m *Metrics) ObserveAttemptIntent(provider string) { m.attemptsStarted.add(1, provider) }

// ObserveAttemptOutcome records one finished attempt together with the provider
// health it evidences. NOT_SENT proves nothing about the upstream, so it leaves
// the health gauge untouched.
func (m *Metrics) ObserveAttemptOutcome(provider, execution string, httpStatus int, duration time.Duration, at time.Time) {
	m.attempts.add(1, provider, execution)
	m.attemptDuration.observe(duration.Seconds(), provider)
	if httpStatus != 0 {
		m.upstreamResponses.add(1, provider, StatusClass(httpStatus))
	}
	switch execution {
	case "EXECUTED":
		// A validated terminal observation proves the upstream answered.
		m.providerHealth.set(1, provider)
		m.providerLastAttempt.set(float64(at.Unix()), provider)
	case "UNKNOWN":
		// Ambiguous: the attempt may or may not have reached the upstream.
		m.providerHealth.set(0, provider)
		m.providerLastAttempt.set(float64(at.Unix()), provider)
	}
	// NOT_SENT and REJECTED_WITHOUT_EXECUTION carry no upstream response, so
	// they prove nothing about reachability and leave the gauge untouched.
}

// ObserveUnattributedOutcome records an outcome whose intent this process did
// not track.
func (m *Metrics) ObserveUnattributedOutcome(execution string) { m.unattributed.add(1, execution) }

// AddAttemptTrackingDropped records an intent that exceeded the tracking bound.
func (m *Metrics) AddAttemptTrackingDropped() { m.trackingDropped.add(1) }

// ObserveConfigReload records one configuration reload attempt.
func (m *Metrics) ObserveConfigReload(result string) { m.configReloads.add(1, result) }

// SetReady publishes the node's readiness.
func (m *Metrics) SetReady(ready bool) {
	if ready {
		m.ready.set(1)
		return
	}
	m.ready.set(0)
}

// SetDraining publishes whether the node is draining.
func (m *Metrics) SetDraining(draining bool) {
	if draining {
		m.draining.set(1)
		return
	}
	m.draining.set(0)
}

// ObserveDrain records a completed drain and whether the deadline forced it.
func (m *Metrics) ObserveDrain(duration time.Duration, forced bool) {
	m.drainDuration.set(duration.Seconds())
	if forced {
		m.drainForced.add(1)
	}
}
