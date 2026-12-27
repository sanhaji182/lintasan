package auth

// Regression tests for reviving a 'restricted' OAuth session.
//
// Production incident 2026-12-26 (oauth-xai, conn 4ac8c146): ONE 403 whose body
// was a content refusal — {"code":"permission-denied","error":"I'm sorry, I
// can't help with that request."} — flipped the only account to 'restricted'.
// Nothing in the codebase ever wrote 'active' back, so the account stayed dead
// for a day (48× 401 no-credentials, 87× 503 breaker) while still holding a valid
// refresh token.
//
// These tests pin the three properties that make revival safe:
//   1. a restricted row with a STALE token + refresh token is offered for revival
//   2. a restricted row with a LIVE token is not (no pointless probing)
//   3. a genuinely gated account stays restricted when the refresh fails

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/db"
)

// errTestRefreshRefused stands in for a provider answering "this account is
// still gated": the refresh endpoint rejects the grant.
var errTestRefreshRefused = errors.New("test: refresh refused by provider")

func newRevivalTestManager(t *testing.T) *OAuthManager {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "revival.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return NewOAuthManager(database)
}

func TestListRestrictedSessionsWithRefreshSelectsOnlyStaleRows(t *testing.T) {
	m := newRevivalTestManager(t)

	insert := func(id, status, refresh string, expiresAt time.Time) {
		t.Helper()
		if _, err := m.db.Conn().Exec(
			`INSERT INTO oauth_sessions (id, provider, access_token, refresh_token, expires_at, status, created_at)
			 VALUES (?, 'xai', 'token-'+?, ?, ?, ?, datetime('now'))`,
			id, id, refresh, expiresAt.Format(time.RFC3339), status,
		); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	now := time.Now()
	insert("stale", SessionStatusRestricted, "refresh-stale", now.Add(-time.Hour))
	insert("fresh", SessionStatusRestricted, "refresh-fresh", now.Add(time.Hour))
	insert("no-refresh", SessionStatusRestricted, "", now.Add(-time.Hour))
	insert("active-row", SessionStatusActive, "refresh-active", now.Add(-time.Hour))

	got, err := m.listRestrictedSessionsWithRefresh("xai")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "stale" {
		ids := make([]string, 0, len(got))
		for _, s := range got {
			ids = append(ids, s.ID)
		}
		t.Fatalf("got %v, want exactly [stale]: only a stale token is worth refreshing, "+
			"and only a refresh token makes revival possible", ids)
	}
}

// The picker must fall through to the restricted/refreshable set when there is
// no active session at all — that is the whole recovery path.
func TestPickOAuthSessionOffersRestrictedStaleRow(t *testing.T) {
	resetOAuthPoolTestState()
	m := newRevivalTestManager(t)

	if _, err := m.db.Conn().Exec(
		`INSERT INTO oauth_sessions (id, provider, access_token, refresh_token, expires_at, status, created_at)
		 VALUES ('restricted-stale', 'xai', 'token', 'refresh-token', ?, 'restricted', datetime('now'))`,
		time.Now().Add(-time.Hour).Format(time.RFC3339),
	); err != nil {
		t.Fatal(err)
	}

	sess, err := m.pickOAuthSession("xai")
	if err != nil {
		t.Fatal(err)
	}
	if sess == nil {
		t.Fatal("pickOAuthSession returned nil: a revivable restricted account is invisible to the pool")
	}
	if sess.ID != "restricted-stale" {
		t.Fatalf("picked %q, want restricted-stale", sess.ID)
	}
}

// An active session always wins over a restricted one: revival is a fallback,
// never a preference.
func TestPickOAuthSessionPrefersActiveOverRestricted(t *testing.T) {
	resetOAuthPoolTestState()
	m := newRevivalTestManager(t)

	exec := func(id, status, refresh string, expiresAt time.Time) {
		t.Helper()
		if _, err := m.db.Conn().Exec(
			`INSERT INTO oauth_sessions (id, provider, access_token, refresh_token, expires_at, status, created_at)
			 VALUES (?, 'xai', 'token', ?, ?, ?, datetime('now'))`,
			id, refresh, expiresAt.Format(time.RFC3339), status,
		); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	exec("restricted-stale", SessionStatusRestricted, "refresh-a", now.Add(-time.Hour))
	exec("active-live", SessionStatusActive, "refresh-b", now.Add(time.Hour))

	sess, err := m.pickOAuthSession("xai")
	if err != nil {
		t.Fatal(err)
	}
	if sess == nil || sess.ID != "active-live" {
		t.Fatalf("picked %v, want active-live: a live account must always win", sess)
	}
}

// A restricted account whose refresh FAILS must stay restricted and must not be
// re-probed on every request (cooldown).
func TestRestrictedRevivalFailureKeepsStatusAndCools(t *testing.T) {
	resetOAuthPoolTestState()
	m := newRevivalTestManager(t)

	// A provider with no refresh path configured makes refreshOAuthSession fail
	// deterministically, which is exactly the "still gated" case.
	if _, err := m.db.Conn().Exec(
		`INSERT INTO oauth_sessions (id, provider, access_token, refresh_token, expires_at, status, created_at)
		 VALUES ('gated', 'xai', 'token', 'refresh-token', ?, 'restricted', datetime('now'))`,
		time.Now().Add(-time.Hour).Format(time.RFC3339),
	); err != nil {
		t.Fatal(err)
	}
	// Force the refresh to fail without touching the network.
	prev := refreshSessionFn
	refreshSessionFn = func(provider, refreshToken string) (*refreshedTokens, time.Time, error) {
		return nil, time.Time{}, errTestRefreshRefused
	}
	t.Cleanup(func() { refreshSessionFn = prev })

	cred, err := m.ResolveUpstreamCredentialFull("xai", true)
	if err != nil {
		t.Fatalf("resolve returned an error: %v", err)
	}
	if cred != nil {
		t.Fatalf("cred = %+v, want nil: the refresh failed, so no token may be minted", cred)
	}

	var status string
	if err := m.db.Conn().QueryRow(`SELECT status FROM oauth_sessions WHERE id='gated'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != SessionStatusRestricted {
		t.Fatalf("status = %q, want restricted: a failed renewal must not silently un-gate an account", status)
	}
	if !oauthSessionInCooldown("xai", "gated", time.Now()) {
		t.Fatal("a failed restricted revival must enter cooldown, otherwise every request re-probes a gated account")
	}

	// A second resolve inside the cooldown must not attempt another refresh.
	attempts := 0
	refreshSessionFn = func(provider, refreshToken string) (*refreshedTokens, time.Time, error) {
		attempts++
		return nil, time.Time{}, errTestRefreshRefused
	}
	if _, err := m.ResolveUpstreamCredentialFull("xai", true); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 {
		t.Fatalf("refresh attempted %d time(s) inside the cooldown, want 0", attempts)
	}
}
