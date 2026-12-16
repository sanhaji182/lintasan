package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A spent account must be PARKED, not churned.
//
// Production 2026-12-15: a spent CommandCode account answered HTTP 400
// "insufficient credits"; the classifier put it on a 2s->5min exponential
// backoff and a 30s breaker, so every few minutes it was picked again, answered
// 400 again, and the walk over 4 accounts produced a steady flood of 400 and
// 503 ("circuit breaker open for <id>") rows while clients still needed a
// retry. The account is a deterministic stop: park it for the credit window,
// skip it silently, and serve from healthy accounts.
func TestSpentAccountParksAndStopsChattering(t *testing.T) {
	up := newCCFleetUpstream(t)
	p := buildHandler(t, false)
	seedCCFleet(t, p, up.srv.URL)

	for i := 0; i < 10; i++ {
		rr := doChatThroughProxy(t, p, fmt.Sprintf(`{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"p%d"}],"max_tokens":16}`, i))
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d: HTTP %d, want 200: %s", i, rr.Code, rr.Body.String())
		}
	}

	if hits := atomic.LoadInt64(&up.spentHits); hits > 1 {
		t.Errorf("spent account tried %d times over 10 requests; it must be parked after the first refusal", hits)
	}
	if b := p.getBreaker("conn-spent-hi"); b.Parked() != true {
		t.Errorf("spent account breaker is not parked (state allows=%v)", b.Allow())
	}
	// The parked account must not be re-walked on every request, which is what
	// wrote 8-20 503 rows per minute to request_logs in production.
	var rows int
	if err := p.db.Conn().QueryRow(`SELECT COUNT(*) FROM request_logs WHERE status = 503 AND connection_id = 'conn-spent-hi'`).Scan(&rows); err != nil {
		t.Fatalf("count 503 rows: %v", err)
	}
	if rows != 0 {
		t.Errorf("request_logs has %d 503 rows for the parked account; parked accounts must be skipped silently, not logged as breaker failures", rows)
	}
	// Provenance is recorded once, so the dashboard can show the spent account.
	var hits int
	if err := p.db.Conn().QueryRow(`SELECT credit_limit_hits FROM connections WHERE id = 'conn-spent-hi'`).Scan(&hits); err != nil {
		t.Fatalf("read credit_limit_hits: %v", err)
	}
	if hits != 1 {
		t.Errorf("credit_limit_hits = %d, want exactly 1 (one refusal recorded)", hits)
	}
}

// When EVERY candidate for a model is spent the client must get a proxy-level
// 503 that names the condition, never the upstream's 400 body: a client cannot
// act on "you have insufficient credits" — that is a fact about OUR account.
func TestAllAccountsSpentAnswers503NotEmpty400(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"success":false,"error":{"code":"BAD_REQUEST","status":400,"message":"You have insufficient credits to make this request."}}`))
	}))
	t.Cleanup(srv.Close)

	p := buildHandler(t, false)
	for _, c := range []struct {
		id       string
		priority int
	}{{"spent-a", 9}, {"spent-b", 5}} {
		if _, err := p.db.Conn().Exec(`
			INSERT INTO connections (id, name, base_url, api_key, format, chat_path, auth_header, auth_prefix, is_active, priority)
			VALUES (?, ?, ?, ?, 'commandcode', '/alpha/generate', 'Authorization', 'Bearer ', 1, ?)`,
			c.id, c.id, srv.URL, "spent-key", c.priority); err != nil {
			t.Fatalf("insert %s: %v", c.id, err)
		}
		if _, err := p.db.Conn().Exec(`INSERT INTO discovered_models (connection_id, model_id, is_active) VALUES (?, 'm', 1)`, c.id); err != nil {
			t.Fatalf("insert model: %v", err)
		}
	}

	rr := doChatThroughProxy(t, p, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("client got HTTP %d, want 503 when every account is spent: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "insufficient credits to make this request") {
		t.Errorf("raw upstream 400 body leaked to the client: %s", rr.Body.String())
	}
}

// A 429 that states its own reset time is an ACCOUNT stop, not a blip.
//
// Production 2026-12-15: CommandCode answered HTTP 429 "You've reached your
// weekly usage limit for your plan. Your limit resets at <ts>." The proxy backed
// off 30s, half-opened the breaker, and hit the same dead account again: 15 429
// rows and 29 "circuit breaker open" 503 rows per 10 minutes from ONE weekly
// allowance. Park until the stated reset instead.
func TestPlanReset429ParksAccount(t *testing.T) {
	reset := time.Now().UTC().Add(48 * time.Hour).Format("2006-01-02T15:04:05.000Z")
	var spentHits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.HasPrefix(key, "spent-") {
			atomic.AddInt64(&spentHits, 1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"success":false,"error":{"code":"RATE_LIMITED","status":429,"message":"You've reached your weekly usage limit for your plan. Your limit resets at ` + reset + `. Please wait for the window to reset or upgrade your plan to continue."}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(srv.Close)

	p := buildHandler(t, false)
	for _, c := range []struct {
		id, key  string
		priority int
	}{{"spent-429", "spent-key", 9}, {"live-429", "live-key", 5}} {
		if _, err := p.db.Conn().Exec(`
			INSERT INTO connections (id, name, base_url, api_key, format, chat_path, auth_header, auth_prefix, is_active, priority)
			VALUES (?, ?, ?, ?, 'commandcode', '/alpha/generate', 'Authorization', 'Bearer ', 1, ?)`,
			c.id, c.id, srv.URL, c.key, c.priority); err != nil {
			t.Fatalf("insert %s: %v", c.id, err)
		}
		if _, err := p.db.Conn().Exec(`INSERT INTO discovered_models (connection_id, model_id, is_active) VALUES (?, 'm', 1)`, c.id); err != nil {
			t.Fatalf("insert model: %v", err)
		}
	}

	for i := 0; i < 5; i++ {
		rr := doChatThroughProxy(t, p, fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"w%d"}],"max_tokens":16}`, i))
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d: HTTP %d, want 200: %s", i, rr.Code, rr.Body.String())
		}
	}
	if hits := atomic.LoadInt64(&spentHits); hits > 1 {
		t.Errorf("weekly-capped account tried %d times over 5 requests; the stated reset time must park it after the first refusal", hits)
	}
	if b := p.getBreaker("spent-429"); !b.Parked() {
		t.Error("weekly-capped account is not parked")
	}
}
