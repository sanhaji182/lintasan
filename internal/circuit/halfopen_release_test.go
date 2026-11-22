package circuit

import (
	"testing"
	"time"
)

func TestBreaker_ReleaseHalfOpenPreventsPermanentWedge(t *testing.T) {
	b := New(2, 10*time.Millisecond)
	b.Failure()
	b.Failure()
	if b.State() != StateOpen {
		t.Fatalf("expected StateOpen, got %v", b.State())
	}

	time.Sleep(15 * time.Millisecond)

	// Two HalfOpen probes are admitted and then cancelled by clients.
	if !b.Allow() {
		t.Fatal("expected 1st half-open probe to be allowed")
	}
	if !b.Allow() {
		t.Fatal("expected 2nd half-open probe to be allowed")
	}
	// While both are in-flight, a 3rd must be blocked.
	if b.Allow() {
		t.Fatal("expected 3rd concurrent half-open probe to be rejected")
	}

	// Client cancellations release the probe slots instead of wedging forever.
	b.ReleaseHalfOpen()
	b.ReleaseHalfOpen()

	if !b.Allow() {
		t.Fatal("expected half-open probe to be allowed after ReleaseHalfOpen")
	}
	b.Success()
	if b.State() != StateClosed {
		t.Fatalf("expected StateClosed after recovery, got %v", b.State())
	}
}
