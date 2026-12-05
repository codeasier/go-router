package main

import (
	"errors"
	"math"

	"github.com/codeasier/go-router/internal/ratelimit"
)

// errRateBurstWithoutRate reports a burst configured without a rate: an
// allowance that never refills is not a rate limit, and silently ignoring it
// would hide a misconfiguration.
var errRateBurstWithoutRate = errors.New("ingress rate burst requires an ingress rate limit")

// ingressLimiter builds the inference request rate limiter from its two flags.
// A zero rate disables limiting, which is the existing behaviour. A zero burst
// derives the capacity from the rate, so a steady-state limit needs one flag
// only. Every other malformed combination is refused rather than approximated.
func ingressLimiter(rate float64, burst int) (*ratelimit.Limiter, error) {
	if rate == 0 {
		if burst != 0 {
			return nil, errRateBurstWithoutRate
		}
		return nil, nil
	}
	if burst == 0 {
		burst = int(math.Ceil(rate))
		if burst < 1 {
			burst = 1
		}
	}
	return ratelimit.New(rate, burst)
}
