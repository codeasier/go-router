package dispatcher

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/chatwire"
)

func TestChatUsageMapsDetailCountersWithoutInventingThem(t *testing.T) {
	if ChatUsage(nil, &chatwire.UsageDetails{CachedPromptTokens: ptr64(5)}) != nil {
		t.Fatal("details without core usage became a usage record")
	}
	core := &chatwire.Usage{PromptTokens: 8, CompletionTokens: 3, TotalTokens: 11}
	plain := ChatUsage(core, nil)
	if plain == nil || *plain.InputTokens != 8 || *plain.OutputTokens != 3 || *plain.TotalTokens != 11 ||
		plain.CachedInput != nil || plain.ReasoningOutput != nil || plain.CacheCreation != nil {
		t.Fatalf("plain usage = %+v", plain)
	}
	detailed := ChatUsage(core, &chatwire.UsageDetails{CachedPromptTokens: ptr64(5), ReasoningCompletionTokens: ptr64(2)})
	if detailed == nil || detailed.CachedInput == nil || *detailed.CachedInput != 5 ||
		detailed.ReasoningOutput == nil || *detailed.ReasoningOutput != 2 || detailed.CacheCreation != nil {
		t.Fatalf("detailed usage = %+v", detailed)
	}
	partial := ChatUsage(core, &chatwire.UsageDetails{CachedPromptTokens: ptr64(0)})
	if partial.CachedInput == nil || *partial.CachedInput != 0 || partial.ReasoningOutput != nil {
		t.Fatalf("a reported zero must stay reported and an absent counter must stay unknown: %+v", partial)
	}
}

func TestEveryAttemptRecordsHowItsUsageWasObtained(t *testing.T) {
	for _, tc := range []struct {
		name     string
		send     bool
		complete bool
		usage    *attemptlog.Usage
		want     attemptlog.UsageSource
	}{
		{"never sent", false, false, nil, attemptlog.UsageUnknown},
		{"sent without a terminal", true, false, nil, attemptlog.UsageUnknown},
		{"terminal without usage", true, true, nil, attemptlog.UsageUnknown},
		{"terminal with validated usage", true, true, &attemptlog.Usage{OutputTokens: ptr64(3)}, attemptlog.UsageUpstream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &faultLog{}
			attempt, err := Begin(context.Background(), log, intent("usage-"+tc.name))
			if err != nil {
				t.Fatal(err)
			}
			if tc.send {
				if _, err := attempt.RoundTrip(roundTripper(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
				}), &http.Request{Method: http.MethodPost}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.complete {
				attempt.Completed(tc.usage)
			}
			outcome := attempt.Outcome()
			if outcome.UsageSource != tc.want {
				t.Fatalf("usage source = %q, want %q (outcome %+v)", outcome.UsageSource, tc.want, outcome)
			}
			if err := attempt.Finish(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUsageSourceSurvivesTheDurableRecord(t *testing.T) {
	dir, j := logFixture(t)
	attempt, err := Begin(context.Background(), j, intent("durable-usage"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := attempt.RoundTrip(roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	}), &http.Request{Method: http.MethodPost}); err != nil {
		t.Fatal(err)
	}
	attempt.Completed(ChatUsage(&chatwire.Usage{PromptTokens: 8, CompletionTokens: 3, TotalTokens: 11},
		&chatwire.UsageDetails{CachedPromptTokens: ptr64(5), ReasoningCompletionTokens: ptr64(2)}))
	if err := attempt.Finish(); err != nil {
		t.Fatal(err)
	}
	j.Close()
	reopened, err := attemptlog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	record, found, err := reopened.Lookup("durable-usage")
	if err != nil || !found || record.Outcome == nil {
		t.Fatalf("record = %+v found = %v err = %v", record, found, err)
	}
	out := record.Outcome
	if out.UsageSource != attemptlog.UsageUpstream || out.Usage == nil ||
		out.Usage.CachedInput == nil || *out.Usage.CachedInput != 5 ||
		out.Usage.ReasoningOutput == nil || *out.Usage.ReasoningOutput != 2 {
		t.Fatalf("recovered outcome = %+v", out)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func ptr64(n int64) *int64 { return &n }

func TestMessagesUsageMapsCountersWithoutInventingATotal(t *testing.T) {
	if MessagesUsage(nil) != nil {
		t.Fatal("nil usage became a usage record")
	}
	u := MessagesUsage(&chatwire.MessagesUsage{
		InputTokens:              ptr64(36),
		OutputTokens:             ptr64(13),
		CacheReadInputTokens:     ptr64(4),
		CacheCreationInputTokens: ptr64(7),
	})
	if u == nil || *u.InputTokens != 36 || *u.OutputTokens != 13 ||
		u.CachedInput == nil || *u.CachedInput != 4 || u.CacheCreation == nil || *u.CacheCreation != 7 {
		t.Fatalf("usage = %+v", u)
	}
	// Messages reports no total, and its input counter excludes the cache
	// counters, so a synthesized total would be a number nobody reported.
	if u.TotalTokens != nil || u.ReasoningOutput != nil {
		t.Fatalf("a total or reasoning counter was invented: %+v", u)
	}
	partial := MessagesUsage(&chatwire.MessagesUsage{InputTokens: ptr64(36), OutputTokens: ptr64(13)})
	if partial.CachedInput != nil || partial.CacheCreation != nil || partial.TotalTokens != nil {
		t.Fatalf("absent counters must stay unknown: %+v", partial)
	}
}
