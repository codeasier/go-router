package observability

import (
	"strings"
	"testing"
)

func TestReadinessStartsUnready(t *testing.T) {
	r := NewReadiness()
	ready, reason := r.State()
	if ready || reason != reasonUninitialized {
		t.Fatalf("initial state = %v, %q", ready, reason)
	}
	r.Set(true, "")
	if ready, reason = r.State(); !ready || reason != reasonUnspecified {
		t.Fatalf("ready state = %v, %q", ready, reason)
	}
	r.Set(false, "draining")
	if ready, reason = r.State(); ready || reason != "draining" {
		t.Fatalf("drain state = %v, %q", ready, reason)
	}
}

func TestReadinessReasonIsBoundedAndSanitized(t *testing.T) {
	r := NewReadiness()
	r.Set(false, "drain\x00ing\nwith\rcontrol\tchars")
	_, reason := r.State()
	if reason != "drainingwithcontrolchars" {
		t.Fatalf("sanitized reason = %q", reason)
	}
	r.Set(false, strings.Repeat("x", 500))
	_, reason = r.State()
	if len(reason) != maxReasonLength {
		t.Fatalf("reason length = %d", len(reason))
	}
	r.Set(false, "\x00\x01")
	if _, reason = r.State(); reason != reasonUnspecified {
		t.Fatalf("empty reason = %q", reason)
	}
}

func TestNilReadinessAndDrainAreSafe(t *testing.T) {
	var readiness *Readiness
	if ready, reason := readiness.State(); ready || reason != reasonUninitialized {
		t.Fatalf("nil readiness = %v, %q", ready, reason)
	}
	readiness.Set(true, "ignored")
	var drain *Drain
	if drain.Draining() || drain.Start() {
		t.Fatal("nil drain is not inert")
	}
}

func TestDrainStartsOnce(t *testing.T) {
	drain := &Drain{}
	if drain.Draining() {
		t.Fatal("a fresh drain must be idle")
	}
	if !drain.Start() {
		t.Fatal("first Start did not begin the drain")
	}
	if drain.Start() {
		t.Fatal("second Start began the drain again")
	}
	if !drain.Draining() {
		t.Fatal("drain is not observable")
	}
}
