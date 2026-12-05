package openaichat

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func streamObservation(t *testing.T, frames string) (Observation, error) {
	t.Helper()
	adapter, err := New("https://provider.invalid/v1")
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := adapter.Prepare("model", []byte(`{"model":"a","messages":[],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	return prepared.DecodeMedia(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(frames)),
	}, func(string, []byte) error { return nil })
}

func dataFrame(payload string) string { return "data: " + payload + "\n\n" }

const (
	contentChunk = `{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"x"}}]}`
	usageChunk   = `{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"x"}}],"usage":{"prompt_tokens":36,"completion_tokens":13,"total_tokens":49,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":11}}}`
	usageOnly    = `{"object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":36,"completion_tokens":13,"total_tokens":49}}`
)

func TestGenericStreamAcceptsUsageFromTheLastContentFrame(t *testing.T) {
	observation, err := streamObservation(t, dataFrame(contentChunk)+dataFrame(usageChunk)+"data: [DONE]\n\n")
	if err != nil || !observation.Complete {
		t.Fatalf("observation = %+v err = %v", observation, err)
	}
	if observation.Usage == nil || observation.Usage.PromptTokens != 36 || observation.Usage.CompletionTokens != 13 || observation.Usage.TotalTokens != 49 {
		t.Fatalf("usage = %+v", observation.Usage)
	}
	d := observation.UsageDetails
	if d == nil || d.CachedPromptTokens == nil || *d.CachedPromptTokens != 0 || d.ReasoningCompletionTokens == nil || *d.ReasoningCompletionTokens != 11 {
		t.Fatalf("details = %+v", d)
	}
}

func TestGenericStreamRefusesUsageThatIsNotTheFinalStatement(t *testing.T) {
	for _, tc := range []struct{ name, frames string }{
		{"earlier frame only", dataFrame(usageChunk) + dataFrame(contentChunk) + "data: [DONE]\n\n"},
		{"invalid counters on the last frame", dataFrame(contentChunk) + dataFrame(`{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"x"}}],"usage":{"prompt_tokens":36,"completion_tokens":13,"total_tokens":50}}`) + "data: [DONE]\n\n"},
		{"no usage anywhere", dataFrame(contentChunk) + "data: [DONE]\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation, err := streamObservation(t, tc.frames)
			if err != nil || !observation.Complete {
				t.Fatalf("observation = %+v err = %v", observation, err)
			}
			if observation.Usage != nil || observation.UsageDetails != nil {
				t.Fatalf("usage = %+v details = %+v, want unknown", observation.Usage, observation.UsageDetails)
			}
		})
	}
}

func TestGenericStreamPrefersTheSeparateUsageFrame(t *testing.T) {
	observation, err := streamObservation(t, dataFrame(usageChunk)+dataFrame(usageOnly)+"data: [DONE]\n\n")
	if err != nil || observation.Usage == nil || observation.Usage.TotalTokens != 49 {
		t.Fatalf("observation = %+v err = %v", observation, err)
	}
	if observation.UsageDetails != nil {
		t.Fatalf("details came from the content frame instead of the usage frame: %+v", observation.UsageDetails)
	}
}

func TestTruncatedStreamRecordsNoUsage(t *testing.T) {
	observation, err := streamObservation(t, dataFrame(contentChunk)+dataFrame(usageChunk))
	if err != ErrIncompleteSSE {
		t.Fatalf("err = %v, want %v", err, ErrIncompleteSSE)
	}
	if observation.Usage != nil || observation.UsageDetails != nil || observation.Complete {
		t.Fatalf("truncated stream produced evidence: %+v", observation)
	}
}

func TestNativeStreamStillRequiresASeparateUsageFrame(t *testing.T) {
	// The native and OpenCode Go lanes keep the reference rule pinned by their
	// wire fixtures: usage on a content frame is not observed usage.
	usage, details, err := decodeStream(context.Background(),
		strings.NewReader(dataFrame(contentChunk)+dataFrame(usageChunk)+"data: [DONE]\n\n"),
		func([]byte) error { return nil }, &nativeChatResponse{})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if usage != nil || details != nil {
		t.Fatalf("native lane accepted content-frame usage: %+v %+v", usage, details)
	}
}
