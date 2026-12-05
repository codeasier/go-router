package attemptlog

// Execution describes evidence, not an automatic retry instruction. In
// particular UNKNOWN must never be interpreted as a rejected or free request.
type Execution string

const (
	NotSent                  Execution = "NOT_SENT"
	RejectedWithoutExecution Execution = "REJECTED_WITHOUT_EXECUTION"
	Executed                 Execution = "EXECUTED"
	Unknown                  Execution = "UNKNOWN"
)

// UsageSource records how the usage evidence of one outcome was obtained. It
// exists so that coverage is observable: an attempt with no validated usage is
// recorded as unknown instead of being indistinguishable from a zero.
type UsageSource string

const (
	// UsageUpstream means Usage holds validated original upstream counters.
	UsageUpstream UsageSource = "upstream"
	// UsageUnknown means no validated usage was observed: absent, ambiguous,
	// estimated, negative or inconsistent counters, or no terminal observation
	// at all. It never authorizes a zero.
	UsageUnknown UsageSource = "unknown"
)

// Usage contains only validated upstream counters. Missing counters stay nil;
// totals, prices and billable units are never inferred here.
type Usage struct {
	InputTokens     *int64 `json:"input_tokens,omitempty"`
	OutputTokens    *int64 `json:"output_tokens,omitempty"`
	TotalTokens     *int64 `json:"total_tokens,omitempty"`
	CachedInput     *int64 `json:"cached_input_tokens,omitempty"`
	CacheCreation   *int64 `json:"cache_creation_tokens,omitempty"`
	ReasoningOutput *int64 `json:"reasoning_output_tokens,omitempty"`
}

type Outcome struct {
	Execution   Execution   `json:"execution"`
	Complete    bool        `json:"complete"`
	HTTPStatus  int         `json:"http_status,omitempty"`
	Usage       *Usage      `json:"usage,omitempty"`
	UsageSource UsageSource `json:"usage_source,omitempty"`
}

func (o Outcome) valid() bool {
	switch o.Execution {
	case NotSent:
		if o.HTTPStatus != 0 {
			return false
		}
	case RejectedWithoutExecution, Executed, Unknown:
	default:
		return false
	}
	if o.HTTPStatus != 0 && (o.HTTPStatus < 100 || o.HTTPStatus > 599) || o.Complete && o.Execution != Executed {
		return false
	}
	if o.Usage != nil {
		if o.Execution != Executed {
			return false
		}
		for _, n := range []*int64{o.Usage.InputTokens, o.Usage.OutputTokens, o.Usage.TotalTokens, o.Usage.CachedInput, o.Usage.CacheCreation, o.Usage.ReasoningOutput} {
			if n != nil && *n < 0 {
				return false
			}
		}
	}
	switch o.UsageSource {
	case "":
		// A record written before this field existed. Recovery must keep
		// reading it: an older journal is evidence, not corruption.
	case UsageUpstream:
		if o.Usage == nil || o.Execution != Executed {
			return false
		}
	case UsageUnknown:
		if o.Usage != nil {
			return false
		}
	default:
		return false
	}
	return true
}

// Execution returns UNKNOWN when an intent has no durable final observation.
// Lookup (including a miss) never authorizes a transport call.
func (r Record) Execution() Execution {
	if r.Outcome == nil {
		return Unknown
	}
	return r.Outcome.Execution
}

// RecordOutcome appends one immutable final observation for an existing intent.
// The caller supplies trusted protocol evidence, never a client classification.
// Failure fences future dispatch; an outcome is not a new dispatch receipt.
func (j *Journal) RecordOutcome(id string, outcome Outcome) error {
	err := j.enqueue(&pendingIntent{intent: Intent{AttemptID: id}, outcome: &outcome, done: make(chan error, 1)})
	if err != nil && err != ErrDuplicate {
		j.mu.Lock()
		j.failed = true
		j.mu.Unlock()
	}
	if err == nil {
		j.notifyOutcome(id, outcome)
	}
	return err
}
