//go:build linux || darwin

package attemptlog

import (
	"errors"
	"testing"
)

func TestUsageSourceValidation(t *testing.T) {
	zero := int64(0)
	usage := &Usage{OutputTokens: &zero}
	for _, tc := range []struct {
		name string
		out  Outcome
		want bool
	}{
		{"legacy record without a source", Outcome{Execution: Executed, Complete: true, Usage: usage}, true},
		{"legacy record without usage", Outcome{Execution: Unknown}, true},
		{"upstream with validated usage", Outcome{Execution: Executed, Complete: true, Usage: usage, UsageSource: UsageUpstream}, true},
		{"unknown without usage", Outcome{Execution: Executed, Complete: true, UsageSource: UsageUnknown}, true},
		{"unknown without a terminal", Outcome{Execution: Unknown, UsageSource: UsageUnknown}, true},
		{"upstream without usage", Outcome{Execution: Executed, Complete: true, UsageSource: UsageUpstream}, false},
		{"upstream without execution", Outcome{Execution: Unknown, UsageSource: UsageUpstream}, false},
		{"unknown with usage", Outcome{Execution: Executed, Complete: true, Usage: usage, UsageSource: UsageUnknown}, false},
		{"unknown value", Outcome{Execution: Executed, Complete: true, UsageSource: UsageSource("estimated")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.out.valid(); got != tc.want {
				t.Fatalf("valid() = %v, want %v for %+v", got, tc.want, tc.out)
			}
		})
	}
}

func TestMessagesShapedUsageIsValidUpstreamEvidence(t *testing.T) {
	// A Messages upstream reports no total, and its input counter excludes the
	// cache counters. The record must stay valid evidence without a total and
	// without zero-filling anything.
	in, out, cached, created := int64(36), int64(13), int64(4), int64(7)
	usage := &Usage{InputTokens: &in, OutputTokens: &out, CachedInput: &cached, CacheCreation: &created}
	if usage.TotalTokens != nil {
		t.Fatal("fixture must not report a total")
	}
	outcome := Outcome{Execution: Executed, Complete: true, Usage: usage, UsageSource: UsageUpstream}
	if !outcome.valid() {
		t.Fatal("Messages usage without a total was rejected")
	}
	if usage.TotalTokens != nil {
		t.Fatal("validation invented a total")
	}
}

func TestUsageSourceIsRejectedAndFences(t *testing.T) {
	for _, out := range []Outcome{
		{Execution: Executed, Complete: true, UsageSource: UsageUpstream},
		{Execution: Executed, Complete: true, Usage: &Usage{}, UsageSource: UsageUnknown},
		{Execution: Executed, Complete: true, UsageSource: UsageSource("upstream-ish")},
	} {
		j, err := Create(privateDir(t))
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close()
		if err := j.RecordIntent(fixture("one")); err != nil {
			t.Fatal(err)
		}
		if err := j.RecordOutcome("one", out); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid usage source accepted: %+v (%v)", out, err)
		}
		if err := j.RecordIntent(fixture("later")); !errors.Is(err, ErrUnavailable) {
			t.Fatal("invalid required outcome did not fence")
		}
	}
}

func TestLegacyRecordWithoutUsageSourceStillRecovers(t *testing.T) {
	dir := privateDir(t)
	j, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.RecordIntent(fixture("legacy")); err != nil {
		t.Fatal(err)
	}
	// An outcome written by a build that predates the field.
	if err := j.RecordOutcome("legacy", Outcome{Execution: Executed, Complete: true, Usage: &Usage{OutputTokens: ptrInt64(3)}}); err != nil {
		t.Fatal(err)
	}
	j.Close()
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	record, found, err := reopened.Lookup("legacy")
	if err != nil || !found || record.Outcome == nil || record.Outcome.UsageSource != "" {
		t.Fatalf("legacy record = %+v found = %v err = %v", record, found, err)
	}
	if record.Outcome.Usage == nil || record.Outcome.Usage.OutputTokens == nil || *record.Outcome.Usage.OutputTokens != 3 {
		t.Fatalf("legacy usage lost: %+v", record.Outcome.Usage)
	}
}

func ptrInt64(n int64) *int64 { return &n }
