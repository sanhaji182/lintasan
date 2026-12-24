package circuit

import (
	"testing"
	"time"
)

// Backoff records a rate-limit refusal (HTTP 429) WITHOUT tripping the breaker.
//
// Why this is not Failure(): a 429 says "you are asking too fast", not "this
// account is broken". The upstream answered — it read the request, counted it,
// and asked for a pause. Counting that as a health failure makes a
// throughput-shaped problem look like an outage.
//
// Measured in production on 2026-12-24, connection 449f22eb (Baruna):
//
//	05:00:11 429   05:00:12 429   05:00:15 429 x3   -> breaker OPEN at 05:00:16
//	945 rejections in 20 episodes, avg 47 requests refused per episode
//	222 responses came back 200 from that same account WHILE the breaker was
//	open, and 259 whole seconds had no successful response at all.
//
// The account was healthy; the breaker was misreading throttling as death.
func TestBackoffDoesNotCountAsFailure(t *testing.T) {
	b := New(3, 30*time.Second) // threshold 3

	for i := 0; i < 10; i++ { // far past the threshold
		b.Backoff()
	}

	if got := b.Failures(); got != 0 {
		t.Fatalf("a 429 must not count as a health failure, got Failures()=%d", got)
	}
	if b.State() != StateClosed {
		t.Fatalf("ten consecutive 429s must leave the breaker CLOSED, state=%s", b.State())
	}
	if !b.Allow() {
		t.Fatal("a rate-limited-but-healthy account must stay in rotation")
	}
}

// A 429 arriving while the breaker is absorbing real failures must not extend
// the cooldown. Otherwise a burst of throttling mid-outage silently lengthens
// the outage window, which is the opposite of what backoff means.
func TestBackoffDoesNotExtendCooldown(t *testing.T) {
	b := New(1, 60*time.Millisecond)

	b.Failure() // opens; cooldown clock starts now
	if b.State() != StateOpen {
		t.Fatalf("setup: expected OPEN, got %s", b.State())
	}

	// Burn most of the cooldown, then record backoffs. If Backoff touched
	// lastFailure, the clock would restart here.
	time.Sleep(45 * time.Millisecond)
	b.Backoff()
	b.Backoff()

	// Now pass the ORIGINAL 60ms deadline while remaining well inside a
	// restarted one (45+25=70ms after Failure, but only 25ms after Backoff).
	time.Sleep(25 * time.Millisecond)

	if !b.Allow() {
		t.Fatal("429s must not restart the cooldown clock; the original 60ms window has elapsed")
	}
	if b.State() != StateHalfOpen {
		t.Fatalf("expected HALF_OPEN after the original cooldown, got %s", b.State())
	}
}

// A 429 during the HalfOpen probe must release the probe slot rather than
// closing the breaker. A rate-limited probe proved nothing about health — it
// must not be read as recovery (Success) nor as death (Failure).
func TestBackoffInHalfOpenReleasesProbeSlot(t *testing.T) {
	b := New(1, 10*time.Millisecond)
	b.Failure() // open
	time.Sleep(15 * time.Millisecond)

	if !b.Allow() { // transitions to HalfOpen, halfOpenCount = 1
		t.Fatal("setup: expected the cooldown to expire and Allow() to admit a probe")
	}
	if b.State() != StateHalfOpen {
		t.Fatalf("setup: expected HALF_OPEN, got %s", b.State())
	}

	b.Backoff()

	if b.State() != StateHalfOpen {
		t.Fatalf("a rate-limited probe must leave the breaker HALF_OPEN, got %s", b.State())
	}
	// The slot must be free again, so another probe is admitted.
	if !b.Allow() {
		t.Fatal("a 429 during HalfOpen must release the probe slot")
	}
}

// Backoff must never close a breaker that real failures opened: releasing the
// probe slot is not recovery. Only Success() may close it.
func TestBackoffDoesNotCloseOpenBreaker(t *testing.T) {
	b := New(1, 30*time.Second)
	b.Failure() // open, cooldown long

	b.Backoff()

	if b.State() != StateOpen {
		t.Fatalf("Backoff must not close an open breaker, got %s", b.State())
	}
	if b.Allow() {
		t.Fatal("breaker must still refuse: cooldown has not elapsed")
	}
}
