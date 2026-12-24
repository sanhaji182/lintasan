package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sanhaji182/lintasan-go/internal/circuit"
)

// seedRateLimitedConn registers one connection answering from baseURL and maps
// the model to it, reusing the same schema the failover tests use.
func seedRateLimitedConn(t *testing.T, p *ProxyHandler, id, baseURL string) {
	t.Helper()
	_, err := p.db.Conn().Exec(`
		INSERT INTO connections (id, name, base_url, api_key, format, chat_path, auth_header, auth_prefix, is_active, priority)
		VALUES (?, ?, ?, 'rl-key', 'commandcode', '/alpha/generate', 'Authorization', 'Bearer ', 1, 10)`,
		id, id+"-name", baseURL)
	if err != nil {
		t.Fatalf("insert connection %s: %v", id, err)
	}
	_, err = p.db.Conn().Exec(`
		INSERT INTO discovered_models (connection_id, model_id, is_active)
		VALUES (?, 'deepseek/deepseek-v4.1-flash', 1)`, id)
	if err != nil {
		t.Fatalf("insert model for %s: %v", id, err)
	}
}

// TestRateLimitDoesNotOpenBreaker is the regression pin for the largest source of
// production 503s measured on 2026-12-24.
//
// The upstream returned 429 in bursts. The 429 path called breaker.Failure(), so
// three throttled requests in a row opened the connection's breaker; every
// subsequent request was then refused locally with 503 ("circuit breaker open")
// until the 30s cooldown elapsed. On connection 449f22eb (Baruna) that produced
// 945 client-visible 503s across 20 episodes in one day, while that same account
// returned 200 for 222 requests during those very windows and 259 whole seconds
// had no successful response at all.
//
// The account was never unhealthy. It was being asked faster than its quota, and
// the breaker converted "slow down" into "gone".
//
// A 429 must leave the breaker CLOSED and the account in rotation.
func TestRateLimitDoesNotOpenBreaker(t *testing.T) {
	var hits int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
	}))
	defer upstream.Close()

	p := buildHandler(t, false)
	seedRateLimitedConn(t, p, "rl-conn", upstream.URL)

	for i := 0; i < 6; i++ { // twice the breaker threshold
		doChatThroughProxy(t, p, `{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	}

	b := p.getBreaker("rl-conn")
	if b.State() != circuit.StateClosed {
		t.Fatalf("429s must not open the breaker: state=%v failures=%d", b.State(), b.Failures())
	}
	if b.Failures() != 0 {
		t.Fatalf("429s must not accumulate health failures, got %d", b.Failures())
	}
	if !b.Allow() {
		t.Fatal("a throttled account must stay in rotation")
	}
	// Prove the account was actually exercised: zero hits would also yield
	// Failures()==0 and would hide the very bug this test pins.
	if got := atomic.LoadInt64(&hits); got == 0 {
		t.Fatal("upstream was never called; the test proves nothing")
	}
}

// TestRealUpstreamFailureStillOpensBreaker guards the other direction: genuine
// upstream death must still be counted, or the fix would blind the breaker.
func TestRealUpstreamFailureStillOpensBreaker(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`error code: 502`))
	}))
	defer upstream.Close()

	p := buildHandler(t, false)
	seedRateLimitedConn(t, p, "dead-conn", upstream.URL)

	for i := 0; i < 5; i++ {
		doChatThroughProxy(t, p, `{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	}

	b := p.getBreaker("dead-conn")
	if b.Failures() == 0 {
		t.Fatal("genuine upstream failures must still count against the breaker")
	}
}

// TestRateLimitStillDeliversErrorToClient pins that throttling still reaches the
// caller. The fix is about rotation health only; swallowing the 429 would leave
// the client with no backoff signal at all.
func TestRateLimitStillDeliversErrorToClient(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
	}))
	defer upstream.Close()

	p := buildHandler(t, false)
	seedRateLimitedConn(t, p, "rl-ra", upstream.URL)

	rec := doChatThroughProxy(t, p, `{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)

	if rec.Code < 400 {
		t.Fatalf("a throttled request must surface an error to the client, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(strings.ToLower(body), "rate") && !strings.Contains(body, "429") {
		t.Errorf("the client should still learn it was rate limited, got: %s", body)
	}
}
