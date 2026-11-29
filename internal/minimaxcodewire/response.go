package minimaxcodewire

import (
	"encoding/json"
	"math"
	"regexp"
)

var quota = regexp.MustCompile("(?i)insufficient|balance|credit|quota|exhaust|limit|余额|积分|额度|不足|用完|上限")

// ClassifyRefusal matches the reference status/keyword rule on the *raw*
// provider body, not just a JSON message field. It does not echo provider
// text, trigger account switching, or retry an ambiguous dispatch. A native
// 429 is untouched; rewritten=true is only the provider-specific rewrite.
func ClassifyRefusal(status int, body []byte) (mapped int, rewritten bool, err error) {
	if status < 100 || status > 599 {
		return 0, false, errWire
	}
	if status != 402 && status != 403 {
		return status, false, nil
	}
	if len(body) > maxBody {
		return 0, false, errWire
	}
	if quota.Match(body) {
		return 429, true, nil
	}
	return status, false, nil
}

// Usage carries provider-reported counters. Absent counters are nil; true
// zero is distinct from missing data. Cache components are only added when
// present. OpenAI totals require confirmed input and output counts.
type Usage struct{ Input, Output, CacheRead, CacheCreation *int64 }

func (u Usage) Totals() (prompt, total int64, ok bool) {
	if u.Input == nil || u.Output == nil {
		return
	}
	prompt = *u.Input
	if prompt < 0 {
		return 0, 0, false
	}
	for _, n := range []*int64{u.CacheRead, u.CacheCreation} {
		if n != nil {
			if *n < 0 || *n > math.MaxInt64-prompt {
				return 0, 0, false
			}
			prompt += *n
		}
	}
	if *u.Output < 0 || *u.Output > math.MaxInt64-prompt {
		return 0, 0, false
	}
	return prompt, prompt + *u.Output, true
}
func mergeUsage(u Usage, raw json.RawMessage) (Usage, error) {
	if raw == nil {
		return u, nil
	}
	o, err := object(raw)
	if err != nil {
		return Usage{}, err
	}
	for _, p := range []struct {
		name string
		f    **int64
	}{
		{"input_tokens", &u.Input}, {"output_tokens", &u.Output}, {"cache_read_input_tokens", &u.CacheRead}, {"cache_creation_input_tokens", &u.CacheCreation},
	} {
		if r, ok := o[p.name]; ok {
			var n int64
			if len(r) == 0 || r[0] < '0' || r[0] > '9' || json.Unmarshal(r, &n) != nil {
				return Usage{}, errWire
			}
			*p.f = &n
		}
	}
	return u, nil
}

// MessageUsage extracts accounting from a validated non-streaming Messages
// response. It never estimates usage from text or tool deltas.
func MessageUsage(raw []byte) (Usage, error) {
	o, e := object(raw)
	if e != nil || text(o["type"]) != "message" || o["error"] != nil {
		return Usage{}, errWire
	}
	return mergeUsage(Usage{}, o["usage"])
}

// StreamUsage is a per-request accounting observer for already decoded SSE
// data payloads (not a frame parser). Do not share one between connections.
// Missing message_stop never seals accounting even if output counts arrived.
type StreamUsage struct {
	started, terminal, failed bool
	value                     Usage
}

func (s *StreamUsage) Observe(raw []byte) error {
	if s.terminal || s.failed {
		s.failed = true
		return errWire
	}
	err := s.observe(raw)
	if err != nil {
		s.failed = true
	}
	return err
}
func (s *StreamUsage) observe(raw []byte) error {
	o, e := object(raw)
	if e != nil {
		return e
	}
	switch text(o["type"]) {
	case "ping":
		return nil
	case "message_start":
		if s.started {
			return errWire
		}
		m, e := object(o["message"])
		if e != nil || text(m["type"]) != "message" {
			return errWire
		}
		v, e := mergeUsage(Usage{}, m["usage"])
		if e != nil {
			return e
		}
		s.value = v
		s.started = true
	case "message_delta":
		if !s.started {
			return errWire
		}
		v, e := mergeUsage(s.value, o["usage"])
		if e != nil {
			return e
		}
		s.value = v
	case "content_block_start", "content_block_delta", "content_block_stop":
		if !s.started {
			return errWire
		}
	case "message_stop":
		if !s.started {
			return errWire
		}
		s.terminal = true
	default:
		return errWire
	}
	return nil
}

// Completed is false after a truncated stream, provider error or caller
// cancellation. The HTTP owner, not this passive observer, closes the body.
func (s StreamUsage) Completed() (Usage, bool) {
	if !s.terminal || s.failed {
		return Usage{}, false
	}
	return s.value, true
}
