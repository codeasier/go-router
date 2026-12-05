package apierr

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/codeasier/go-router/internal/observability"
)

const id = "0123456789abcdef0123456789abcdef"

func identified() context.Context { return observability.WithRequestID(context.Background(), id) }

func TestObjectWithoutIdentifierKeepsTheExistingBytes(t *testing.T) {
	got := Object(context.Background(), Pair("type", "invalid_request_error"), Pair("message", "protocol conversion failed"))
	want := `{"error":{"type":"invalid_request_error","message":"protocol conversion failed"}}`
	if string(got) != want {
		t.Fatalf("object = %s, want %s", got, want)
	}
	if got := Object(nil, Pair("code", "route_not_found")); string(got) != `{"error":{"code":"route_not_found"}}` {
		t.Fatalf("nil context object = %s", got)
	}
	if got := Object(context.Background()); string(got) != `{"error":{}}` {
		t.Fatalf("empty object = %s", got)
	}
}

func TestObjectAppendsTheIdentifierInsideTheErrorObject(t *testing.T) {
	got := Object(identified(), Pair("type", "api_error"), Pair("message", "Trae request not completed"))
	want := `{"error":{"type":"api_error","message":"Trae request not completed","request_id":"` + id + `"}}`
	if string(got) != want {
		t.Fatalf("object = %s, want %s", got, want)
	}
	var decoded struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Error["request_id"] != id || decoded.Error["message"] != "Trae request not completed" {
		t.Fatalf("decoded = %#v", decoded.Error)
	}
}

func TestFlatAppendsTheIdentifierAtTheTopLevel(t *testing.T) {
	if got := Flat(context.Background(), Pair("type", "error"), Pair("code", "upstream_incomplete")); string(got) != `{"type":"error","code":"upstream_incomplete"}` {
		t.Fatalf("flat = %s", got)
	}
	want := `{"type":"error","code":"upstream_incomplete","request_id":"` + id + `"}`
	if got := Flat(identified(), Pair("type", "error"), Pair("code", "upstream_incomplete")); string(got) != want {
		t.Fatalf("flat = %s, want %s", got, want)
	}
}

func TestDetailLeavesTheMapAloneWithoutAnIdentifier(t *testing.T) {
	detail := map[string]string{"message": "invalid upstream response"}
	got := Detail(context.Background(), detail)
	if !reflect.DeepEqual(got, detail) {
		t.Fatalf("detail = %#v, want %#v", got, detail)
	}
	if got := Detail(nil, nil); got != nil {
		t.Fatalf("nil detail = %#v, want nil", got)
	}
}

func TestDetailCopiesTheMapAndAddsTheIdentifier(t *testing.T) {
	detail := map[string]string{"type": "upstream_refused"}
	got := Detail(identified(), detail)
	if got["request_id"] != id || got["type"] != "upstream_refused" || len(got) != 2 {
		t.Fatalf("detail = %#v", got)
	}
	if _, leaked := detail[requestIDKey]; leaked || len(detail) != 1 {
		t.Fatalf("input map was modified: %#v", detail)
	}
	if got := Detail(identified(), nil); len(got) != 1 || got[requestIDKey] != id {
		t.Fatalf("nil detail = %#v", got)
	}
}

func TestValuesAreEscaped(t *testing.T) {
	hostile := "quote\" backslash\\ newline\n tab\t control\x01 unicode\u2028"
	got := Object(identified(), Pair("message", hostile))
	var decoded struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("unmarshal %s: %v", got, err)
	}
	if decoded.Error["message"] != hostile || decoded.Error["request_id"] != id {
		t.Fatalf("decoded = %#v", decoded.Error)
	}
}

func TestAnExplicitIdentifierFieldIsNotDuplicated(t *testing.T) {
	got := Object(identified(), Pair("message", "unauthorized"), Field{requestIDKey, "pinned"})
	want := `{"error":{"message":"unauthorized","request_id":"pinned"}}`
	if string(got) != want {
		t.Fatalf("object = %s, want %s", got, want)
	}
}

func TestFrameAndDataShapes(t *testing.T) {
	body := Object(context.Background(), Pair("message", "upstream response interrupted"))
	if got := Frame("error", body); string(got) != "event: error\ndata: "+string(body)+"\n\n" {
		t.Fatalf("frame = %q", got)
	}
	if got := Data(body); string(got) != "data: "+string(body)+"\n\n" {
		t.Fatalf("data = %q", got)
	}
}
