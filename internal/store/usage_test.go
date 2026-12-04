package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"
)

type usageEvent struct {
	id         string
	occurredAt string
	connection string
	provider   string
	model      string
	input      *int64
	output     *int64
	total      *int64
}

func usageStore(t *testing.T, events ...usageEvent) *Store {
	t.Helper()
	s := openMigrated(t, Options{Path: newPath(t)})
	t.Cleanup(func() { s.Close() })
	if len(events) == 0 {
		return s
	}
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		for _, e := range events {
			var input, output, total any
			if e.input != nil {
				input = *e.input
			}
			if e.output != nil {
				output = *e.output
			}
			if e.total != nil {
				total = *e.total
			}
			if _, err := tx.ExecContext(context.Background(),
				`INSERT INTO usage_events (id, occurred_at, request_id, attempt_id, connection_id, provider, model,
				 input_tokens, output_tokens, total_tokens, usage_source, created_at)
				 VALUES (?, ?, 'req', 'attempt', ?, ?, ?, ?, ?, ?, 'observed', ?)`,
				e.id, e.occurredAt, e.connection, e.provider, e.model, input, output, total, e.occurredAt); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed usage events: %v", err)
	}
	return s
}

func counter(t *testing.T, value *int64) int64 {
	t.Helper()
	if value == nil {
		t.Fatal("counter is unknown, want a value")
	}
	return *value
}

func TestUsageSummaryGroupsBySelectedKey(t *testing.T) {
	ctx := context.Background()
	at := func(offset int) string {
		return time.Date(2026, 12, 4, 10, 0, offset, 0, time.UTC).Format(time.RFC3339Nano)
	}
	s := usageStore(t,
		usageEvent{id: "e1", occurredAt: at(0), connection: "c1", provider: "p1", model: "m1", input: ptr(int64(3)), output: ptr(int64(4)), total: ptr(int64(7))},
		usageEvent{id: "e2", occurredAt: at(5), connection: "c1", provider: "p1", model: "m2", input: ptr(int64(1)), output: ptr(int64(2)), total: ptr(int64(3))},
		usageEvent{id: "e3", occurredAt: at(9), connection: "c2", provider: "p2", model: "m1", input: ptr(int64(10)), output: ptr(int64(20)), total: ptr(int64(30))},
	)
	window := UsageWindow{
		Since: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 12, 4, 10, 0, 9, 0, time.UTC),
	}

	byConnection, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize by connection: %v", err)
	}
	if byConnection.GroupBy != UsageByConnection || byConnection.Truncated || len(byConnection.Groups) != 2 {
		t.Fatalf("summary = %+v", byConnection)
	}
	first, second := byConnection.Groups[0], byConnection.Groups[1]
	if first.Key != "c1" || first.Events != 2 || counter(t, first.InputTokens) != 4 ||
		counter(t, first.OutputTokens) != 6 || counter(t, first.TotalTokens) != 10 {
		t.Errorf("c1 group = %+v", first)
	}
	if !first.FirstEventAt.Equal(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)) ||
		!first.LastEventAt.Equal(time.Date(2026, 12, 4, 10, 0, 5, 0, time.UTC)) {
		t.Errorf("c1 bounds = %s..%s", first.FirstEventAt, first.LastEventAt)
	}
	if second.Key != "c2" || second.Events != 1 || counter(t, second.TotalTokens) != 30 {
		t.Errorf("c2 group = %+v", second)
	}

	byProvider, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByProvider, window)
	if err != nil {
		t.Fatalf("summarize by provider: %v", err)
	}
	if len(byProvider.Groups) != 2 || byProvider.Groups[0].Key != "p1" || byProvider.Groups[1].Key != "p2" {
		t.Errorf("provider groups = %+v", byProvider.Groups)
	}

	byModel, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByModel, window)
	if err != nil {
		t.Fatalf("summarize by model: %v", err)
	}
	if len(byModel.Groups) != 2 || byModel.Groups[0].Key != "m1" || byModel.Groups[0].Events != 2 ||
		counter(t, byModel.Groups[0].TotalTokens) != 37 {
		t.Errorf("model groups = %+v", byModel.Groups)
	}
}

func TestUsageSummaryMissingCounterStaysUnknown(t *testing.T) {
	ctx := context.Background()
	occurred := "2026-12-04T10:00:00Z"
	s := usageStore(t,
		usageEvent{id: "e1", occurredAt: occurred, connection: "c1", provider: "p1", model: "m1", input: ptr(int64(3)), output: ptr(int64(4)), total: ptr(int64(7))},
		usageEvent{id: "e2", occurredAt: occurred, connection: "c1", provider: "p1", model: "m1", input: nil, output: ptr(int64(1)), total: ptr(int64(1))},
		usageEvent{id: "e3", occurredAt: occurred, connection: "c2", provider: "p1", model: "m1", input: ptr(int64(5)), output: ptr(int64(5)), total: ptr(int64(10))},
	)
	window := UsageWindow{
		Since: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC),
	}
	summary, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if len(summary.Groups) != 2 {
		t.Fatalf("groups = %+v", summary.Groups)
	}
	incomplete, complete := summary.Groups[0], summary.Groups[1]
	if incomplete.Key != "c1" || incomplete.Events != 2 {
		t.Fatalf("incomplete group = %+v", incomplete)
	}
	if incomplete.InputTokens != nil {
		t.Errorf("input tokens = %d, want unknown", *incomplete.InputTokens)
	}
	if counter(t, incomplete.OutputTokens) != 5 || counter(t, incomplete.TotalTokens) != 8 {
		t.Errorf("known counters = %+v", incomplete)
	}
	if complete.Key != "c2" || complete.InputTokens == nil || complete.OutputTokens == nil || complete.TotalTokens == nil {
		t.Errorf("complete group = %+v", complete)
	}
}

func TestUsageSummaryOverflowStaysUnknown(t *testing.T) {
	ctx := context.Background()
	occurred := "2026-12-04T10:00:00Z"
	s := usageStore(t,
		usageEvent{id: "e1", occurredAt: occurred, connection: "c1", provider: "p1", model: "m1", input: ptr(int64(math.MaxInt64)), output: ptr(int64(1)), total: ptr(int64(1))},
		usageEvent{id: "e2", occurredAt: occurred, connection: "c1", provider: "p1", model: "m1", input: ptr(int64(1)), output: ptr(int64(1)), total: ptr(int64(1))},
	)
	window := UsageWindow{
		Since: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC),
	}
	summary, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if len(summary.Groups) != 1 {
		t.Fatalf("groups = %+v", summary.Groups)
	}
	group := summary.Groups[0]
	if group.Events != 2 || group.InputTokens != nil {
		t.Errorf("overflowing counter = %+v, want unknown", group)
	}
	if counter(t, group.OutputTokens) != 2 || counter(t, group.TotalTokens) != 2 {
		t.Errorf("unaffected counters = %+v", group)
	}
}

func TestUsageSummaryWindowIsInclusiveAndExact(t *testing.T) {
	ctx := context.Background()
	s := usageStore(t,
		usageEvent{id: "before", occurredAt: "2026-12-04T09:59:59.999999999Z", connection: "c1", provider: "p1", model: "m1", total: ptr(int64(1))},
		usageEvent{id: "since", occurredAt: "2026-12-04T10:00:00Z", connection: "c1", provider: "p1", model: "m1", total: ptr(int64(2))},
		// Mixed fractional precision must not be ordered lexicographically:
		// "…00.5Z" sorts before "…00Z" as text but happens after it.
		usageEvent{id: "fraction", occurredAt: "2026-12-04T10:00:00.5Z", connection: "c1", provider: "p1", model: "m1", total: ptr(int64(4))},
		usageEvent{id: "until", occurredAt: "2026-12-04T10:00:01Z", connection: "c1", provider: "p1", model: "m1", total: ptr(int64(8))},
		usageEvent{id: "after", occurredAt: "2026-12-04T10:00:01.000000001Z", connection: "c1", provider: "p1", model: "m1", total: ptr(int64(16))},
	)
	window := UsageWindow{
		Since: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 12, 4, 10, 0, 1, 0, time.UTC),
	}
	summary, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if len(summary.Groups) != 1 {
		t.Fatalf("groups = %+v", summary.Groups)
	}
	group := summary.Groups[0]
	if group.Events != 3 || counter(t, group.TotalTokens) != 14 {
		t.Errorf("inclusive window group = %+v, want 3 events and 14 tokens", group)
	}
	if !group.FirstEventAt.Equal(window.Since) || !group.LastEventAt.Equal(window.Until) {
		t.Errorf("bounds = %s..%s, want %s..%s", group.FirstEventAt, group.LastEventAt, window.Since, window.Until)
	}
}

func TestUsageSummaryTruncatesAtGroupLimit(t *testing.T) {
	ctx := context.Background()
	events := make([]usageEvent, 0, MaxUsageGroups+1)
	for i := 0; i <= MaxUsageGroups; i++ {
		events = append(events, usageEvent{
			id:         fmt.Sprintf("e%04d", i),
			occurredAt: "2026-12-04T10:00:00Z",
			connection: fmt.Sprintf("c%04d", i),
			provider:   "p1",
			model:      "m1",
			total:      ptr(int64(1)),
		})
	}
	s := usageStore(t, events...)
	window := UsageWindow{
		Since: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC),
	}
	summary, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if !summary.Truncated || len(summary.Groups) != MaxUsageGroups {
		t.Fatalf("truncated = %v with %d groups, want true and %d", summary.Truncated, len(summary.Groups), MaxUsageGroups)
	}
	if summary.Groups[0].Key != "c0000" || summary.Groups[MaxUsageGroups-1].Key != fmt.Sprintf("c%04d", MaxUsageGroups-1) {
		t.Errorf("truncation did not keep the first keys in order: %s..%s",
			summary.Groups[0].Key, summary.Groups[MaxUsageGroups-1].Key)
	}

	exact := usageStore(t, events[:MaxUsageGroups]...)
	summary, err = Repos{}.UsageSummary(ctx, exact.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize exact limit: %v", err)
	}
	if summary.Truncated || len(summary.Groups) != MaxUsageGroups {
		t.Errorf("exactly %d keys reported truncated = %v with %d groups", MaxUsageGroups, summary.Truncated, len(summary.Groups))
	}
}

func TestUsageSummaryEmptyAndUnattributed(t *testing.T) {
	ctx := context.Background()
	window := UsageWindow{
		Since: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC),
	}
	empty, err := Repos{}.UsageSummary(ctx, usageStore(t).Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize empty: %v", err)
	}
	if empty.Groups == nil || len(empty.Groups) != 0 || empty.Truncated {
		t.Errorf("empty summary = %+v", empty)
	}

	s := usageStore(t, usageEvent{id: "e1", occurredAt: "2026-12-04T10:00:00Z", connection: "", provider: "", model: "", total: ptr(int64(2))})
	summary, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize unattributed: %v", err)
	}
	if len(summary.Groups) != 1 || summary.Groups[0].Key != "" || summary.Groups[0].Events != 1 {
		t.Errorf("unattributed group = %+v", summary.Groups)
	}
}

func TestUsageSummaryRejectsInvalidInput(t *testing.T) {
	ctx := context.Background()
	s := usageStore(t)
	since := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	until := since.Add(time.Hour)
	for name, call := range map[string]func() error{
		"unknown group by": func() error {
			_, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageGroupBy("tenant"), UsageWindow{Since: since, Until: until})
			return err
		},
		"empty group by": func() error {
			_, err := Repos{}.UsageSummary(ctx, s.Reader(), "", UsageWindow{Since: since, Until: until})
			return err
		},
		"missing since": func() error {
			_, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByConnection, UsageWindow{Until: until})
			return err
		},
		"missing until": func() error {
			_, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByConnection, UsageWindow{Since: since})
			return err
		},
		"until before since": func() error {
			_, err := Repos{}.UsageSummary(ctx, s.Reader(), UsageByConnection, UsageWindow{Since: until, Until: since})
			return err
		},
	} {
		if err := call(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

func TestUsageSummaryCountsUnparsableTimestamps(t *testing.T) {
	ctx := context.Background()
	s := usageStore(t,
		usageEvent{id: "e1", occurredAt: "not-a-timestamp", connection: "c1", provider: "p1", model: "m1", total: ptr(int64(5))},
		usageEvent{id: "e2", occurredAt: "2026-12-04T10:00:00Z", connection: "c1", provider: "p1", model: "m1", total: ptr(int64(2))},
		usageEvent{id: "e3", occurredAt: "2026-12-04 10:00:00", connection: "c2", provider: "p1", model: "m1", total: ptr(int64(9))},
	)
	window := UsageWindow{
		Since: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC),
	}
	summary, err := (Repos{}).UsageSummary(ctx, s.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("one damaged row must not fail the summary: %v", err)
	}
	if summary.Unparsable != 2 {
		t.Errorf("unparsable = %d, want 2", summary.Unparsable)
	}
	if len(summary.Groups) != 1 || summary.Groups[0].Key != "c1" || summary.Groups[0].Events != 1 ||
		counter(t, summary.Groups[0].TotalTokens) != 2 {
		t.Errorf("groups = %+v, want only the parsable c1 event", summary.Groups)
	}
}

func TestUsageSummaryStopsAtScanLimit(t *testing.T) {
	ctx := context.Background()
	original := usageScanLimit
	usageScanLimit = 4
	t.Cleanup(func() { usageScanLimit = original })

	events := make([]usageEvent, 0, 6)
	for i := 0; i < 6; i++ {
		events = append(events, usageEvent{
			id:         fmt.Sprintf("e%02d", i),
			occurredAt: "2026-12-04T10:00:00Z",
			connection: fmt.Sprintf("c%02d", i),
			provider:   "p1",
			model:      "m1",
			total:      ptr(int64(1)),
		})
	}
	s := usageStore(t, events...)
	window := UsageWindow{
		Since: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC),
	}
	summary, err := (Repos{}).UsageSummary(ctx, s.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if !summary.Truncated {
		t.Fatal("a scan that hit the limit must report truncation")
	}
	if int64(len(summary.Groups)) != usageScanLimit {
		t.Fatalf("groups = %d, want %d", len(summary.Groups), usageScanLimit)
	}
	for i, group := range summary.Groups {
		if group.Key != fmt.Sprintf("c%02d", i) {
			t.Errorf("group %d = %q, want the first keys in order", i, group.Key)
		}
	}

	// A data set inside the limit is complete.
	usageScanLimit = 6
	complete, err := (Repos{}).UsageSummary(ctx, s.Reader(), UsageByConnection, window)
	if err != nil {
		t.Fatalf("summarize inside the limit: %v", err)
	}
	if complete.Truncated || len(complete.Groups) != 6 {
		t.Errorf("complete summary = %d groups, truncated %v", len(complete.Groups), complete.Truncated)
	}
}

func TestUsageSummaryReadsInsideWriteTransaction(t *testing.T) {
	ctx := context.Background()
	s := usageStore(t, usageEvent{id: "e1", occurredAt: "2026-12-04T10:00:00Z", connection: "c1", provider: "p1", model: "m1", total: ptr(int64(3))})
	window := UsageWindow{
		Since: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC),
	}
	err := s.Write(ctx, func(tx *sql.Tx) error {
		summary, err := Repos{}.UsageSummary(ctx, tx, UsageByConnection, window)
		if err != nil {
			return err
		}
		if len(summary.Groups) != 1 || counter(t, summary.Groups[0].TotalTokens) != 3 {
			t.Errorf("in-transaction summary = %+v", summary)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("write transaction: %v", err)
	}
}

func ptr[T any](value T) *T { return &value }
