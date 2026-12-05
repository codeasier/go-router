package chatwire

import "testing"

func detailsFor(t *testing.T, usage string) *UsageDetails {
	t.Helper()
	p, ok := ParsePayload([]byte(`{"object":"chat.completion","choices":[{"index":0}],"usage":`+usage+`}`), "chat.completion")
	if !ok {
		t.Fatalf("payload rejected: %s", usage)
	}
	return p.ConfirmedUsageDetails()
}

func TestConfirmedUsageDetailsReadsReportedCounters(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		cached      *int64
		reasoning   *int64
	}{
		{"both", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens_details":{"reasoning_tokens":2}}`, ptr(5), ptr(2)},
		{"cached only", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":5}}`, ptr(5), nil},
		{"reasoning only", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"completion_tokens_details":{"reasoning_tokens":2}}`, nil, ptr(2)},
		{"zero is a reported value", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}`, ptr(0), ptr(0)},
		{"extra detail members are ignored", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":5,"audio_tokens":1}}`, ptr(5), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := detailsFor(t, tc.usage)
			if got == nil {
				t.Fatal("details = nil, want reported counters")
			}
			if !samePtr(got.CachedPromptTokens, tc.cached) || !samePtr(got.ReasoningCompletionTokens, tc.reasoning) {
				t.Fatalf("details = %+v, want cached %v reasoning %v", got, show(tc.cached), show(tc.reasoning))
			}
		})
	}
}

func TestConfirmedUsageDetailsLeavesUntrustworthyCountersUnknown(t *testing.T) {
	for _, tc := range []struct{ name, usage string }{
		{"no details", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11}`},
		{"empty containers", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{},"completion_tokens_details":{}}`},
		{"null member", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":null}}`},
		{"negative member", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":-1}}`},
		{"fractional member", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":1.5}}`},
		{"string member", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"completion_tokens_details":{"reasoning_tokens":"2"}}`},
		{"container is not an object", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":5}`},
		{"duplicate member", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":5,"cached_tokens":6}}`},
		{"case-folded duplicate member", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":5,"Cached_Tokens":6}}`},
		{"duplicate container", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":5},"prompt_tokens_details":{"cached_tokens":6}}`},
		{"case-folded duplicate container", `{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":5},"Prompt_Tokens_Details":{"cached_tokens":6}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := detailsFor(t, tc.usage); got != nil {
				t.Fatalf("details = %+v, want unknown", got)
			}
		})
	}
}

func TestConfirmedUsageDetailsNeverInventsCoreCounters(t *testing.T) {
	p, ok := ParsePayload([]byte(`{"object":"chat.completion","choices":[{"index":0}],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":12,"prompt_tokens_details":{"cached_tokens":5}}}`), "chat.completion")
	if !ok {
		t.Fatal("payload rejected")
	}
	if p.ConfirmedUsage() != nil {
		t.Fatal("inconsistent core counters were accepted")
	}
	if got := p.ConfirmedUsageDetails(); got != nil {
		t.Fatalf("details = %+v for a payload without validated core usage", got)
	}
}

func TestConfirmedUsageDetailsRequiresAUniqueUsageObject(t *testing.T) {
	// The envelope still parses, but a duplicated usage object makes both the
	// core counters and the details unknown rather than last-wins.
	p, ok := ParsePayload([]byte(`{"object":"chat.completion","choices":[{"index":0}],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11},"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":5}}}`), "chat.completion")
	if !ok {
		t.Fatal("payload rejected")
	}
	if p.ConfirmedUsage() != nil {
		t.Fatal("ambiguous usage object produced counters")
	}
	if got := p.ConfirmedUsageDetails(); got != nil {
		t.Fatalf("details = %+v for an ambiguous usage object", got)
	}
}

func ptr(n int64) *int64 { return &n }

func samePtr(got, want *int64) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

func show(n *int64) string {
	if n == nil {
		return "unknown"
	}
	return "reported"
}
