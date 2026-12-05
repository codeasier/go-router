package main

import (
	"errors"
	"math"
	"testing"

	"github.com/codeasier/go-router/internal/ratelimit"
)

func TestIngressLimiterIsDisabledByDefault(t *testing.T) {
	limiter, err := ingressLimiter(0, 0)
	if err != nil || limiter != nil {
		t.Fatalf("ingressLimiter(0, 0) = %v, %v, want nil, nil", limiter, err)
	}
}

func TestIngressLimiterDerivesTheBurstFromTheRate(t *testing.T) {
	for rate, want := range map[float64]int{0.5: 1, 1: 1, 2: 2, 2.5: 3, 100: 100} {
		limiter, err := ingressLimiter(rate, 0)
		if err != nil {
			t.Fatalf("ingressLimiter(%v, 0): %v", rate, err)
		}
		allowed := 0
		for i := 0; i < want+1; i++ {
			if ok, _ := limiter.Allow(); ok {
				allowed++
			}
		}
		if allowed != want {
			t.Fatalf("rate %v allowed %d requests, want the derived burst %d", rate, allowed, want)
		}
	}
}

func TestIngressLimiterRefusesAMalformedConfiguration(t *testing.T) {
	for name, tc := range map[string]struct {
		rate  float64
		burst int
		want  error
	}{
		"burst without a rate": {0, 5, errRateBurstWithoutRate},
		"negative rate":        {-1, 1, ratelimit.ErrInvalidRate},
		"nan rate":             {math.NaN(), 1, ratelimit.ErrInvalidRate},
		"infinite rate":        {math.Inf(1), 1, ratelimit.ErrInvalidRate},
		"absurd rate":          {ratelimit.MaxRate + 1, 1, ratelimit.ErrInvalidRate},
		"negative burst":       {1, -1, ratelimit.ErrInvalidBurst},
		"absurd burst":         {1, ratelimit.MaxBurst + 1, ratelimit.ErrInvalidBurst},
	} {
		t.Run(name, func(t *testing.T) {
			limiter, err := ingressLimiter(tc.rate, tc.burst)
			if limiter != nil || !errors.Is(err, tc.want) {
				t.Fatalf("ingressLimiter(%v, %d) = %v, %v, want nil, %v", tc.rate, tc.burst, limiter, err, tc.want)
			}
		})
	}
}

func TestIngressLimiterAcceptsAnExplicitBurst(t *testing.T) {
	limiter, err := ingressLimiter(1, 4)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if ok, _ := limiter.Allow(); !ok {
			t.Fatalf("request %d refused inside the configured burst", i)
		}
	}
	if ok, wait := limiter.Allow(); ok || wait <= 0 {
		t.Fatalf("exhausted bucket = %v, %v", ok, wait)
	}
}
