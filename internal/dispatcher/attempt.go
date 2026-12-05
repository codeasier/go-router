// Package dispatcher owns the one-shot inference transport boundary. Protocol
// adapters build and validate messages; they never authorize a resend. An
// intent without a final observation remains UNKNOWN across process recovery.
package dispatcher

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/chatwire"
)

type Log interface {
	RecordIntent(attemptlog.Intent) error
	RecordOutcome(string, attemptlog.Outcome) error
}

var ErrState = errors.New("dispatch attempt already sent or finalized")

// ErrRejectedWithoutExecution is an explicit proof assertion by a trusted
// executor, not an HTTP error mapper. Return it directly with a nil response
// ONLY when the executor can positively prove a pre-execution refusal. Status,
// quota hints, timeouts, missing usage and arbitrary errors do not provide that
// proof. No generic/custom or currently wired provider infers this assertion.
var ErrRejectedWithoutExecution = errors.New("upstream positively rejected before execution")

// Attempt is a single owner's one-shot capability, not a reusable HTTP client.
// The caller must Finish even after cancellation, setup failure or a panic.
type Attempt struct {
	mu             sync.Mutex
	ctx            context.Context
	log            Log
	id             string
	sent, finished bool
	outcome        attemptlog.Outcome
	body           io.Closer
	finishErr      error
}

func Begin(ctx context.Context, log Log, intent attemptlog.Intent) (*Attempt, error) {
	if ctx == nil || log == nil {
		return nil, attemptlog.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := log.RecordIntent(intent); err != nil {
		return nil, err
	}
	return &Attempt{ctx: ctx, log: log, id: intent.AttemptID, outcome: attemptlog.Outcome{Execution: attemptlog.NotSent, UsageSource: attemptlog.UsageUnknown}}, nil
}

// Send calls the trusted executor at most once. Entering the executor makes
// the result UNKNOWN, even on DNS/TLS errors: arbitrary transports cannot prove
// that zero request bytes reached an upstream. A status alone cannot downgrade
// this to REJECTED_WITHOUT_EXECUTION. No redirects, retry or fallback here.
func (a *Attempt) Send(send func(context.Context) (*http.Response, error)) (*http.Response, error) {
	a.mu.Lock()
	if a.sent || a.finished || send == nil {
		a.mu.Unlock()
		return nil, ErrState
	}
	if err := a.ctx.Err(); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.sent = true
	a.outcome.Execution = attemptlog.Unknown
	a.mu.Unlock()
	response, err := send(a.ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == ErrRejectedWithoutExecution && response == nil && a.ctx.Err() == nil {
		a.outcome.Execution = attemptlog.RejectedWithoutExecution
	}
	if response != nil {
		if response.StatusCode >= 100 && response.StatusCode <= 599 {
			a.outcome.HTTPStatus = response.StatusCode
		}
		if response.Body != nil {
			body := &cancelBody{ReadCloser: response.Body}
			body.close = sync.OnceFunc(func() { _ = body.ReadCloser.Close() })
			body.stop = context.AfterFunc(a.ctx, body.close)
			response.Body = body
			a.body = body
		}
	}
	return response, err
}

// RoundTrip is the HTTP inference boundary. The configured transport is trusted
// to preserve destination/credentials, disable replay, and honor context.
func (a *Attempt) RoundTrip(transport http.RoundTripper, request *http.Request) (*http.Response, error) {
	if transport == nil || request == nil || request.Method != http.MethodPost || len(request.Header.Values("Idempotency-Key")) != 0 || len(request.Header.Values("X-Idempotency-Key")) != 0 {
		return nil, attemptlog.ErrInvalid
	}
	return a.Send(func(ctx context.Context) (*http.Response, error) {
		out := request.WithContext(ctx)
		out.GetBody = nil
		return transport.RoundTrip(out)
	})
}

// Exchange supports injected body-only executors without fabricating HTTP
// status evidence. Their context and one-shot contract is identical to Send.
func (a *Attempt) Exchange(send func(context.Context) (io.ReadCloser, error)) (io.ReadCloser, error) {
	response, err := a.Send(func(ctx context.Context) (*http.Response, error) {
		body, err := send(ctx)
		if body == nil {
			return nil, err
		}
		return &http.Response{Body: body}, err
	})
	if response == nil {
		return nil, err
	}
	return response.Body, err
}

// Completed requires a validated protocol terminal, never just HTTP 2xx, usage,
// EOF or bytes emitted to the client. Failure to deliver that evidence may stay
// UNKNOWN; Complete is not a remote client acknowledgement or a billing fact.
func (a *Attempt) Completed(usage *attemptlog.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sent && !a.finished && a.outcome.Execution == attemptlog.Unknown {
		a.outcome.Execution, a.outcome.Complete, a.outcome.Usage = attemptlog.Executed, true, usage
		if usage != nil {
			a.outcome.UsageSource = attemptlog.UsageUpstream
		}
	}
}

// Outcome returns this attempt's evidence snapshot. Read it after Finish, for
// example to decide whether a later routing target may be attempted.
func (a *Attempt) Outcome() attemptlog.Outcome {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.outcome
}

// FallbackAllowed reports whether a later target may be attempted after a
// finished attempt of this class. UNKNOWN and EXECUTED may have reached the
// provider and must never be continued. NOT_SENT never entered the executor.
// REJECTED_WITHOUT_EXECUTION requires the trusted positive assertion; no
// status code, quota hint or transport error is a substitute. This is an
// evidence rule, not retry authorization: the next target still needs its own
// durable receipt and does not authorize replaying the same logical request.
func FallbackAllowed(class attemptlog.Execution) bool {
	return class == attemptlog.NotSent || class == attemptlog.RejectedWithoutExecution
}

// Finish closes the upstream body before persisting a final observation using
// the journal's own lifetime (not the now-cancelled request context). Repeating
// Finish is harmless; it does not append or dispatch again.
func (a *Attempt) Finish() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished {
		return a.finishErr
	}
	a.finished = true
	if a.body != nil {
		_ = a.body.Close()
	}
	a.finishErr = a.log.RecordOutcome(a.id, a.outcome)
	return a.finishErr
}

// EndHTTP prevents a failed required outcome write from ending a streamed HTTP
// response cleanly. The journal also fences new dispatch after write failure.
func (a *Attempt) EndHTTP() {
	if a.Finish() != nil {
		panic(http.ErrAbortHandler)
	}
}

// MessagesUsage maps validated original Anthropic Messages counters. Messages
// reports no total, so TotalTokens stays nil: it is never synthesized from the
// input and output counters, because those exclude the cached and created
// tokens. A nil usage stays unknown, and a counter the upstream did not report
// stays nil rather than becoming a zero.
func MessagesUsage(u *chatwire.MessagesUsage) *attemptlog.Usage {
	if u == nil {
		return nil
	}
	return &attemptlog.Usage{
		InputTokens:   u.InputTokens,
		OutputTokens:  u.OutputTokens,
		CachedInput:   u.CacheReadInputTokens,
		CacheCreation: u.CacheCreationInputTokens,
	}
}

// ChatUsage maps validated original Chat counters and their optional detail
// counters. A nil usage stays unknown, and a detail counter the upstream did
// not report stays nil rather than becoming a zero.
func ChatUsage(u *chatwire.Usage, d *chatwire.UsageDetails) *attemptlog.Usage {
	if u == nil {
		return nil
	}
	out := &attemptlog.Usage{InputTokens: &u.PromptTokens, OutputTokens: &u.CompletionTokens, TotalTokens: &u.TotalTokens}
	if d != nil {
		out.CachedInput = d.CachedPromptTokens
		out.ReasoningOutput = d.ReasoningCompletionTokens
	}
	return out
}

type cancelBody struct {
	io.ReadCloser
	close func()
	stop  func() bool
}

func (b *cancelBody) Close() error {
	b.stop()
	b.close()
	return nil
}
