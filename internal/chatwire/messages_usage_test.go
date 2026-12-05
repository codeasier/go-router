package chatwire

import (
	"encoding/json"
	"testing"
)

func TestConfirmedMessagesUsageReadsReportedCounters(t *testing.T) {
	for _, tc := range []struct {
		raw                            string
		input, output, creation, cache *int64
	}{
		{`{"input_tokens":36,"output_tokens":13}`, ptr(36), ptr(13), nil, nil},
		{`{"input_tokens":0,"output_tokens":0}`, ptr(0), ptr(0), nil, nil},
		{`{"input_tokens":36,"output_tokens":13,"cache_read_input_tokens":4}`, ptr(36), ptr(13), nil, ptr(4)},
		{`{"input_tokens":36,"output_tokens":13,"cache_creation_input_tokens":7,"cache_read_input_tokens":4}`, ptr(36), ptr(13), ptr(7), ptr(4)},
		{`{"input_tokens":36,"output_tokens":13,"cache_read_input_tokens":0}`, ptr(36), ptr(13), nil, ptr(0)},
		// Extension members are not interpreted, and a total is never read.
		{`{"input_tokens":36,"output_tokens":13,"total_tokens":49,"service_tier":"standard"}`, ptr(36), ptr(13), nil, nil},
	} {
		u := ConfirmedMessagesUsage(json.RawMessage(tc.raw))
		if u == nil {
			t.Fatalf("usage unknown for %s", tc.raw)
		}
		if !samePtr(u.InputTokens, tc.input) || !samePtr(u.OutputTokens, tc.output) ||
			!samePtr(u.CacheCreationInputTokens, tc.creation) || !samePtr(u.CacheReadInputTokens, tc.cache) {
			t.Fatalf("counters = %+v for %s", u, tc.raw)
		}
	}
}

func TestConfirmedMessagesUsageLeavesUntrustworthyCountersUnknown(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"input_tokens":36}`,
		`{"output_tokens":13}`,
		`{"input_tokens":36,"output_tokens":null}`,
		`{"input_tokens":null,"output_tokens":13}`,
		`{"input_tokens":-1,"output_tokens":13}`,
		`{"input_tokens":36,"output_tokens":1.5}`,
		`{"input_tokens":"36","output_tokens":13}`,
		`{"input_tokens":36,"output_tokens":13,"input_tokens":36}`,
		`{"input_tokens":36,"Input_tokens":36,"output_tokens":13}`,
		`[]`,
		`null`,
		``,
	} {
		if u := ConfirmedMessagesUsage(json.RawMessage(raw)); u != nil {
			t.Fatalf("untrustworthy usage became counters for %s: %+v", raw, u)
		}
	}
}

func TestMessagesCacheDegradesWithoutInvalidatingCoreCounters(t *testing.T) {
	for _, raw := range []string{
		`{"input_tokens":36,"output_tokens":13,"cache_read_input_tokens":-1}`,
		`{"input_tokens":36,"output_tokens":13,"cache_read_input_tokens":"4"}`,
		`{"input_tokens":36,"output_tokens":13,"cache_read_input_tokens":4,"cache_read_input_tokens":4}`,
		`{"input_tokens":36,"output_tokens":13,"Cache_Read_Input_Tokens":4}`,
	} {
		u := ConfirmedMessagesUsage(json.RawMessage(raw))
		if u == nil || *u.InputTokens != 36 || *u.OutputTokens != 13 {
			t.Fatalf("core counters lost for %s: %+v", raw, u)
		}
		if u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil {
			t.Fatalf("untrustworthy cache counter became a number for %s: %+v", raw, u)
		}
	}
}

func TestMessagesCoreSeparatesAbsentFromUntrustworthy(t *testing.T) {
	// A stream reports input in message_start and output in message_delta, so
	// an absent counter must stay nil without failing the read.
	input, output, ok := MessagesCore(json.RawMessage(`{"input_tokens":36}`))
	if !ok || input == nil || *input != 36 || output != nil {
		t.Fatalf("input = %v output = %v ok = %v", input, output, ok)
	}
	input, output, ok = MessagesCore(json.RawMessage(`{"output_tokens":13}`))
	if !ok || output == nil || *output != 13 || input != nil {
		t.Fatalf("input = %v output = %v ok = %v", input, output, ok)
	}
	// A present but unreadable counter is untrustworthy, never a zero.
	if _, _, ok := MessagesCore(json.RawMessage(`{"input_tokens":"36"}`)); ok {
		t.Fatal("unreadable counter reported as trustworthy")
	}
	if _, _, ok := MessagesCore(json.RawMessage(`{"input_tokens":36,"output_tokens":13,"input_tokens":36}`)); ok {
		t.Fatal("duplicated counter reported as trustworthy")
	}
}
