package openaichat

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/chatwire"
)

func messageFrame(name, payload string) string {
	return "event: " + name + "\ndata: " + payload + "\n\n"
}

var (
	startFrame      = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":36,"output_tokens":0,"cache_creation_input_tokens":7,"cache_read_input_tokens":4}}}`
	blockFrame      = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`
	deltaFrame      = `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":13}}`
	stopFrame       = `{"type":"message_stop"}`
	messageBody     = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"x"}],"usage":{"input_tokens":36,"output_tokens":13,"cache_read_input_tokens":4}}`
	fullMessagesSSE = messageFrame("message_start", startFrame) + messageFrame("content_block_delta", blockFrame) + messageFrame("message_delta", deltaFrame) + messageFrame("message_stop", stopFrame)
)

func streamUsageOf(t *testing.T, frames string) *chatwire.MessagesUsage {
	t.Helper()
	var stream messagesStreamUsage
	for _, event := range strings.Split(strings.TrimSpace(frames), "\n\n") {
		fields, ok := requestFields([]byte(strings.TrimPrefix(strings.SplitN(event, "\n", 2)[1], "data: ")))
		kind, _ := textValue(fields["type"])
		if !ok || kind == "" {
			t.Fatalf("unreadable fixture event: %s", event)
		}
		stream.event(kind, []byte(strings.TrimPrefix(strings.SplitN(event, "\n", 2)[1], "data: ")))
	}
	return stream.usage()
}

func TestMessagesStreamRecordsTheFinalStatement(t *testing.T) {
	u := streamUsageOf(t, fullMessagesSSE)
	if u == nil || *u.InputTokens != 36 || *u.OutputTokens != 13 ||
		u.CacheCreationInputTokens == nil || *u.CacheCreationInputTokens != 7 ||
		u.CacheReadInputTokens == nil || *u.CacheReadInputTokens != 4 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestMessagesStreamUsesTheLastStatementPerCounter(t *testing.T) {
	// The reference translator overwrites each counter per event, so the final
	// message_delta is the endpoint's final statement for output.
	earlier := messageFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"output_tokens":5}}`)
	u := streamUsageOf(t, messageFrame("message_start", startFrame)+earlier+messageFrame("message_delta", deltaFrame)+messageFrame("message_stop", stopFrame))
	if u == nil || *u.OutputTokens != 13 {
		t.Fatalf("usage = %+v", u)
	}
	// A message_delta may also restate the input counter; a consistent or
	// larger restatement is still a statement, and it wins.
	restated := messageFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"input_tokens":40,"output_tokens":13}}`)
	u = streamUsageOf(t, messageFrame("message_start", startFrame)+restated+messageFrame("message_stop", stopFrame))
	if u == nil || *u.InputTokens != 40 || *u.OutputTokens != 13 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestMessagesStreamRefusesUntrustworthyEvidence(t *testing.T) {
	for _, tc := range []struct{ name, frames string }{
		{"output only in message_start", messageFrame("message_start", startFrame) + messageFrame("message_stop", stopFrame)},
		{"no usage at all", messageFrame("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`) + messageFrame("message_delta", `{"type":"message_delta","delta":{}}`) + messageFrame("message_stop", stopFrame)},
		{"truncated stream", messageFrame("message_start", startFrame) + messageFrame("message_delta", deltaFrame)},
		{"output decreases", messageFrame("message_start", startFrame) + messageFrame("message_delta", deltaFrame) + messageFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"output_tokens":9}}`) + messageFrame("message_stop", stopFrame)},
		{"input decreases", messageFrame("message_start", startFrame) + messageFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"input_tokens":30,"output_tokens":13}}`) + messageFrame("message_stop", stopFrame)},
		{"unreadable counter", messageFrame("message_start", startFrame) + messageFrame("message_delta", `{"type":"message_delta","delta":{},"usage":{"output_tokens":"13"}}`) + messageFrame("message_stop", stopFrame)},
		{"case folded usage", messageFrame("message_start", startFrame) + messageFrame("message_delta", `{"type":"message_delta","delta":{},"Usage":{"output_tokens":13}}`) + messageFrame("message_stop", stopFrame)},
		{"case folded message", messageFrame("message_start", `{"type":"message_start","Message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":36}}}`) + messageFrame("message_delta", deltaFrame) + messageFrame("message_stop", stopFrame)},
		{"second message_start", messageFrame("message_start", startFrame) + messageFrame("message_start", startFrame) + messageFrame("message_delta", deltaFrame) + messageFrame("message_stop", stopFrame)},
		{"delta before start", messageFrame("message_delta", deltaFrame) + messageFrame("message_start", startFrame) + messageFrame("message_stop", stopFrame)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if u := streamUsageOf(t, tc.frames); u != nil {
				t.Fatalf("untrustworthy stream produced counters: %+v", u)
			}
		})
	}
}

func TestMessagesStreamKeepsCoreCountersWhenACacheCounterIsUnreadable(t *testing.T) {
	frames := messageFrame("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":36,"cache_read_input_tokens":-1}}}`) +
		messageFrame("message_delta", deltaFrame) + messageFrame("message_stop", stopFrame)
	u := streamUsageOf(t, frames)
	if u == nil || *u.InputTokens != 36 || *u.OutputTokens != 13 {
		t.Fatalf("core counters = %+v", u)
	}
	if u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil {
		t.Fatalf("unreadable cache counter became a number: %+v", u)
	}
}

func TestMessagesBodyUsage(t *testing.T) {
	u := observedMessagesUsage([]byte(messageBody))
	if u == nil || *u.InputTokens != 36 || *u.OutputTokens != 13 ||
		u.CacheReadInputTokens == nil || *u.CacheReadInputTokens != 4 || u.CacheCreationInputTokens != nil {
		t.Fatalf("usage = %+v", u)
	}
	for _, body := range []string{
		`{"id":"msg_1","type":"message","usage":{"input_tokens":36}}`,
		`{"id":"msg_1","type":"message","Usage":{"input_tokens":36,"output_tokens":13}}`,
		`{"id":"msg_1","type":"message","usage":{"input_tokens":36,"output_tokens":13},"usage":{"input_tokens":36,"output_tokens":13}}`,
		`{"id":"msg_1","type":"message"}`,
		`[]`,
	} {
		if u := observedMessagesUsage([]byte(body)); u != nil {
			t.Fatalf("untrustworthy body produced counters for %s: %+v", body, u)
		}
	}
}

func TestMessagesAggregateUsage(t *testing.T) {
	if u := observedMessagesAggregateUsage([]byte(fullMessagesSSE)); u == nil || *u.InputTokens != 36 || *u.OutputTokens != 13 {
		t.Fatalf("usage = %+v", u)
	}
	for _, source := range []string{
		messageFrame("message_start", startFrame) + messageFrame("message_delta", deltaFrame),
		"data: " + startFrame + "\n\n",
		messageFrame("message_start", startFrame) + "event: error\ndata: {}\n\n" + messageFrame("message_delta", deltaFrame) + messageFrame("message_stop", stopFrame),
	} {
		if u := observedMessagesAggregateUsage([]byte(source)); u != nil {
			t.Fatalf("untrustworthy aggregate produced counters: %+v", u)
		}
	}
}

func nativeMessages(t *testing.T, stream bool) *VolceNativeRequest {
	t.Helper()
	return &VolceNativeRequest{Prepared: &Prepared{endpoint: "https://provider.invalid/v1/messages", body: []byte(`{}`), stream: stream}, protocol: catalog.ProtocolMessages}
}

func TestNativeMessagesLaneRecordsUsage(t *testing.T) {
	observation, err := nativeMessages(t, true).DecodeMedia(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(fullMessagesSSE)),
	}, func(string, []byte) error { return nil })
	if err != nil || !observation.Complete {
		t.Fatalf("observation = %+v err = %v", observation, err)
	}
	if observation.Usage != nil || observation.UsageDetails != nil {
		t.Fatalf("Messages usage must not be reshaped into Chat usage: %+v", observation)
	}
	u := observation.MessagesUsage
	if u == nil || *u.InputTokens != 36 || *u.OutputTokens != 13 || u.CacheCreationInputTokens == nil || *u.CacheCreationInputTokens != 7 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestNativeMessagesLaneRecordsNoUsageForATruncatedStream(t *testing.T) {
	observation, err := nativeMessages(t, true).DecodeMedia(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(messageFrame("message_start", startFrame) + messageFrame("message_delta", deltaFrame))),
	}, func(string, []byte) error { return nil })
	if err != ErrIncompleteSSE {
		t.Fatalf("err = %v, want %v", err, ErrIncompleteSSE)
	}
	if observation.MessagesUsage != nil || observation.Usage != nil || observation.Complete {
		t.Fatalf("truncated stream produced evidence: %+v", observation)
	}
}

func TestNativeMessagesLaneRecordsBodyUsage(t *testing.T) {
	observation, err := nativeMessages(t, false).DecodeMedia(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(messageBody)),
	}, func(string, []byte) error { return nil })
	if err != nil || !observation.Complete {
		t.Fatalf("observation = %+v err = %v", observation, err)
	}
	u := observation.MessagesUsage
	if u == nil || *u.InputTokens != 36 || *u.OutputTokens != 13 || observation.Usage != nil {
		t.Fatalf("usage = %+v chat usage = %+v", u, observation.Usage)
	}
}

func TestConvertedMessagesLaneRecordsUpstreamUsage(t *testing.T) {
	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	input, err := ParseVolceNative(raw)
	if err != nil {
		t.Fatal(err)
	}
	request, err := PrepareVolceConverted(context.Background(), "m", catalog.ProtocolChat, catalog.ProtocolMessages, raw, input, catalog.ModelPolicy{Protocol: catalog.ProtocolMessages}, http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	var emitted int
	observation, err := request.DecodeMedia(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(fullMessagesSSE)),
	}, func(string, []byte) error { emitted++; return nil })
	if err != nil || !observation.Complete || emitted == 0 {
		t.Fatalf("observation = %+v err = %v emitted = %d", observation, err, emitted)
	}
	// The original upstream counters are recorded, not the converted Chat ones.
	u := observation.MessagesUsage
	if u == nil || *u.InputTokens != 36 || *u.OutputTokens != 13 || observation.Usage != nil {
		t.Fatalf("usage = %+v chat usage = %+v", u, observation.Usage)
	}
}

func TestChatAndResponsesLanesAreUnchangedByTheMessagesObserver(t *testing.T) {
	// The observer only accumulates for a Messages upstream; every other
	// protocol keeps its own terminal-frame rule.
	for _, protocol := range []string{catalog.ProtocolChat, catalog.ProtocolResponses} {
		observer := newUsageObserver(protocol)
		var observation Observation
		observer.event("message_start", []byte(startFrame))
		observer.terminal("message_stop", []byte(stopFrame), &observation)
		if observation.MessagesUsage != nil || observation.Usage != nil {
			t.Fatalf("%s lane gained Messages evidence: %+v", protocol, observation)
		}
	}
}
