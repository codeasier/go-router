package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"
)

// MaxUsageGroups bounds how many distinct keys one usage summary returns. A
// summary that would exceed it stops at the first MaxUsageGroups keys in key
// order and reports Truncated, so no operator ever reads a partial total as a
// complete one.
const MaxUsageGroups = 1000

// MaxUsageScannedRows bounds how many usage_events rows one summary may read.
// The scan cannot use an index range on occurred_at, because RFC3339 text with
// mixed fractional precision does not sort chronologically, so this cap is what
// keeps one operator request from becoming an unbounded scan and sort of the
// telemetry table.
const MaxUsageScannedRows = 200_000

// usageScanLimit is MaxUsageScannedRows as a variable so a test can exercise
// the cap without seeding two hundred thousand rows.
var usageScanLimit int64 = MaxUsageScannedRows

// UsageGroupBy selects the aggregation key of a usage summary.
type UsageGroupBy string

const (
	// UsageByConnection groups usage events by connection_id.
	UsageByConnection UsageGroupBy = "connection"
	// UsageByProvider groups usage events by provider.
	UsageByProvider UsageGroupBy = "provider"
	// UsageByModel groups usage events by model.
	UsageByModel UsageGroupBy = "model"
)

// column maps a group-by selector to its SQL column. The result is always one
// of three literals, so it can be interpolated into a query safely.
func (by UsageGroupBy) column() (string, error) {
	switch by {
	case UsageByConnection:
		return "connection_id", nil
	case UsageByProvider:
		return "provider", nil
	case UsageByModel:
		return "model", nil
	default:
		return "", fmt.Errorf("%w: usage group by %q", ErrInvalid, string(by))
	}
}

// UsageWindow bounds a summary. Both bounds are inclusive and are compared
// against the parsed occurred_at of every event, never lexicographically: a
// column holding mixed RFC3339 precisions does not sort chronologically.
type UsageWindow struct {
	Since time.Time
	Until time.Time
}

// Validate rejects a window that cannot describe a range.
func (w UsageWindow) Validate() error {
	if w.Since.IsZero() || w.Until.IsZero() {
		return fmt.Errorf("%w: usage window needs since and until", ErrInvalid)
	}
	if w.Until.Before(w.Since) {
		return fmt.Errorf("%w: usage window until precedes since", ErrInvalid)
	}
	return nil
}

// UsageGroup is one aggregated bucket. A nil counter means unknown, never a
// lower bound: one contributing event with a missing counter, or a sum that
// would overflow int64, makes the whole counter unknown. Nothing here computes
// cost, quota, settlement or price.
type UsageGroup struct {
	Key          string
	Events       int64
	InputTokens  *int64
	OutputTokens *int64
	TotalTokens  *int64
	FirstEventAt time.Time
	LastEventAt  time.Time
}

// UsageSummary is an aggregated view of usage_events for one window.
//
// Truncated means the result is incomplete: either more distinct keys exist
// than MaxUsageGroups, or the scan reached MaxUsageScannedRows before the
// window was fully covered. Unparsable counts rows whose occurred_at is not
// RFC3339; they are skipped and reported rather than failing the whole
// summary, so one damaged row cannot take the endpoint down.
type UsageSummary struct {
	GroupBy    UsageGroupBy
	Since      time.Time
	Until      time.Time
	Truncated  bool
	Unparsable int64
	Groups     []UsageGroup
}

// usageCounter accumulates one nullable counter with all-or-unknown semantics.
type usageCounter struct {
	total   int64
	seen    bool
	unknown bool
}

func (c *usageCounter) add(value sql.NullInt64) {
	c.seen = true
	if c.unknown {
		return
	}
	if !value.Valid {
		c.unknown = true
		return
	}
	if value.Int64 > math.MaxInt64-c.total {
		c.unknown = true
		return
	}
	c.total += value.Int64
}

func (c usageCounter) value() *int64 {
	if !c.seen || c.unknown {
		return nil
	}
	total := c.total
	return &total
}

type usageBucket struct {
	key                   string
	events                int64
	input, output, total  usageCounter
	firstEvent, lastEvent time.Time
}

func (b *usageBucket) group() UsageGroup {
	return UsageGroup{
		Key:          b.key,
		Events:       b.events,
		InputTokens:  b.input.value(),
		OutputTokens: b.output.value(),
		TotalTokens:  b.total.value(),
		FirstEventAt: b.firstEvent,
		LastEventAt:  b.lastEvent,
	}
}

// UsageSummary aggregates usage_events for one window. It reads through q, so
// a caller can summarize from the reader pool or inside a write transaction.
//
// The window is applied in Go after parsing occurred_at, because RFC3339 text
// with mixed fractional precision does not sort chronologically. That makes the
// scan a full ordered read of usage_events, bounded by MaxUsageScannedRows; a
// caller that needs a cheaper summary must narrow the data set until the writer
// contract normalizes occurred_at.
func (Repos) UsageSummary(ctx context.Context, q Queryer, by UsageGroupBy, window UsageWindow) (UsageSummary, error) {
	column, err := by.column()
	if err != nil {
		return UsageSummary{}, err
	}
	if err := window.Validate(); err != nil {
		return UsageSummary{}, err
	}
	out := UsageSummary{GroupBy: by, Since: window.Since, Until: window.Until, Groups: []UsageGroup{}}

	rows, err := q.QueryContext(ctx,
		`SELECT `+column+`, occurred_at, input_tokens, output_tokens, total_tokens
		 FROM usage_events ORDER BY `+column+`, occurred_at LIMIT ?`, usageScanLimit+1)
	if err != nil {
		return UsageSummary{}, fmt.Errorf("store: read usage events: %w", err)
	}
	defer rows.Close()

	var current *usageBucket
	var scanned int64
	for rows.Next() {
		var (
			key      string
			occurred string
			input    sql.NullInt64
			output   sql.NullInt64
			total    sql.NullInt64
		)
		if err := rows.Scan(&key, &occurred, &input, &output, &total); err != nil {
			return UsageSummary{}, fmt.Errorf("store: scan usage event: %w", err)
		}
		scanned++
		if scanned > usageScanLimit {
			out.Truncated = true
			break
		}
		at, err := time.Parse(time.RFC3339, occurred)
		if err != nil {
			out.Unparsable++
			continue
		}
		if at.Before(window.Since) || at.After(window.Until) {
			continue
		}
		if current == nil || current.key != key {
			if current != nil {
				out.Groups = append(out.Groups, current.group())
				current = nil
			}
			if len(out.Groups) == MaxUsageGroups {
				out.Truncated = true
				break
			}
			current = &usageBucket{key: key, firstEvent: at, lastEvent: at}
		}
		current.events++
		current.input.add(input)
		current.output.add(output)
		current.total.add(total)
		if at.Before(current.firstEvent) {
			current.firstEvent = at
		}
		if at.After(current.lastEvent) {
			current.lastEvent = at
		}
	}
	if err := rows.Err(); err != nil {
		return UsageSummary{}, fmt.Errorf("store: read usage events: %w", err)
	}
	if current != nil {
		out.Groups = append(out.Groups, current.group())
	}
	return out, nil
}
