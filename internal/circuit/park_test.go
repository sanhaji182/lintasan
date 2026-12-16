package circuit

import (
	"testing"
	"time"
)

// A parked breaker is opened for far longer than the transient cooldown.
//
// Spent accounts (credit exhaustion) answer identically for hours; the 30s
// transient cooldown let the proxy re-pick them every few minutes, producing a
// 400/503 churn measured on production 2026-12-15.
func TestPark_RejectsBeyondCooldown(t *testing.T) {
	b := New(3, 10*time.Millisecond)
	b.Park(2 * time.Second)

	if b.Allow() {
		t.Fatal("a parked breaker must reject requests")
	}
	time.Sleep(20 * time.Millisecond) // well past the normal cooldown
	if b.Allow() {
		t.Fatal("park must outlive the transient cooldown, not fall back to it")
	}
	if !b.Parked() {
		t.Error("Parked() should report true while the park window is open")
	}
}

// After the park window the breaker half-opens like any other open breaker, so
// a topped-up account rejoins without a restart.
func TestPark_ReleasesAfterWindow(t *testing.T) {
	b := New(3, 10*time.Millisecond)
	b.Park(30 * time.Millisecond)

	if b.Allow() {
		t.Fatal("parked breaker allowed a request inside the window")
	}
	time.Sleep(40 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("breaker did not half-open after the park window elapsed")
	}
	if b.Parked() {
		t.Error("Parked() still true after the window elapsed")
	}
}

// A refreshed account comes back by itself: once the park lapses the breaker
// half-opens, and a healthy probe closes it and clears the park.
func TestPark_HalfOpenThenSuccessCloses(t *testing.T) {
	b := New(3, time.Minute)
	b.Park(20 * time.Millisecond)
	if !b.Parked() {
		t.Fatal("should be parked inside the window")
	}
	time.Sleep(30 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("park should lapse into a half-open probe, not a permanent block")
	}
	b.Success()
	if b.Parked() {
		t.Error("Success in half-open must clear the park")
	}
	if b.State() != StateClosed {
		t.Errorf("state = %s, want CLOSED after a successful probe", b.State())
	}
}
