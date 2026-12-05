package openaichat

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func observe(t *testing.T, media, body string, stream bool) (Observation, error) {
	t.Helper()
	adapter, err := New("https://provider.invalid/v1")
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := adapter.Prepare("model", []byte(`{"model":"a","messages":[],"stream":`+boolText(stream)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {media}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	return prepared.DecodeMedia(context.Background(), response, func(string, []byte) error { return nil })
}

func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

const chunk = `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"x"}}]}` + "\n\n"

func TestObservationCarriesDetailCountersNextToValidatedUsage(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens_details":{"reasoning_tokens":2}}`
	for _, tc := range []struct {
		name, media, body string
		stream            bool
	}{
		{"non-streaming", "application/json", `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"x"}}],` + usage + `}`, false},
		{"streaming", "text/event-stream", chunk + `data: {"object":"chat.completion.chunk","choices":[],` + usage + `}` + "\n\ndata: [DONE]\n\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation, err := observe(t, tc.media, tc.body, tc.stream)
			if err != nil || !observation.Complete || observation.Usage == nil {
				t.Fatalf("observation = %+v err = %v", observation, err)
			}
			d := observation.UsageDetails
			if d == nil || d.CachedPromptTokens == nil || *d.CachedPromptTokens != 5 ||
				d.ReasoningCompletionTokens == nil || *d.ReasoningCompletionTokens != 2 {
				t.Fatalf("details = %+v", d)
			}
		})
	}
}

func TestObservationReportsNoDetailsWithoutValidatedUsage(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"no usage at all", `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"x"}}]}`},
		{"inconsistent core counters", `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"x"}}],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":12,"prompt_tokens_details":{"cached_tokens":5}}}`},
		{"untrustworthy detail member", `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"x"}}],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":-1}}}`},
		{"details without core counters", `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"x"}}],"usage":{"prompt_tokens_details":{"cached_tokens":5}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation, err := observe(t, "application/json", tc.body, false)
			if err != nil || !observation.Complete {
				t.Fatalf("observation = %+v err = %v", observation, err)
			}
			if observation.UsageDetails != nil {
				t.Fatalf("details = %+v, want unknown", observation.UsageDetails)
			}
		})
	}
}

func TestObservationKeepsCoreUsageWhenOnlyDetailsAreAbsent(t *testing.T) {
	observation, err := observe(t, "application/json",
		`{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"x"}}],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11}}`, false)
	if err != nil || observation.Usage == nil || observation.Usage.TotalTokens != 11 {
		t.Fatalf("observation = %+v err = %v", observation, err)
	}
	if observation.UsageDetails != nil {
		t.Fatalf("details = %+v, want unknown", observation.UsageDetails)
	}
}
