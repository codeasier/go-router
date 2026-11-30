package antigravityflight

import (
	"errors"
	"net/http"
	"time"

	"github.com/codeasier/go-router/internal/antigravitywire"
)

var errUnclassifiedExchange = errors.New("Antigravity exchange failed")

// exchangeFailure is a closed response classification, not an upstream error
// wrapper. It retains neither metadata nor timing that could be emitted by a
// log, future error wrapper, or HTTP response.
type exchangeFailure struct{ code int }

func (exchangeFailure) Error() string { return errUnclassifiedExchange.Error() }

// ObservedExchangeFailure is for an already authorized, trusted Exchange.
// Supply the HTTP status and a shape-validated QuotaHint from the same
// observed response, with the same observation time used for projection.
// This function does not read a response, schedule retries, or record quota.
// Return it directly with a nil stream; unknown hints remain opaque errors.
func ObservedExchangeFailure(status int, hint antigravitywire.QuotaHint, observedAt time.Time) error {
	if observedAt.IsZero() || (status != http.StatusConflict && status != http.StatusTooManyRequests) {
		return errUnclassifiedExchange
	}
	if hint.RequestRejected {
		if status == http.StatusTooManyRequests && hint.ResetAt.IsZero() {
			return exchangeFailure{code: http.StatusBadRequest}
		}
		return errUnclassifiedExchange
	}
	if !hint.ResetAt.IsZero() && hint.ResetAt.After(observedAt) {
		return exchangeFailure{code: status}
	}
	return errUnclassifiedExchange
}
