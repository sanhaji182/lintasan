package server

import (
	"testing"
	"time"
)

// Spend-expiring-first rotation. The policy exists because subscription quota is
// use-it-or-lose-it: allowance on an account whose period ends in days is worth
// nothing after that date, while allowance on an account renewing in weeks can be
// spent later. These tests pin BOTH halves of the contract:
//
//   - it reorders (soonest expiry first),
//   - it never drops, disables or hides a candidate (it is a rotation, not a
//     health filter).

func expConn(id string, priority int, daysFromNow float64) *Connection {
	c := &Connection{ID: id, Name: id, Priority: priority}
	if daysFromNow != 0 {
		c.SubscriptionEndsAt = time.Now().Add(time.Duration(daysFromNow * 24 * float64(time.Hour)))
	}
	return c
}

func idsOf(conns []*Connection) []string {
	out := make([]string, 0, len(conns))
	for _, c := range conns {
		out = append(out, c.ID)
	}
	return out
}

// TestOrderCandidatesByExpiry_SoonestFirst is the core policy assertion, using
// the real CommandCode fleet measured on 2026-12-15.
func TestOrderCandidatesByExpiry_SoonestFirst(t *testing.T) {
	p := buildHandler(t, false)

	// Real data: akun604120 6.5d, alexganteng 10.8d, San_haji 13.2d,
	// sanhaji97 27.0d, akuntest17 27.3d — arriving in PRIORITY order, which is
	// exactly the wrong order for this policy.
	in := []*Connection{
		expConn("alexganteng", 5, 10.8),
		expConn("San_haji", 4, 13.2),
		expConn("akun604120", 3, 6.5),
		expConn("sanhaji97", 2, 27.0),
		expConn("akuntest17", 1, 27.3),
	}

	got := idsOf(p.orderCandidatesByExpiry(in))
	want := []string{"akun604120", "alexganteng", "San_haji", "sanhaji97", "akuntest17"}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expiry order = %v, want %v", got, want)
		}
	}
}

// TestOrderCandidatesByExpiry_NeverDropsCandidates guards the "rotation, not
// filter" property: an operator must never lose capacity because of ordering.
func TestOrderCandidatesByExpiry_NeverDropsCandidates(t *testing.T) {
	p := buildHandler(t, false)

	in := []*Connection{
		expConn("a", 1, 30),
		expConn("b", 2, 3),
		expConn("c", 3, 0), // unknown expiry
		nil,                // defensive: a nil must not panic the router
	}
	got := p.orderCandidatesByExpiry(in)

	if len(got) != 3 {
		t.Fatalf("candidate count changed: got %d want 3 (%v)", len(got), idsOf(got))
	}
	seen := map[string]bool{}
	for _, id := range idsOf(got) {
		seen[id] = true
	}
	for _, want := range []string{"a", "b", "c"} {
		if !seen[want] {
			t.Errorf("candidate %q was dropped by the rotation", want)
		}
	}
}

// TestOrderCandidatesByExpiry_UnknownExpiryRanksLast pins the safety property: an
// account we know nothing about must not displace an account we know is expiring.
func TestOrderCandidatesByExpiry_UnknownExpiryRanksLast(t *testing.T) {
	p := buildHandler(t, false)

	in := []*Connection{
		expConn("unknown-high-priority", 99, 0),
		expConn("known-expiring", 1, 5),
		expConn("known-later", 2, 20),
	}
	got := idsOf(p.orderCandidatesByExpiry(in))

	if got[0] != "known-expiring" {
		t.Errorf("known-expiring should be tried first, got order %v", got)
	}
	if got[len(got)-1] != "unknown-high-priority" {
		t.Errorf("unknown expiry must rank last regardless of priority, got order %v", got)
	}
}

// TestOrderCandidatesByExpiry_PriorityBreaksTies keeps the operator's control
// meaningful: when expiry cannot distinguish two accounts, priority decides.
func TestOrderCandidatesByExpiry_PriorityBreaksTies(t *testing.T) {
	p := buildHandler(t, false)

	// Identical instants, not two time.Now() calls: the tie-break only applies
	// when the expiry is genuinely equal, and a microsecond drift would silently
	// make this test assert the wrong thing.
	sameEnd := time.Now().Add(10 * 24 * time.Hour).UTC().Truncate(time.Second)
	low := &Connection{ID: "low-prio", Name: "low-prio", Priority: 1, SubscriptionEndsAt: sameEnd}
	high := &Connection{ID: "high-prio", Name: "high-prio", Priority: 9, SubscriptionEndsAt: sameEnd}

	got := idsOf(p.orderCandidatesByExpiry([]*Connection{low, high}))

	if got[0] != "high-prio" {
		t.Errorf("equal expiry should fall back to priority desc, got %v", got)
	}
}

// TestOrderCandidatesByExpiry_Disableable proves the dashboard toggle is honoured
// — an operator who wants strict priority order can have it back, no restart.
func TestOrderCandidatesByExpiry_Disableable(t *testing.T) {
	p := buildHandler(t, false)
	if err := p.db.SetSetting(subscriptionRotationSettingKey, "false"); err != nil {
		t.Fatalf("set setting: %v", err)
	}

	in := []*Connection{
		expConn("alexganteng", 5, 10.8),
		expConn("akun604120", 3, 6.5),
	}
	got := idsOf(p.orderCandidatesByExpiry(in))

	// Unchanged: priority order preserved when the policy is off.
	if got[0] != "alexganteng" {
		t.Errorf("with rotation disabled the input order must be preserved, got %v", got)
	}
}

// TestOrderCandidatesByExpiry_SingleCandidateIsNoOp keeps the hot path cheap and
// safe for the common single-account provider.
func TestOrderCandidatesByExpiry_SingleCandidateIsNoOp(t *testing.T) {
	p := buildHandler(t, false)
	in := []*Connection{expConn("only", 1, 5)}
	got := p.orderCandidatesByExpiry(in)
	if len(got) != 1 || got[0].ID != "only" {
		t.Fatalf("single candidate must pass through, got %v", idsOf(got))
	}
}

func TestParseSubscriptionEnd(t *testing.T) {
	if got := parseSubscriptionEnd("c1", "2026-12-25T23:03:06.000Z"); got.IsZero() {
		t.Error("RFC3339 period end should parse")
	}
	if got := parseSubscriptionEnd("c2", "2026-12-25"); got.IsZero() {
		t.Error("date-only period end should parse")
	}
	if got := parseSubscriptionEnd("c3", ""); !got.IsZero() {
		t.Error("empty should be unknown")
	}
	if got := parseSubscriptionEnd("c4", "not-a-date"); !got.IsZero() {
		t.Error("garbage should be unknown, not a panic or a bogus date")
	}
}

// TestParseCommandCodeSubscriptionEnd uses the real upstream shape captured on
// 2026-12-15.
func TestParseCommandCodeSubscriptionEnd(t *testing.T) {
	body := []byte(`{"success":true,"data":{"id":"sub_1TZYSnDSZgxV3MJK","status":"active","currentPeriodStart":"2026-11-21T15:24:41.000Z","currentPeriodEnd":"2026-12-21T15:24:41.000Z"}}`)
	got, ok := parseCommandCodeSubscriptionEnd(body)
	if !ok {
		t.Fatal("real CC subscriptions payload should yield a period end")
	}
	if got != "2026-12-21T15:24:41.000Z" {
		t.Errorf("period end = %q", got)
	}

	if _, ok := parseCommandCodeSubscriptionEnd([]byte(`{"success":false,"error":{}}`)); ok {
		t.Error("an error payload must not yield a period end")
	}
	if _, ok := parseCommandCodeSubscriptionEnd([]byte(`{"data":{"currentPeriodEnd":"bogus"}}`)); ok {
		t.Error("an unparseable date must be rejected, not persisted")
	}
}
