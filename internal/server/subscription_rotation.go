package server

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Spend-expiring-first rotation
// ---------------------------------------------------------------------------
//
// A subscription allowance is use-it-or-lose-it: quota left on an account whose
// period ends in three days is worth nothing after that date, while quota on an
// account that renews in three weeks can be spent later. Spending the
// soonest-expiring account FIRST maximises the total work the fleet can do.
//
// This is a ROTATION policy, not a health filter. It never excludes, disables or
// hides an account — it only changes the order candidates are attempted in.
// Health (circuit breaker, cooldowns, credit stops) still owns the decision of
// whether an account is usable, and the existing priority value remains the
// tie-breaker for accounts whose expiry is unknown or equal.
//
// Deliberately NOT derived from local quota counters: `quota_usage` tracks what
// THIS proxy consumed (tokens/day), not the provider's period. CommandCode's
// remaining allowance has to come from its billing endpoint, so the period end
// is persisted on the connection by the balance fetch.

// subscriptionRotationSettingKey is the dashboard toggle. Default ON, because the
// behaviour is strictly better than ignoring expiry and an operator who disagrees
// can turn it off without a restart.
const subscriptionRotationSettingKey = "subscription_rotation_enabled"

// subscriptionUnknownExpiry ranks after every account with a known expiry, then
// priority decides — an account we know nothing about must never displace an
// account we know is about to expire.
const subscriptionUnknownExpiry = 1<<62 - 1

// subscriptionRotationEnabled reports whether the rotation policy is on. Reads
// the live setting so a dashboard change applies to the next request.
func (p *ProxyHandler) subscriptionRotationEnabled() bool {
	if p == nil {
		return false
	}
	v := strings.TrimSpace(strings.ToLower(p.getSetting(subscriptionRotationSettingKey, "true")))
	return v != "false" && v != "0" && v != "off" && v != "no"
}

// subscriptionExpiryOf returns the parsed period end for a connection, or the
// unknown sentinel when the provider never reported one.
func subscriptionExpiryOf(conn *Connection) time.Time {
	if conn == nil {
		return time.Time{}
	}
	return conn.SubscriptionEndsAt
}

// rankableConn is one candidate plus its parsed period end, used only inside the
// rotation sort.
type rankableConn struct {
	conn  *Connection
	exp   time.Time
	known bool
}

// orderCandidatesByExpiry reorders candidates so the account whose subscription
// ends soonest is tried first. Accounts with no known period end keep their
// relative order behind the known ones; priority breaks ties.
//
// The input order is otherwise preserved (stable sort) so per-model rank,
// task-class reordering and load-balancer decisions made upstream all survive —
// this only re-weights the first key.
func (p *ProxyHandler) orderCandidatesByExpiry(candidates []*Connection) []*Connection {
	if len(candidates) < 2 || !p.subscriptionRotationEnabled() {
		return candidates
	}

	items := make([]rankableConn, 0, len(candidates))
	for _, c := range candidates {
		if c == nil {
			continue
		}
		exp := subscriptionExpiryOf(c)
		items = append(items, rankableConn{conn: c, exp: exp, known: !exp.IsZero()})
	}

	// Already in the desired order? Avoid a needless allocation on the hot path.
	sorted := true
	for i := 1; i < len(items); i++ {
		if candidateExpiryLess(items[i], items[i-1]) {
			sorted = false
			break
		}
	}
	if sorted {
		return candidates
	}

	sort.SliceStable(items, func(i, j int) bool {
		return candidateExpiryLess(items[i], items[j])
	})

	out := make([]*Connection, 0, len(items))
	for _, it := range items {
		out = append(out, it.conn)
	}
	return out
}

// candidateExpiryLess is the ordering predicate: known expiry before unknown,
// earlier expiry before later, higher priority before lower as the tie-break.
func candidateExpiryLess(a, b rankableConn) bool {
	if a.known != b.known {
		return a.known
	}
	if a.known && !a.exp.Equal(b.exp) {
		return a.exp.Before(b.exp)
	}
	// Same expiry (or both unknown): keep the operator's priority order.
	return a.conn.Priority > b.conn.Priority
}

// subscriptionExpiryCache avoids re-parsing the RFC3339 timestamp on every
// candidate of every request. Keyed by connection id; a connection's period end
// changes monthly, not per request.
type subscriptionExpiryCacheEntry struct {
	raw   string
	value time.Time
}

var (
	subscriptionExpiryMu    sync.RWMutex
	subscriptionExpiryCache = map[string]subscriptionExpiryCacheEntry{}
)

// setSubscriptionExpiryCache primes the cache after a write so a freshly synced
// period end is used by the very next request instead of after a TTL.
func setSubscriptionExpiryCache(connID, raw string) {
	subscriptionExpiryMu.Lock()
	defer subscriptionExpiryMu.Unlock()
	if strings.TrimSpace(raw) == "" {
		delete(subscriptionExpiryCache, connID)
		return
	}
	subscriptionExpiryCache[connID] = subscriptionExpiryCacheEntry{raw: raw}
}

// parseSubscriptionEnd parses the persisted RFC3339 period end, memoised per
// connection id so routing does not pay for time.Parse on every attempt.
func parseSubscriptionEnd(connID, raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}

	subscriptionExpiryMu.RLock()
	entry, ok := subscriptionExpiryCache[connID]
	subscriptionExpiryMu.RUnlock()
	if ok && entry.raw == raw && !entry.value.IsZero() {
		return entry.value
	}

	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		// Tolerate a date-only value ("2026-12-25"), which some providers send.
		if t2, err2 := time.Parse("2006-01-02", raw); err2 == nil {
			t = t2
		} else {
			return time.Time{}
		}
	}

	subscriptionExpiryMu.Lock()
	subscriptionExpiryCache[connID] = subscriptionExpiryCacheEntry{raw: raw, value: t}
	subscriptionExpiryMu.Unlock()
	return t
}

// subscriptionBillingParser extracts the period end from a provider's billing
// payload. Kept as one small function per provider shape so a new provider is an
// additive change rather than an edit to the routing path.
type subscriptionBillingParser func([]byte) (endsAt string, ok bool)

// parseCommandCodeSubscriptionEnd reads currentPeriodEnd from
// /alpha/billing/subscriptions. Returns the raw RFC3339 string so the caller can
// persist exactly what upstream said.
func parseCommandCodeSubscriptionEnd(body []byte) (string, bool) {
	var sub struct {
		Data struct {
			CurrentPeriodEnd string `json:"currentPeriodEnd"`
			Status           string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &sub); err != nil {
		return "", false
	}
	// A cancelled/past-due period end is still a real date; the status field is
	// deliberately not used to blank it out, because the routing question is
	// "when does this allowance stop", not "is billing happy".
	end := strings.TrimSpace(sub.Data.CurrentPeriodEnd)
	if end == "" {
		return "", false
	}
	if _, err := time.Parse(time.RFC3339, end); err != nil {
		if _, err2 := time.Parse("2006-01-02", end); err2 != nil {
			return "", false
		}
	}
	return end, true
}

// persistSubscriptionEnd stores a provider-reported period end on the connection
// and primes the routing cache so the very next request already rotates on it.
func (s *Server) persistSubscriptionEnd(connID, endsAt string) {
	if connID == "" {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := s.db.Conn().Exec(
		`UPDATE connections SET subscription_ends_at = ?, subscription_checked_at = ? WHERE id = ?`,
		nullIfEmpty(endsAt), now, connID,
	); err != nil {
		return
	}
	setSubscriptionExpiryCache(connID, endsAt)
}

// nullIfEmpty maps "" to SQL NULL so an unreported period stays distinguishable
// from a reported one (the rotation treats NULL as "unknown, rank last").
func nullIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}
