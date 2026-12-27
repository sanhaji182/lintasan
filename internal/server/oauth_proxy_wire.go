package server

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/auth"
	"github.com/sanhaji182/lintasan-go/internal/lb"
)

// connectionHasResolvableOAuthCredential reports whether this connection's OAuth
// provider can currently produce a usable token.
//
// It asks the OAuthManager instead of re-implementing the eligibility rules in
// SQL, because those rules are not obvious: a session whose status is 'expired'
// is STILL usable when it carries a refresh token (pickOAuthSession revives it on
// the fly), and a revoked one never is. A hand-written `status='active'` check
// would call a revivable account dead and hide working models from the catalogue.
//
// false means: no token can be minted for this provider without a human sign-in.
func (p *ProxyHandler) connectionHasResolvableOAuthCredential(conn *Connection) bool {
	if conn == nil || strings.TrimSpace(conn.OAuthProvider) == "" {
		return false
	}
	if p.oauthMgr == nil || !p.oauthIdeEnabled() {
		// The lab being off is a different failure (the operator disabled it on
		// purpose); do not call every OAuth connection dead because of it.
		return true
	}
	cred, err := p.oauthMgr.ResolveUpstreamCredentialFull(conn.OAuthProvider, true)
	if err != nil || cred == nil {
		return false
	}
	return strings.TrimSpace(cred.Token) != ""
}

// oauthCredentialMissing reports whether a connection has NO credential at all:
// it is wired to an OAuth provider, carries no static api_key, and the auth
// overlay could not mint a token for it.
//
// This is deliberately NOT connectionHasResolvableOAuthCredential. That helper
// ASKS the OAuth manager, which round-robins the pool cursor and may refresh a
// token — correct for "should this be advertised?", wrong on the request hot
// path, where it would both cost a DB round-trip per candidate and advance the
// rotation once per check. By the time routing holds a *Connection, the overlay
// (applyConnectionAuth) has already run: it overwrites APIKey with the OAuth
// token on success and leaves the static key untouched on failure. So "APIKey is
// still empty" is exactly "neither a static key nor an OAuth token exists".
//
// A connection in this state cannot serve anything. Routing to it used to be the
// first link of the measured 2026-12-26 outage: no credential → upstream 401
// unauthenticated:no-credentials → repeated failures → breaker open → a day of
// 503s for a connection that never had a chance of answering.
func oauthCredentialMissing(conn *Connection) bool {
	if conn == nil || strings.TrimSpace(conn.OAuthProvider) == "" {
		return false
	}
	return strings.TrimSpace(conn.APIKey) == ""
}

// dropCredentiallessOAuth removes candidates that provably cannot authenticate
// and reports which ones it removed, so the caller can explain the empty result
// instead of turning it into a misleading 404 "no route".
//
// It always drops. An earlier version preserved the list when every candidate
// was credential-less, "so the operator still sees why nothing answered" — but
// findConnectionForModel returns exactly ONE connection, so in the production
// shape (a single dead OAuth account) that guard re-admitted the very connection
// this exists to skip, and the upstream 401 came back. The explanation now comes
// from the caller's dedicated no-credential branch, which names the connection
// and the required action.
func (p *ProxyHandler) dropCredentiallessOAuth(candidates []*Connection) ([]*Connection, []string) {
	if len(candidates) == 0 {
		return candidates, nil
	}
	kept := make([]*Connection, 0, len(candidates))
	var dropped []string
	for _, c := range candidates {
		if oauthCredentialMissing(c) {
			dropped = append(dropped, c.ID)
			continue
		}
		kept = append(kept, c)
	}
	if len(candidates) > 0 && len(dropped) == 0 {
		return candidates, nil
	}
	if len(dropped) > 0 {
		// One line per resolution, not per candidate: this is the operator-facing
		// "an account needs a sign-in" signal, and the only trace that a wired
		// connection was skipped instead of tried.
		fmt.Fprintf(os.Stderr, "[routing] skipping %d OAuth connection(s) with no resolvable credential: %s\n",
			len(dropped), strings.Join(dropped, ","))
	}
	return kept, dropped
}

// filterCredentiallessOAuth is the fire-and-forget form used on internal
// candidate lists (failover alternates, combo pools, model fallbacks) where an
// empty result is handled by the existing exhausted-routes path anyway.
func (p *ProxyHandler) filterCredentiallessOAuth(candidates []*Connection) []*Connection {
	kept, _ := p.dropCredentiallessOAuth(candidates)
	return kept
}

// shouldOfferInModelCatalog decides whether a connection's advertised models
// belong in /v1/models. API-key connections are always offered (a wrong key is a
// different failure the operator sees on the connection row). An OAuth
// connection whose provider has no resolvable credential is NOT offered: every
// call to it would fail with oauth_reauth_required, so advertising its models
// only hands callers routes guaranteed to 401.
func (p *ProxyHandler) shouldOfferInModelCatalog(conn *Connection) bool {
	if conn == nil || strings.TrimSpace(conn.OAuthProvider) == "" {
		return true
	}
	return p.connectionHasResolvableOAuthCredential(conn)
}

// applyConnectionAuth overlays OAuth IDE session tokens when connection.oauth_provider is set.
// Static api_key remains if OAuth is disabled, unresolved, or empty.
func (p *ProxyHandler) applyConnectionAuth(conn *Connection) {
	if conn == nil {
		return
	}
	oauthProvider := strings.TrimSpace(strings.ToLower(conn.OAuthProvider))
	if oauthProvider == "" {
		return
	}
	// Use the SAME gate the dashboard/API uses (DB setting wins, env fallback).
	// Previously this read p.cfg.OAuthIDEEnabled — latched from env at boot — so a
	// lab enabled from Settings with no env var reported "enabled" everywhere
	// except here, and the token was silently never attached.
	if p.oauthMgr == nil || !p.oauthIdeEnabled() {
		return
	}
	cred, err := p.oauthMgr.ResolveUpstreamCredentialFull(oauthProvider, true)
	if err != nil || cred == nil || strings.TrimSpace(cred.Token) == "" {
		return
	}
	conn.APIKey = cred.Token
	conn.oauthSessionID = cred.SessionID
	if cred.AuthHeader != "" {
		conn.AuthHeader = cred.AuthHeader
	}
	if cred.AuthPrefix != "" {
		conn.AuthPrefix = cred.AuthPrefix
	}
}

// recordOAuthAccountRejection attributes an upstream 401/403 to the OAuth
// account that produced it, so the pool rotates off it and (for a hard auth
// failure) the account is marked restricted instead of being silently retried.
// No-op when the request did not use an OAuth account.
func (p *ProxyHandler) recordOAuthAccountRejection(conn *Connection, hard bool) {
	if conn == nil || p.oauthMgr == nil || conn.oauthSessionID == "" {
		return
	}
	p.oauthMgr.MarkOAuthAccountRejected(conn.OAuthProvider, conn.oauthSessionID, hard)
}

func (p *ProxyHandler) connForUpstream(conn *Connection) *Connection {
	if conn == nil {
		return nil
	}
	c := *conn
	if c.oauthSessionID == "" {
		p.applyConnectionAuth(&c)
	}
	return &c
}

// SetOAuthManager wires IDE OAuth sessions into the proxy (called from Server.New).
func (p *ProxyHandler) SetOAuthManager(m *auth.OAuthManager) {
	p.oauthMgr = m
}

// initMultiAccountPools loads all connections with pool_id, groups them,
// and creates a MultiAccountLB instance per pool.
func (p *ProxyHandler) initMultiAccountPools() {
	p.mabMu.Lock()
	defer p.mabMu.Unlock()

	p.multiAccountLBs = make(map[string]*lb.MultiAccountLB)

	rows, err := p.db.Conn().Query(
		`SELECT id, name, api_key, pool_id, priority, is_active
		 FROM connections
		 WHERE pool_id != '' AND is_active = 1
		 ORDER BY pool_id, priority ASC`)
	if err != nil {
		return
	}
	defer rows.Close()

	pools := make(map[string][]lb.Account)
	for rows.Next() {
		var id, name, apiKey, poolID string
		var priority int
		var isActive int
		if err := rows.Scan(&id, &name, &apiKey, &poolID, &priority, &isActive); err != nil {
			continue
		}
		pools[poolID] = append(pools[poolID], lb.Account{
			ID:       id,
			APIKey:   apiKey,
			Priority: priority,
			Active:   isActive == 1,
		})
	}

	for poolID, accounts := range pools {
		p.multiAccountLBs[poolID] = lb.NewMultiAccountLB(poolID, accounts)
	}
}

// RefreshMultiAccountPools re-reads multi-account pools from the database.
// Call after connection CRUD operations that change pool membership.
func (p *ProxyHandler) RefreshMultiAccountPools() {
	p.initMultiAccountPools()
}

// pickMultiAccountAPIKey selects an account from the pool and returns its API key.
// Returns the original API key if pool is not found or all accounts are rate-limited.
func (p *ProxyHandler) pickMultiAccountAPIKey(poolID, fallbackKey string) (string, string) {
	if poolID == "" {
		return fallbackKey, ""
	}
	p.mabMu.RLock()
	mab := p.multiAccountLBs[poolID]
	p.mabMu.RUnlock()
	if mab == nil {
		return fallbackKey, ""
	}
	acct, err := mab.Pick()
	if err != nil {
		return fallbackKey, ""
	}
	return acct.APIKey, acct.ID
}

// recordMultiAccountResult records success or failure for a pool account.
// success always goes through RecordSuccess; failure paths consult the B1
// classifier (lb.ClassifyUpstreamError) on the upstream body when the caller
// provides one, so a "rate limit exceeded" body on a 403 backs off
// exponentially instead of parking the account for an unrelated fixed window.
// errText == "" keeps pure status-driven behaviour.
//
// The returned cooldown is what the classifier chose (0 = caller's own
// default stands), surfaced for logging only.
func (p *ProxyHandler) recordMultiAccountResult(poolID, accountID string, success bool, isRateLimit bool) time.Duration {
	return p.recordMultiAccountResultClassified(poolID, accountID, success, isRateLimit, "")
}

// recordMultiAccountResultClassified drives the failure cooldown from the
// upstream's own wording. A positive classifier match ALWAYS uses the
// rate-limit slot with the classifier's cooldown — even when the HTTP status
// was 401/403 — because the text said the quota/capacity problem, not a dead
// key. No match: MarkAuthFailed-style caller choice wins unchanged.
func (p *ProxyHandler) recordMultiAccountResultClassified(poolID, accountID string, success bool, isRateLimit bool, errText string) time.Duration {
	if poolID == "" || accountID == "" {
		return 0
	}
	p.mabMu.RLock()
	mab := p.multiAccountLBs[poolID]
	p.mabMu.RUnlock()
	if mab == nil {
		return 0
	}
	if success {
		mab.RecordSuccess(accountID)
		return 0
	}
	mab.RecordFailure(accountID)
	if cls := lb.ClassifyUpstreamError("", 0, errText, 0); cls.ShouldFallback {
		// B1 matched on the body. Always rate-limit slot, classifier's
		// cooldown (exponential or fixed).
		mab.MarkRateLimitedWith(accountID, cls.Cooldown)
		return cls.Cooldown
	}
	if isRateLimit {
		mab.MarkRateLimited(accountID)
	}
	return 0
}

// markPoolAccountAuthFailed takes a rejected key out of the pool's rotation.
// Counts the failure too, so account health stats stay honest.
func (p *ProxyHandler) markPoolAccountAuthFailed(poolID, accountID string) {
	if poolID == "" || accountID == "" {
		return
	}
	p.mabMu.RLock()
	mab := p.multiAccountLBs[poolID]
	p.mabMu.RUnlock()
	if mab == nil {
		return
	}
	mab.RecordFailure(accountID)
	mab.MarkAuthFailed(accountID)
}

// poolAvailableAccounts reports how many accounts in the pool are still
// pickable. Zero means the pool is exhausted and the caller should fail over to
// a different connection instead of burning more requests here.
func (p *ProxyHandler) poolAvailableAccounts(poolID string) int {
	if poolID == "" {
		return 0
	}
	p.mabMu.RLock()
	mab := p.multiAccountLBs[poolID]
	p.mabMu.RUnlock()
	if mab == nil {
		return 0
	}
	return mab.AvailableCount()
}

// retryPoolAccounts is the auth-failure recovery loop for a multi-account
// connection. The first key already came back 401/403 and has been marked
// AuthFailed by the caller; this tries the remaining keys in the same pool,
// one upstream call each, until one succeeds or the pool is exhausted.
//
// Returns the successful *http.Response (body still open, caller owns closing
// it) and the winning account id, or (nil, "") when every remaining key was
// also rejected — the signal for the caller to fall over to another connection.
//
// Any key that also returns 401/403 is marked AuthFailed so the next Pick()
// skips it; a key that fails some other way (5xx, network) is left in rotation
// because that is not an auth problem. lastErr/lastStatus track the most recent
// failure so an exhausted pool reports a real upstream status, not a synthetic
// one. Bounded by the pickable-account count: no key is tried twice, so a pool
// of dead keys terminates instead of spinning.
func (p *ProxyHandler) retryPoolAccounts(
	r *http.Request,
	conn *Connection,
	body []byte,
	resolvedModel string,
	start time.Time,
	taskClass, modeLabel string,
	lastErr *string,
	lastStatus *int,
) (*http.Response, string) {
	if conn.PoolID == "" {
		return nil, ""
	}
	// One attempt per still-pickable account. AvailableCount already excludes
	// the key we just marked failed, so this is the exact number of untried
	// keys left.
	maxAttempts := p.poolAvailableAccounts(conn.PoolID)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		pickedKey, acctID := p.pickMultiAccountAPIKey(conn.PoolID, conn.APIKey)
		if acctID == "" {
			// Pool drained mid-loop (another request may have failed the last
			// key). Nothing left to try.
			return nil, ""
		}
		cpy := *conn
		cpy.APIKey = pickedKey
		if strings.TrimSpace(cpy.OAuthProvider) != "" {
			p.applyConnectionAuth(&cpy)
		}

		resp, err := p.doUpstream(r, &cpy, body)
		if err != nil {
			*lastErr = err.Error()
			// Transport error is not an auth problem; count it but leave the
			// key in rotation. Do not mark AuthFailed or we would wrongly evict
			// a good key on a transient blip.
			p.recordMultiAccountResult(conn.PoolID, acctID, false, false)
			continue
		}
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			*lastErr = string(b)
			*lastStatus = resp.StatusCode
			p.markPoolAccountAuthFailed(conn.PoolID, acctID)
			p.logRequest(resolvedModel, cpy.ID, cpy.Name, cpy.oauthSessionID, resp.StatusCode, time.Since(start).Milliseconds(), 0, 0, false, *lastErr, taskClass, modeLabel, apiKeyIDFromContext(r))
			continue
		}
		// Anything else (2xx, or even 429/5xx) is handed back to the main loop,
		// which already knows how to treat those on the returned response. The
		// win we care about — a working key — is covered, and non-auth statuses
		// keep their existing handling rather than being reinterpreted here.
		return resp, acctID
	}
	return nil, ""
}
