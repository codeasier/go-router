package openaichat

import (
	"bufio"
	"bytes"
	"encoding/json"
	"strings"

	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/chatwire"
)

// uniqueMember returns one member of an already scanned object and refuses a
// case-folded alias, so a folded "Usage" can never stand in for "usage" and
// make an ambiguous response look like a reported one.
func uniqueMember(fields map[string]json.RawMessage, name string) (json.RawMessage, bool) {
	var raw json.RawMessage
	for key, value := range fields {
		if !strings.EqualFold(key, name) {
			continue
		}
		if key != name || raw != nil {
			return nil, false
		}
		raw = value
	}
	return raw, true
}

// messagesCounterState tracks one Messages counter across a stream. The last
// statement wins, an absent counter keeps the previous statement, and a
// counter that decreases becomes untrustworthy: the endpoint is then not
// reporting a cumulative statement, so no value from it may be recorded.
type messagesCounterState struct {
	value     *int64
	untrusted bool
}

func (c *messagesCounterState) observe(value *int64) {
	if c.untrusted || value == nil {
		return
	}
	if c.value != nil && *value < *c.value {
		c.value, c.untrusted = nil, true
		return
	}
	c.value = value
}

func (c *messagesCounterState) invalidate() { c.value, c.untrusted = nil, true }

// messagesStreamUsage accumulates the counters an Anthropic Messages stream
// reports. Input arrives in message_start, output in the message_delta events,
// and either may be repeated; the last statement wins. Output only counts when
// a message_delta reported it, because the message_start output counter is a
// progress value. Nothing is recorded before message_stop, so a truncated
// stream can never contribute counters.
type messagesStreamUsage struct {
	started, stopped bool
	input, output    messagesCounterState
	creation, read   messagesCounterState
	outputFromDelta  bool
}

func (m *messagesStreamUsage) event(kind string, data []byte) {
	switch kind {
	case "message_start":
		if m.started {
			m.invalidate()
			return
		}
		m.started = true
		fields, ok := requestFields(data)
		if !ok {
			m.invalidate()
			return
		}
		message, ok := uniqueMember(fields, "message")
		if !ok {
			m.invalidate()
			return
		}
		inner, ok := requestFields(message)
		if !ok {
			m.invalidate()
			return
		}
		m.statement(inner, false)
	case "message_delta":
		if !m.started {
			m.invalidate()
			return
		}
		fields, ok := requestFields(data)
		if !ok {
			m.invalidate()
			return
		}
		m.statement(fields, true)
	case "message_stop":
		m.stopped = true
	}
}

// statement applies the usage object of one event. An event that reports no
// usage is not a statement at all; an unreadable core counter invalidates both
// core counters, and an unreadable cache counter leaves both cache counters
// unknown without touching the core pair.
func (m *messagesStreamUsage) statement(fields map[string]json.RawMessage, fromDelta bool) {
	usage, ok := uniqueMember(fields, "usage")
	if !ok {
		m.invalidate()
		return
	}
	if usage == nil {
		return
	}
	input, output, ok := chatwire.MessagesCore(usage)
	if !ok {
		m.input.invalidate()
		m.output.invalidate()
		return
	}
	m.input.observe(input)
	if output != nil {
		m.output.observe(output)
		if fromDelta && !m.output.untrusted {
			m.outputFromDelta = true
		}
	}
	creation, read, ok := chatwire.MessagesCache(usage)
	if !ok {
		m.creation.invalidate()
		m.read.invalidate()
		return
	}
	m.creation.observe(creation)
	m.read.observe(read)
}

func (m *messagesStreamUsage) invalidate() {
	m.input.invalidate()
	m.output.invalidate()
	m.creation.invalidate()
	m.read.invalidate()
}

// usage returns the validated counters of a completed stream, or nil when the
// stream did not complete or any core counter is missing or untrustworthy.
func (m *messagesStreamUsage) usage() *chatwire.MessagesUsage {
	if !m.started || !m.stopped || !m.outputFromDelta || m.input.untrusted || m.output.untrusted {
		return nil
	}
	if m.input.value == nil || m.output.value == nil {
		return nil
	}
	out := &chatwire.MessagesUsage{InputTokens: m.input.value, OutputTokens: m.output.value}
	if !m.creation.untrusted {
		out.CacheCreationInputTokens = m.creation.value
	}
	if !m.read.untrusted {
		out.CacheReadInputTokens = m.read.value
	}
	return out
}

// observedMessagesUsage reads the usage of a complete Messages response body.
func observedMessagesUsage(body []byte) *chatwire.MessagesUsage {
	fields, ok := requestFields(body)
	if !ok {
		return nil
	}
	usage, ok := uniqueMember(fields, "usage")
	if !ok || usage == nil {
		return nil
	}
	return chatwire.ConfirmedMessagesUsage(usage)
}

// observedMessagesAggregateUsage reads the usage of an upstream Messages SSE
// response that a converter already aggregated for a non-streaming client.
func observedMessagesAggregateUsage(source []byte) *chatwire.MessagesUsage {
	var stream messagesStreamUsage
	r := bufio.NewReaderSize(bytes.NewReader(source), chatwire.MaxEvent)
	remaining := len(source)
	for remaining > 0 {
		e, ok := chatwire.NextTypedEvent(r, &remaining)
		if !ok || e.Error {
			return nil
		}
		if !e.HasData {
			continue
		}
		fields, valid := requestFields(e.Data)
		kind, unique := uniqueMember(fields, "type")
		name, _ := textValue(kind)
		if !valid || !unique || name == "" || (e.Name != "" && e.Name != name) {
			return nil
		}
		stream.event(name, e.Data)
	}
	return stream.usage()
}

// usageObserver collects the original upstream usage evidence of one response
// using the contract of the protocol the upstream actually speaks. The Chat
// contract stays with the generic decoder, the Responses contract keeps its
// terminal-frame rule, and the Messages contract accumulates across events.
type usageObserver struct {
	protocol string
	messages messagesStreamUsage
}

func newUsageObserver(protocol string) *usageObserver { return &usageObserver{protocol: protocol} }

// event records one non-terminal upstream event. Only the Messages contract
// accumulates: a Responses progress counter must never become final usage.
func (o *usageObserver) event(kind string, data []byte) {
	if o.protocol == catalog.ProtocolMessages {
		o.messages.event(kind, data)
	}
}

// terminal records the upstream event that ended the stream.
func (o *usageObserver) terminal(kind string, data []byte, observation *Observation) {
	if o.protocol == catalog.ProtocolMessages {
		o.messages.event(kind, data)
		observation.MessagesUsage = o.messages.usage()
		return
	}
	observation.Usage = observedEventUsage(o.protocol, data)
}

// body records a complete upstream body, or an SSE aggregate a converter has
// already validated.
func (o *usageObserver) body(source []byte, sse bool, observation *Observation) {
	if o.protocol == catalog.ProtocolMessages {
		if sse {
			observation.MessagesUsage = observedMessagesAggregateUsage(source)
			return
		}
		observation.MessagesUsage = observedMessagesUsage(source)
		return
	}
	observation.Usage = observedAggregateUsage(o.protocol, source, sse)
}
