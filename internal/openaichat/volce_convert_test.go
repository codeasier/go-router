package openaichat

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeResponsesAggregate(t *testing.T) {
	const created = "event: response.created\r\ndata: {\"type\":\"response.created\",\r\ndata: \"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"in_progress\",\"output\":[]}}\r\n\r\n"
	const done = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"status\":\"completed\",\"output\":[]}}\n\n"
	got, err := normalizeResponsesAggregate([]byte(created + done))
	if err != nil || strings.ContainsRune(string(got), '\r') || strings.Count(string(got), "data: ") != 2 {
		t.Fatalf("aggregate input = %q, %v", got, err)
	}
	if _, err = normalizeResponsesAggregate([]byte(created)); !errors.Is(err, ErrIncompleteSSE) {
		t.Fatalf("truncated stream passed aggregation preflight: %v", err)
	}
	const sparse = "data: {\"type\":\"response.output_item.added\",\"output_index\":2147483647,\"item\":{}}\n\n"
	if _, err = normalizeResponsesAggregate([]byte(created + sparse + done)); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("sparse stream passed aggregation preflight: %v", err)
	}
}
