package chatwire

import "encoding/json"

// MessagesUsage carries the counters an Anthropic Messages response reports.
// Messages reports no total, and its input counter excludes the cache
// counters, so nothing here may synthesize one: a total built from the input
// and output counters would silently omit the cached and created tokens and
// would look like a reported number. A nil member means the upstream did not
// report that counter, or reported it in a way this adapter refuses to trust;
// it is never zero-filled.
type MessagesUsage struct {
	InputTokens              *int64
	OutputTokens             *int64
	CacheCreationInputTokens *int64
	CacheReadInputTokens     *int64
}

const (
	messagesInputKey         = "input_tokens"
	messagesOutputKey        = "output_tokens"
	messagesCacheCreationKey = "cache_creation_input_tokens"
	messagesCacheReadKey     = "cache_read_input_tokens"
)

// MessagesCore reads the two core counters of one Messages usage object. It
// reports false when the object, its keys, or a counter that is present cannot
// be trusted: a duplicated or case-folded key, null, a negative value, or a
// value that is not an integer. An absent counter is nil rather than a
// failure, because a stream reports input in message_start and output in the
// final message_delta; only a caller that needs the pair decides what an
// incomplete pair means.
func MessagesCore(raw json.RawMessage) (input, output *int64, ok bool) {
	fields, ok := scanUniqueJSONFields(raw, true, messagesInputKey, messagesOutputKey)
	if !ok {
		return nil, nil, false
	}
	if input, ok = messagesCounter(fields[messagesInputKey]); !ok {
		return nil, nil, false
	}
	if output, ok = messagesCounter(fields[messagesOutputKey]); !ok {
		return nil, nil, false
	}
	return input, output, true
}

// MessagesCache reads the two optional cache counters of one Messages usage
// object. An unreadable counter makes both members untrustworthy, exactly like
// the Chat detail counters: the caller then leaves them unknown instead of
// invalidating counters it can still read.
func MessagesCache(raw json.RawMessage) (creation, read *int64, ok bool) {
	fields, ok := scanUniqueJSONFields(raw, true, messagesCacheCreationKey, messagesCacheReadKey)
	if !ok {
		return nil, nil, false
	}
	if creation, ok = messagesCounter(fields[messagesCacheCreationKey]); !ok {
		return nil, nil, false
	}
	if read, ok = messagesCounter(fields[messagesCacheReadKey]); !ok {
		return nil, nil, false
	}
	return creation, read, true
}

// ConfirmedMessagesUsage reads a complete Messages usage object: both core
// counters must be present and trustworthy. The cache counters are optional
// and degrade to nil. A total_tokens member, if some provider reports one, is
// never read: this contract does not know what it includes.
func ConfirmedMessagesUsage(raw json.RawMessage) *MessagesUsage {
	input, output, ok := MessagesCore(raw)
	if !ok || input == nil || output == nil {
		return nil
	}
	creation, read, _ := MessagesCache(raw)
	return &MessagesUsage{
		InputTokens:              input,
		OutputTokens:             output,
		CacheCreationInputTokens: creation,
		CacheReadInputTokens:     read,
	}
}

// messagesCounter reads one optional non-negative integer member. A member the
// upstream did not report is nil and still trustworthy; a member that is
// present but unreadable is untrustworthy, so no caller can mistake it for a
// reported zero.
func messagesCounter(raw json.RawMessage) (*int64, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	var value *int64
	if json.Unmarshal(raw, &value) != nil || value == nil || *value < 0 {
		return nil, false
	}
	return value, true
}
