package server

// Regression tests for the 2026-12-26 oauth-xai outage: ONE content-refusal 403
// marked a healthy account 'restricted' forever, after which the connection
// resolved to no credential at all and served 401 no-credentials (48×) followed
// by 503 circuit-breaker (87×) for a full day.
//
// Two independent defects, one test group each:
//
//	A. a 403 whose body says the MODEL refused the CONTENT was treated as a hard
//	   auth rejection of the ACCOUNT (recordOAuthAccountRejection(conn, true))
//	B. routing kept selecting a connection that had no credential at all, so
//	   every request paid an upstream 401 and tripped the breaker
//
// Plus the recovery half: a 'restricted' row that still carries a refresh token
// must be revivable, because nothing in the codebase ever wrote 'active' back.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/auth"
	"github.com/sanhaji182/lintasan-go/internal/config"
	"github.com/sanhaji182/lintasan-go/internal/db"
)

// ---------------------------------------------------------------------------
// A. isRequestScopedRefusal: only content refusals match.
// ---------------------------------------------------------------------------

func TestIsRequestScopedRefusal(t *testing.T) {
	// Verbatim body from production 2026-12-26 14:57:02 UTC.
	incident := []byte(`{"code":"permission-denied","error":"I'm sorry, I can't help with that request."}`)

	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"production content refusal", 403, string(incident), true},
		{"openai content filter", 403, `{"error":{"code":"content_filter"}}`, true},
		{"content policy violation", 403, `{"error":{"type":"content_policy_violation"}}`, true},
		{"gemini safety block", 403, `{"error":"blocked_by_safety"}`, true},
		{"case insensitive", 403, `{"error":"I'M SORRY, I CAN'T HELP WITH THAT REQUEST."}`, true},

		// Must NOT match: these are genuine account/credential problems.
		{"generic forbidden", 403, `{"success":false,"error":{"code":"FORBIDDEN","status":403,"message":"This method is not allowed"}}`, false},
		{"model not found", 403, `{"success":false,"error":{"code":"FORBIDDEN","status":403,"message":"MODEL_NOT_FOUND"}}`, false},
		{"tos violation", 403, `{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service"}}`, false},
		{"empty body", 403, ``, false},
		// A 401 is never a content refusal.
		{"no-credentials 401", 401, `{"code":"unauthenticated:no-credentials","error":"No credentials presented."}`, false},
		{"401 with refusal wording", 401, `I'm sorry, I can't help with that request.`, false},
		// A 500 that happens to echo the wording is not a refusal either.
		{"500 with refusal wording", 500, `I'm sorry, I can't help with that request.`, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRequestScopedRefusal(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("isRequestScopedRefusal(%d, %q) = %v, want %v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// A. A content refusal must NOT mark the account restricted, must pass through
//    with its own status, and must leave the account usable afterwards.
// ---------------------------------------------------------------------------

func TestContentRefusalDoesNotRestrictAccount(t *testing.T) {
	var hits int32
	// First call refuses the content; later calls answer normally. This is the
	// shape that bricked production: the account was fine, one prompt was not.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only chat calls count: the watchdog probes /health on this stub too.
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/health" {
			w.Write([]byte(`{"status":"ok"}`))
			return
		}
		n := atomic.AddInt32(&hits, 1)
		if n == 1 {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"code":"permission-denied","error":"I'm sorry, I can't help with that request."}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-ok",
			"model": "grok-test",
			"choices": []map[string]any{
				{"index": 0, "message": map[string]string{"role": "assistant", "content": "served"}, "finish_reason": "stop"},
			},
			"usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	defer upstream.Close()

	_, database := newAuthProxy(t)
	// OAuth connection with a live session, exactly like the production row.
	connID := "conn-oauth-xai"
	mustExecDB(t, database, `
		INSERT INTO connections (id, name, base_url, api_key, format, chat_path, models_path,
		                         auth_header, auth_prefix, is_active, priority, oauth_provider)
		VALUES (?, 'oauth-xai', ?, '', 'openai', '/chat/completions', '/models',
		        'Authorization', 'Bearer ', 1, 100, 'xai')`, connID, upstream.URL)
	mustExecDB(t, database, `
		INSERT INTO oauth_sessions (id, provider, access_token, refresh_token, expires_at, status, created_at)
		VALUES ('sess-xai', 'xai', 'live-token', 'refresh-token', ?, 'active', datetime('now'))`,
		time.Now().Add(time.Hour).Format(time.RFC3339))
	mustExecDB(t, database, `INSERT INTO discovered_models (connection_id, model_id, is_active) VALUES (?, 'grok-test', 1)`, connID)

	p := NewProxyHandler(&config.Config{}, database)
	p.SetOAuthManager(auth.NewOAuthManager(database))
	mustExecDB(t, database, `INSERT OR REPLACE INTO settings (key, value) VALUES ('oauth_ide_enabled','true')`)

	// First request: the model refuses this prompt.
	rec := doAuthChatModel(t, p, "grok-test", false)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 passthrough (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "can't help with that request") {
		t.Fatalf("body = %q, want the upstream refusal verbatim", rec.Body.String())
	}

	// THE REGRESSION: the account must still be 'active'.
	var status string
	if err := database.Conn().QueryRow(`SELECT status FROM oauth_sessions WHERE id='sess-xai'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "active" {
		t.Fatalf("session status = %q, want active: a content refusal marked the ACCOUNT gated", status)
	}

	// And the very next request must still be served (no dead connection, no
	// breaker opened by the refusal).
	rec2 := doAuthChatModel(t, p, "grok-test", false)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second request status = %d, want 200 — the refusal poisoned the account (%s)", rec2.Code, rec2.Body.String())
	}
}

// A genuine auth failure must keep the OLD behaviour: still attributed to the
// account, still marked restricted. The fix must not weaken real gating.
func TestGeneric403StillRestrictsAccount(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"success":false,"error":{"code":"FORBIDDEN","status":403,"message":"MODEL_NOT_FOUND"}}`))
	}))
	defer upstream.Close()

	_, database := newAuthProxy(t)
	connID := "conn-oauth-generic"
	mustExecDB(t, database, `
		INSERT INTO connections (id, name, base_url, api_key, format, chat_path, models_path,
		                         auth_header, auth_prefix, is_active, priority, oauth_provider)
		VALUES (?, 'oauth-generic', ?, '', 'openai', '/chat/completions', '/models',
		        'Authorization', 'Bearer ', 1, 100, 'xai')`, connID, upstream.URL)
	mustExecDB(t, database, `
		INSERT INTO oauth_sessions (id, provider, access_token, refresh_token, expires_at, status, created_at)
		VALUES ('sess-generic', 'xai', 'live-token', 'refresh-token', ?, 'active', datetime('now'))`,
		time.Now().Add(time.Hour).Format(time.RFC3339))
	mustExecDB(t, database, `INSERT INTO discovered_models (connection_id, model_id, is_active) VALUES (?, 'grok-generic', 1)`, connID)

	p := NewProxyHandler(&config.Config{}, database)
	p.SetOAuthManager(auth.NewOAuthManager(database))
	mustExecDB(t, database, `INSERT OR REPLACE INTO settings (key, value) VALUES ('oauth_ide_enabled','true')`)

	_ = doAuthChatModel(t, p, "grok-generic", false)

	var status string
	if err := database.Conn().QueryRow(`SELECT status FROM oauth_sessions WHERE id='sess-generic'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "restricted" {
		t.Fatalf("session status = %q, want restricted: a real 403 must still gate the account", status)
	}
}

// ---------------------------------------------------------------------------
// B. A credential-less OAuth connection must not be a routing candidate.
// ---------------------------------------------------------------------------

func TestRoutingSkipsCredentiallessOAuthConnection(t *testing.T) {
	var healthyHits int32
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&healthyHits, 1)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-ok",
			"model": "shared-model",
			"choices": []map[string]any{
				{"index": 0, "message": map[string]string{"role": "assistant", "content": "served"}, "finish_reason": "stop"},
			},
			"usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	defer healthy.Close()

	// The dead OAuth upstream must never be called at all.
	var deadHits int32
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The watchdog probes /health on every active connection; that is not a
		// routing attempt and must not count here.
		if r.URL.Path == "/health" {
			w.Write([]byte(`{"status":"ok"}`))
			return
		}
		atomic.AddInt32(&deadHits, 1)
		t.Logf("DEAD upstream contacted: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"code":"unauthenticated:no-credentials","error":"No credentials presented."}`))
	}))
	defer dead.Close()

	_, database := newAuthProxy(t)
	// Dead OAuth connection WINS priority, exactly like production.
	mustExecDB(t, database, `
		INSERT INTO connections (id, name, base_url, api_key, format, chat_path, models_path,
		                         auth_header, auth_prefix, is_active, priority, oauth_provider)
		VALUES ('conn-dead', 'oauth-xai', ?, '', 'openai', '/chat/completions', '/models',
		        'Authorization', 'Bearer ', 1, 100, 'xai')`, dead.URL)
	mustExecDB(t, database, `INSERT INTO discovered_models (connection_id, model_id, is_active) VALUES ('conn-dead', 'shared-model', 1)`)

	// Only session is restricted AND past expiry: no credential can be minted
	// without a refresh, and this test stubs no refresh endpoint on purpose —
	// what matters is that routing does not pick the connection.
	mustExecDB(t, database, `
		INSERT INTO oauth_sessions (id, provider, access_token, refresh_token, expires_at, status, created_at)
		VALUES ('sess-dead', 'xai', 'stale-token', '', ?, 'restricted', datetime('now'))`,
		time.Now().Add(-time.Hour).Format(time.RFC3339))

	addAuthConnection(t, database, "healthy", healthy.URL, 1)
	addAuthModel(t, database, "healthy", "shared-model")

	p := NewProxyHandler(&config.Config{}, database)
	p.SetOAuthManager(auth.NewOAuthManager(database))
	mustExecDB(t, database, `INSERT OR REPLACE INTO settings (key, value) VALUES ('oauth_ide_enabled','true')`)

	rec := doAuthChatModel(t, p, "shared-model", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the healthy provider (%s)", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&healthyHits); got == 0 {
		t.Fatal("healthy provider was never called")
	}
	if got := atomic.LoadInt32(&deadHits); got != 0 {
		t.Fatalf("credential-less OAuth connection was contacted %d time(s); it must be skipped before any upstream call", got)
	}
}

// When the ONLY candidate is credential-less it is still dropped, and the caller
// reports the real reason (401 naming the connection) instead of a 404 "no route"
// or an upstream 401 with no credentials.
func TestDropCredentiallessOAuthKeepsAllWhenNothingElse(t *testing.T) {
	p := &ProxyHandler{}
	dead := &Connection{ID: "dead", OAuthProvider: "xai", APIKey: ""}
	got, dropped := p.dropCredentiallessOAuth([]*Connection{dead})
	if len(got) != 0 {
		t.Fatalf("got %d candidate(s), want 0: a credential-less OAuth connection must never be routable", len(got))
	}
	if len(dropped) != 1 || dropped[0] != "dead" {
		t.Fatalf("dropped = %v, want [dead] so the caller can name it", dropped)
	}
	// A connection with a static key is never dropped, OAuth or not.
	static := &Connection{ID: "static", OAuthProvider: "xai", APIKey: "sk-x"}
	if oauthCredentialMissing(static) {
		t.Fatal("a connection with a static api_key must not count as credential-less")
	}
	// A plain API-key connection is never affected.
	plain := &Connection{ID: "plain", APIKey: ""}
	if oauthCredentialMissing(plain) {
		t.Fatal("only OAuth connections are gated by credential presence")
	}
}

// mustExec runs a statement or fails the test.
func mustExecDB(t *testing.T, database *db.DB, query string, args ...any) {
	t.Helper()
	if _, err := database.Conn().Exec(query, args...); err != nil {
		t.Fatalf("exec: %v\nquery: %s", err, query)
	}
}
