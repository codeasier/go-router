package codexwire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
)

var ErrIncomplete = errors.New("Codex Responses stream ended before completion")
var ErrProvider = errors.New("Codex Responses upstream reported failure")
var ErrResponse = errors.New("invalid or oversized Codex Responses stream")
var ErrCapacity = errors.New("Codex model at capacity")

const maxOutputItems = 1024
const maxStreamBytes = 32 << 20

// Usage contains only counters the upstream actually supplied. Nil does not
// mean zero, and Total is never derived from the other counters.
type Usage struct {
	Input           *int64 `json:"input_tokens,omitempty"`
	Output          *int64 `json:"output_tokens,omitempty"`
	Total           *int64 `json:"total_tokens,omitempty"`
	CachedInput     *int64 `json:"-"`
	ReasoningOutput *int64 `json:"-"`
}

func (u Usage) MarshalJSON() ([]byte, error) {
	type counts Usage
	o := struct {
		counts
		InputDetails  map[string]int64 `json:"input_tokens_details,omitempty"`
		OutputDetails map[string]int64 `json:"output_tokens_details,omitempty"`
	}{counts: counts(u)}
	if u.CachedInput != nil {
		o.InputDetails = map[string]int64{"cached_tokens": *u.CachedInput}
	}
	if u.ReasoningOutput != nil {
		o.OutputDetails = map[string]int64{"reasoning_tokens": *u.ReasoningOutput}
	}
	return json.Marshal(o)
}

type Result struct {
	ID      string            `json:"id"`
	Object  string            `json:"object"`
	Created int64             `json:"created_at"`
	Status  string            `json:"status"`
	Output  []json.RawMessage `json:"output"`
	Usage   *Usage            `json:"usage"`
	Native  json.RawMessage   `json:"-"` // bounded JSON envelope for compact only
}
type Event struct {
	Type string
	Data json.RawMessage
}

func uintField(o obj, k string) (int64, bool) {
	v, ok := o[k]
	if !ok {
		return 0, true
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	x, e := strconv.ParseInt(n.String(), 10, 64)
	return x, e == nil && x >= 0
}
func optionalCounter(o obj, k string) (*int64, bool) {
	if _, exists := o[k]; !exists {
		return nil, true
	}
	count, valid := uintField(o, k)
	if !valid {
		return nil, false
	}
	return &count, true
}

func providerFailure(m, r obj) error {
	for _, v := range []obj{m, object(m["error"]), object(r["error"])} {
		for _, key := range []string{"code", "type"} {
			switch text(v[key]) {
			case "server_is_overloaded", "service_unavailable_error", "model_at_capacity":
				return ErrCapacity
			}
		}
		if strings.EqualFold(strings.TrimSpace(text(v["message"])), "Selected model is at capacity. Please try a different model.") {
			return ErrCapacity
		}
	}
	return ErrProvider
}

// ReadCompact handles the Codex compact JSON envelope without interpreting it
// as SSE or returning an arbitrary upstream error body.
func ReadCompact(body io.ReadCloser) (Result, error) {
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	if err != nil {
		return Result{}, ErrResponse
	}
	r, err := parseObject(raw)
	if err != nil || text(r["id"]) == "" || arr(r["output"]) == nil {
		return Result{}, ErrResponse
	}
	if status := text(r["status"]); status != "" && status != "completed" || r["error"] != nil {
		return Result{}, providerFailure(nil, r)
	}
	return Result{Native: raw}, nil
}

// A token is only a line after an LF delimiter. An unterminated final line
// is not even an empty line, including a final bare CR. Unlike ScanLines,
// this split cannot turn a trailing fragment into an SSE event boundary.
func scanSSELines(p []byte, _ bool) (int, []byte, error) {
	if i := bytes.IndexByte(p, '\n'); i >= 0 {
		return i + 1, bytes.TrimSuffix(p[:i], []byte{'\r'}), nil
	}
	return 0, nil, nil
}

func validEvent(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_') {
			return false
		}
	}
	return true
}

// Read consumes a caller-owned, already-authorized upstream SSE response. It
// takes ownership of body. A nil emit requests a JSON aggregate; otherwise
// each validated event is delivered synchronously, preserving backpressure.
// It never retries and never treats [DONE], truncation, or failure as success.
// A transport's Close must interrupt Read (as net/http response bodies do).
func Read(ctx context.Context, body io.ReadCloser, emit func(Event) error) (Result, error) {
	if body == nil {
		return Result{}, ErrResponse
	}
	// Close exactly once, even when cancellation overlaps deferred cleanup.
	stop := make(chan struct{})
	after := context.AfterFunc(ctx, func() { _ = body.Close(); close(stop) })
	defer func() {
		if after() {
			_ = body.Close()
		} else {
			<-stop
		}
	}()
	if e := ctx.Err(); e != nil {
		return Result{}, e
	}
	lr := &io.LimitedReader{R: body, N: maxStreamBytes + 1}
	scanner := bufio.NewScanner(lr)
	scanner.Split(scanSSELines)
	scanner.Buffer(make([]byte, 4096), maxBody+1)
	res := Result{Object: "response", Output: []json.RawMessage{}}
	items := map[int]json.RawMessage{}
	event := ""
	var data bytes.Buffer
	frames := 0
	flush := func() (bool, error) {
		if data.Len() == 0 {
			event = ""
			return false, nil
		}
		p := bytes.TrimSpace(data.Bytes())
		if bytes.Equal(p, []byte("[DONE]")) {
			return false, ErrIncomplete
		}
		m, e := parseObject(p)
		if e != nil {
			return false, ErrResponse
		}
		typ := event
		if value, present := m["type"]; present {
			t, ok := value.(string)
			if !ok || !validEvent(t) || event != "" && event != t {
				return false, ErrResponse
			}
			typ = t
		}
		if !validEvent(typ) {
			return false, ErrResponse
		}
		frames++
		if frames > 32768 {
			return false, ErrResponse
		}
		r := object(m["response"])
		if _, present := m["response"]; present && r == nil {
			return false, ErrResponse
		}
		// Use the event's discriminator, never infer a terminal event
		// from the nested status of an otherwise nonterminal frame.
		terminal := typ == "response.completed" || typ == "response.done"
		status := ""
		if value, present := r["status"]; present {
			var ok bool
			status, ok = value.(string)
			if !ok || status == "" {
				return false, ErrResponse
			}
		}
		switch {
		case typ == "error" || typ == "response.failed" || typ == "response.incomplete":
			return false, providerFailure(m, r)
		case status == "failed" || status == "incomplete" || m["error"] != nil || r["error"] != nil:
			return false, providerFailure(m, r)
		case terminal && status != "" && status != "completed", !terminal && status == "completed":
			return false, ErrResponse
		}
		if typ == "response.created" || terminal {
			id := ""
			if value, present := r["id"]; present {
				var ok bool
				id, ok = value.(string)
				if !ok || id == "" || len(id) > 256 || res.ID != "" && res.ID != id {
					return false, ErrResponse
				}
			}
			if terminal && id == "" {
				return false, ErrResponse
			}
			if id != "" {
				res.ID = id
			}
			if _, ok := r["created_at"]; ok {
				n, ok := uintField(r, "created_at")
				if !ok {
					return false, ErrResponse
				}
				res.Created = n
			}
		}
		if typ == "response.output_item.done" {
			idx, ok := uintField(m, "output_index")
			if !ok || idx >= maxOutputItems || object(m["item"]) == nil {
				return false, ErrResponse
			}
			raw, e := json.Marshal(m["item"])
			if e != nil {
				return false, ErrResponse
			}
			if prior, exists := items[int(idx)]; exists && !bytes.Equal(raw, prior) {
				return false, ErrResponse
			}
			items[int(idx)] = raw
		}
		if terminal {
			if u, exists := r["usage"]; exists && u != nil {
				usage := object(u)
				if usage == nil {
					return false, ErrResponse
				}
				in, o1 := optionalCounter(usage, "input_tokens")
				out, o2 := optionalCounter(usage, "output_tokens")
				total, o3 := optionalCounter(usage, "total_tokens")
				cached, o4 := optionalCounter(object(usage["input_tokens_details"]), "cached_tokens")
				reasoning, o5 := optionalCounter(object(usage["output_tokens_details"]), "reasoning_tokens")
				if !o1 || !o2 || !o3 || !o4 || !o5 {
					return false, ErrResponse
				}
				res.Usage = &Usage{Input: in, Output: out, Total: total, CachedInput: cached, ReasoningOutput: reasoning}
			}
			// Some successful streams send complete items only in the terminal
			// snapshot. Explicit per-index item events still take precedence.
			output := arr(r["output"])
			if len(output) > maxOutputItems {
				return false, ErrResponse
			}
			for i, v := range output {
				if _, exists := items[i]; !exists && object(v) != nil {
					items[i], _ = json.Marshal(v)
				}
			}
			res.Status = "completed"
			biggest := -1
			for i := range items {
				if i > biggest {
					biggest = i
				}
			}
			for i := 0; i <= biggest; i++ {
				v, ok := items[i]
				if !ok {
					v = json.RawMessage(`{"type":"message","content":[],"role":"assistant"}`)
				}
				res.Output = append(res.Output, v)
			}
		}
		if e := ctx.Err(); e != nil {
			return false, e
		}
		if emit != nil {
			if e := emit(Event{Type: typ, Data: bytes.Clone(p)}); e != nil {
				return false, e
			}
			if e := ctx.Err(); e != nil {
				return false, e
			}
		}
		data.Reset()
		event = ""
		return terminal, nil
	}
	for scanner.Scan() {
		if e := ctx.Err(); e != nil {
			return Result{}, e
		}
		if lr.N <= 0 {
			return Result{}, ErrResponse
		}
		line := scanner.Text()
		if line == "" {
			done, e := flush()
			if e != nil {
				return Result{}, e
			}
			if done {
				return res, nil
			}
			continue
		}
		field, v, found := strings.Cut(line, ":")
		if !found {
			v = ""
		}
		v = strings.TrimPrefix(v, " ")
		switch field {
		case "event":
			if event != "" || !validEvent(v) {
				return Result{}, ErrResponse
			}
			event = v
		case "data":
			if data.Len()+len(v)+1 > maxBody {
				return Result{}, ErrResponse
			}
			if data.Len() != 0 {
				data.WriteByte('\n')
			}
			data.WriteString(v)
		}
	}
	if e := ctx.Err(); e != nil {
		return Result{}, e
	}
	if scanner.Err() != nil || lr.N <= 0 {
		return Result{}, ErrResponse
	}
	// EOF is not an implicit event separator. In particular, a fully
	// readable terminal payload followed by EOF can still be truncated.
	return Result{}, ErrIncomplete
}
