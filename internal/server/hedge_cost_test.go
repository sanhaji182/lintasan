package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Hedging cost control.
//
// Hedging races two accounts for the same request, so a hit bills the upstream
// TWICE. That was invisible while a plain model route always yielded exactly one
// candidate; widening candidates (expiry rotation + 4xx failover) makes these
// routes multi-candidate, which would silently double spend on every non-streaming
// request. These tests pin the two conditions that keep a race from being paid for
// when it cannot help.

// TestShouldHedge_SkipsTrippedAccount: a tripped breaker is a known-dead account.
// Racing it bills the healthy sibling twice to rediscover that.
func TestShouldHedge_SkipsTrippedAccount(t *testing.T) {
	p := buildHandler(t, false)
	a := &Connection{ID: "a", Name: "a", IsActive: 1, Priority: 5}
	b := &Connection{ID: "b", Name: "b", IsActive: 1, Priority: 4}

	if !p.shouldHedge(false, false, []*Connection{a, b}) {
		t.Fatal("two healthy candidates should be hedge-eligible")
	}

	p.getBreaker("b").Trip()
	if p.shouldHedge(false, false, []*Connection{a, b}) {
		t.Error("a tripped account must not be raced: it would bill the healthy side twice")
	}
}

// TestShouldHedge_SkipsInactiveAccount: rotation can surface an inactive account in
// the candidate list; racing it is pure waste.
func TestShouldHedge_SkipsInactiveAccount(t *testing.T) {
	p := buildHandler(t, false)
	a := &Connection{ID: "a", Name: "a", IsActive: 1}
	b := &Connection{ID: "b", Name: "b", IsActive: 0}

	if p.shouldHedge(false, false, []*Connection{a, b}) {
		t.Error("an inactive account must not be raced")
	}
}

// TestShouldHedge_StillGatesOnStreamAndSetting preserves the pre-existing contract
// so nothing regresses for the paths that legitimately hedge.
func TestShouldHedge_StillGatesOnStreamAndSetting(t *testing.T) {
	p := buildHandler(t, false)
	pair := []*Connection{
		{ID: "a", Name: "a", IsActive: 1},
		{ID: "b", Name: "b", IsActive: 1},
	}

	if p.shouldHedge(true, false, pair) {
		t.Error("streaming must not hedge")
	}
	if p.shouldHedge(false, true, pair) {
		t.Error("direct/combo mode must not hedge")
	}
	if p.shouldHedge(false, false, pair[:1]) {
		t.Error("a single candidate must not hedge")
	}
	if err := p.db.SetSetting("hedged_requests_enabled", "false"); err != nil {
		t.Fatalf("set setting: %v", err)
	}
	if p.shouldHedge(false, false, pair) {
		t.Error("the dashboard toggle must still disable hedging")
	}
}

// TestChatCompletions_NoDoubleBilledHedgeWhenAccountTripped is the end-to-end guard
// on money: with a spent account tripped, a request must cost exactly ONE upstream
// call, not two and not three.
func TestChatCompletions_NoDoubleBilledHedgeWhenAccountTripped(t *testing.T) {
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Count only the chat call: the background health monitor also probes
		// /health on every configured connection, and counting that would make this
		// test assert about the monitor instead of about hedging.
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		atomic.AddInt64(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(srv.Close)

	p := buildHandler(t, false)
	for i, id := range []string{"conn-a", "conn-b"} {
		if _, err := p.db.Conn().Exec(`
			INSERT INTO connections (id, name, base_url, api_key, format, chat_path, auth_header, auth_prefix, is_active, priority)
			VALUES (?, ?, ?, ?, 'openai', '/v1/chat/completions', 'Authorization', 'Bearer ', 1, ?)`,
			id, id, srv.URL, "key-"+id, 5-i); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		if _, err := p.db.Conn().Exec(`INSERT INTO discovered_models (connection_id, model_id, is_active) VALUES (?, 'm', 1)`, id); err != nil {
			t.Fatalf("insert model: %v", err)
		}
	}

	// Simulate the steady state after a spent account was discovered: tripped.
	p.getBreaker("conn-b").Trip()

	rr := doChatThroughProxy(t, p, fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"uniq-%d"}],"max_tokens":16}`, 1))
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if n := atomic.LoadInt64(&calls); n != 1 {
		t.Errorf("upstream was called %d times for one request; a hedged race against a tripped account bills twice", n)
	}
	if strings.Contains(rr.Header().Get("X-Lintasan-Hedge"), "hit") {
		t.Error("hedge should not have fired while one candidate was tripped")
	}
}
