// Package circuit provides a 3-state circuit breaker for protecting downstream services.
//
// States:
//   - Closed: normal operation, requests pass through.
//   - Open: circuit is tripped, requests are rejected immediately.
//   - HalfOpen: testing recovery, limited requests allowed through.
package circuit

import (
	"sync"
	"time"
)

// State represents the current state of the circuit breaker.
type State int

const (
	// StateClosed is the normal operating state — requests flow through.
	StateClosed State = iota

	// StateOpen means the circuit is tripped — requests are rejected.
	StateOpen

	// StateHalfOpen is the testing state — a limited number of probe
	// requests are allowed through to check if the downstream has recovered.
	StateHalfOpen
)

// String returns a human-readable representation of the state.
func (s State) String() string {
	switch s {
	case StateClosed:
		return "CLOSED"
	case StateOpen:
		return "OPEN"
	case StateHalfOpen:
		return "HALF_OPEN"
	default:
		return "UNKNOWN"
	}
}

// Breaker implements a 3-state circuit breaker with configurable
// failure threshold, cooldown period, and half-open probe limit.
type Breaker struct {
	mu sync.RWMutex

	state       State
	failures    int
	lastFailure time.Time

	threshold     int           // consecutive failures to open (default 3)
	cooldown      time.Duration // time before transitioning to half-open (default 30s)
	halfOpenMax   int           // max test requests allowed in half-open (default 2)
	halfOpenCount int           // number of test requests sent in current half-open window

	// parkUntil extends this breaker's Open window past its transient cooldown.
	// A DETERMINISTIC refusal (spent account, revoked key) is not a blip: it
	// answers identically for hours. Without a park the 30s cooldown handed the
	// same dead account the next request every few minutes, which is what wrote
	// a steady stream of 400 + "circuit breaker open" 503 rows to production on
	// 2026-12-15 while healthy accounts served the same model.
	parkUntil time.Time
}

// New creates a new Breaker with the given failure threshold and cooldown duration.
// halfOpenMax defaults to 2.
func New(threshold int, cooldown time.Duration) *Breaker {
	if threshold <= 0 {
		threshold = 3
	}
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	return &Breaker{
		state:       StateClosed,
		threshold:   threshold,
		cooldown:    cooldown,
		halfOpenMax: 2,
	}
}

// Allow returns true if the request should be allowed to proceed.
//
// Behavior by state:
//   - Closed: always returns true.
//   - Open: rejects immediately unless cooldown has expired, in which case
//     transitions to HalfOpen and allows the request.
//   - HalfOpen: allows up to halfOpenMax requests; rejects the rest.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case StateClosed:
		return true

	case StateOpen:
		if !b.parkUntil.IsZero() && !time.Now().Before(b.parkUntil) {
			// The park has run its course. Count the transient cooldown as
			// satisfied too: the account already sat out a window far longer
			// than the cooldown, and requiring another 30s would only delay the
			// recovery probe.
			b.parkUntil = time.Time{}
			b.lastFailure = time.Now().Add(-b.cooldown)
		}
		// A park outlives the transient cooldown: while it is in force the
		// breaker stays Open regardless of how long ago the failure was.
		if !b.parkUntil.IsZero() {
			return false
		}
		if time.Since(b.lastFailure) >= b.cooldown {
			b.state = StateHalfOpen
			b.halfOpenCount = 1
			return true
		}
		return false

	case StateHalfOpen:
		if b.halfOpenCount < b.halfOpenMax {
			b.halfOpenCount++
			return true
		}
		return false

	default:
		return false
	}
}

// Success records a successful request.
//
// In HalfOpen: resets failure count and transitions to Closed (recovered).
// In Closed: resets failure count (no-op on zero).
// In Open: no effect.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case StateHalfOpen:
		b.failures = 0
		b.halfOpenCount = 0
		b.state = StateClosed
		b.parkUntil = time.Time{}

	case StateClosed:
		b.failures = 0

	case StateOpen:
		// Success while open is unexpected but harmless; ignore.
	}
}

// ReleaseHalfOpen releases a HalfOpen probe slot without recording a success or
// failure (used when the client cancels a probe request mid-flight so the
// breaker does not permanently wedge at halfOpenCount == halfOpenMax).
func (b *Breaker) ReleaseHalfOpen() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == StateHalfOpen && b.halfOpenCount > 0 {
		b.halfOpenCount--
	}
}

// Backoff records a rate-limit refusal (HTTP 429) without counting it against
// account health.
//
// A 429 is not evidence that the account is broken. The upstream read the
// request, counted it, and asked for a pause — it answered. Treating that as a
// health failure conflates a throughput-shaped problem with an outage, and the
// consequences are not subtle: the breaker opens, and every other request for
// the next cooldown window is refused with a 503 even though the account would
// have served them.
//
// Measured in production on 2026-12-24 (connection 449f22eb / Baruna):
//
//	05:00:11 429  05:00:12 429  05:00:15 429 429 429  -> breaker OPEN 05:00:16
//	945 rejections across 20 episodes, 47 refused per episode
//	222 requests got 200 from that same account WHILE the breaker was open
//	259 whole seconds had no successful response at all
//
// The account was demonstrably healthy throughout. Callers keep the 429 response
// itself (and any Retry-After / reset hint) for the client; this method only
// decides what the 429 means for rotation.
//
// Deliberately NOT the same as ReleaseHalfOpen: from Closed the breaker must stay
// Closed with its failure count untouched, and the cooldown clock must not move.
func (b *Breaker) Backoff() {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Halve a HalfOpen probe slot so throttling cannot wedge the breaker at
	// halfOpenCount == halfOpenMax. The slot to halve is whatever is available;
	// if a request already consumed it there is nothing to release, and
	// halfOpenCount > 0 guarantees we never go negative.
	if b.state == StateHalfOpen && b.halfOpenCount > 0 {
		b.halfOpenCount--
	}
	// Closed and Open are intentionally untouched: no failure counted, no
	// cooldown extension, no state transition.
}

// Failure records a failed request.
//
// In Closed: increments failure count; if threshold reached, transitions to Open.
// In HalfOpen: immediately transitions back to Open (recovery failed).
// In Open: records the failure time (resets cooldown timer).
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case StateClosed:
		b.failures++
		b.lastFailure = time.Now()
		if b.failures >= b.threshold {
			b.state = StateOpen
		}

	case StateHalfOpen:
		b.state = StateOpen
		b.failures = b.threshold
		b.halfOpenCount = 0
		b.lastFailure = time.Now()

	case StateOpen:
		b.lastFailure = time.Now()
	}
}

// State returns the current state of the circuit breaker.
func (b *Breaker) State() State {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.state
}

// Failures returns the current consecutive failure count.
func (b *Breaker) Failures() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.failures
}

// Trip opens the breaker immediately, without waiting for the failure threshold.
//
// The threshold exists to absorb TRANSIENT failures: one 503 or a dropped
// connection says nothing, three in a row does. Some refusals are not transient
// at all — a spent account ("insufficient credits"), a revoked key, a plan gate —
// and those answer identically forever until a human intervenes. Making the proxy
// spend three requests discovering that is three wasted calls per account per
// cooldown, every time the breaker re-closes.
func (b *Breaker) Trip() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = StateOpen
	b.failures = b.threshold
	b.halfOpenCount = 0
	b.lastFailure = time.Now()
}

// Park opens the breaker for d, ignoring the transient cooldown.
//
// Use for DETERMINISTIC account refusals: a spent account, an expired
// subscription, a revoked key. Those do not heal in 30 seconds and re-probing
// them costs a real upstream call plus a log row every time. The breaker
// half-opens normally once the park expires, so a topped-up account returns
// without a restart.
func (b *Breaker) Park(d time.Duration) {
	if d <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = StateOpen
	b.failures = b.threshold
	b.halfOpenCount = 0
	b.lastFailure = time.Now()
	b.parkUntil = b.lastFailure.Add(d)
}

// Parked reports whether a park window is currently in force.
func (b *Breaker) Parked() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return !b.parkUntil.IsZero() && time.Now().Before(b.parkUntil)
}

// Reset returns the breaker to its initial Closed state, clearing all counters.
func (b *Breaker) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = StateClosed
	b.failures = 0
	b.halfOpenCount = 0
	b.parkUntil = time.Time{}
}

// HalfOpenMax returns the max number of test requests allowed in half-open state.
func (b *Breaker) HalfOpenMax() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.halfOpenMax
}
