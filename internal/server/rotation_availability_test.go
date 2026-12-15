package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Availability must not depend on the rotation preference.
//
// The rotation setting decides WHICH account to spend first. It must never decide
// whether a fallback account exists at all: that is availability. Gating candidate
// widening on the same flag produced a real regression on staging — with rotation
// off, a spent primary was tripped by the credit classifier and, having no sibling
// candidate, every later request answered 503 ("circuit breaker open for <id>")
// even though four healthy accounts served the same model.
//
// These tests pin the separation so a future "simplification" that re-couples the
// two flags fails here instead of in production.

// seedFleetWithSpentPrimary inserts a spent high-priority account plus two healthy
// ones, all serving the same model.
func seedFleetWithSpentPrimary(t *testing.T, p *ProxyHandler, baseURL string) {
	t.Helper()
	insert := func(id, key string, priority int) {
		_, err := p.db.Conn().Exec(`
			INSERT INTO connections (id, name, base_url, api_key, format, chat_path, auth_header, auth_prefix, is_active, priority)
			VALUES (?, ?, ?, ?, 'commandcode', '/alpha/generate', 'Authorization', 'Bearer ', 1, ?)`,
			id, id, baseURL, key, priority)
		if err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		if _, err := p.db.Conn().Exec(`INSERT INTO discovered_models (connection_id, model_id, is_active) VALUES (?, 'm', 1)`, id); err != nil {
			t.Fatalf("insert model: %v", err)
		}
	}
	insert("spent-primary", "spent-key", 9)
	insert("healthy-a", "live-key-a", 5)
	insert("healthy-b", "live-key-b", 3)
}

// TestRotationOff_StillFailsOverFromSpentAccount is THE regression test: turning the
// rotation off must not remove the fallback path.
func TestRotationOff_StillFailsOverFromSpentAccount(t *testing.T) {
	up := newCCFleetUpstream(t)
	p := buildHandler(t, false)
	seedFleetWithSpentPrimary(t, p, up.srv.URL)

	if err := p.db.SetSetting(subscriptionRotationSettingKey, "false"); err != nil {
		t.Fatalf("disable rotation: %v", err)
	}

	rr := doChatThroughProxy(t, p, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)

	if rr.Code == http.StatusServiceUnavailable {
		t.Fatalf("503 with rotation off — availability was coupled to the rotation preference: %s", rr.Body.String())
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if atomic.LoadInt64(&up.liveHits) == 0 {
		t.Fatal("no healthy account was tried")
	}
}

// TestRotationOff_RepeatedRequestsKeepServing is the shape the staging repro had:
// after the spent account was discovered once, every SUBSEQUENT request 503'd. A
// single-shot assertion would miss that tail.
func TestRotationOff_RepeatedRequestsKeepServing(t *testing.T) {
	up := newCCFleetUpstream(t)
	p := buildHandler(t, false)
	seedFleetWithSpentPrimary(t, p, up.srv.URL)

	if err := p.db.SetSetting(subscriptionRotationSettingKey, "false"); err != nil {
		t.Fatalf("disable rotation: %v", err)
	}

	for i := 0; i < 5; i++ {
		rr := doChatThroughProxy(t, p, fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"r%d"}],"max_tokens":16}`, i))
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d: HTTP %d, want 200 (rotation off must not starve the route): %s",
				i, rr.Code, rr.Body.String())
		}
	}
}

// TestRotationOn_SpendsSoonestExpiringFirst pins the preference itself, so the
// separation above cannot be implemented by quietly ignoring the setting.
func TestRotationOn_SpendsSoonestExpiringFirst(t *testing.T) {
	var hits [2]int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.HasSuffix(key, "late") {
			atomic.AddInt64(&hits[1], 1)
		} else {
			atomic.AddInt64(&hits[0], 1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(srv.Close)

	p := buildHandler(t, false)
	// "late" has the HIGHER priority but expires later; rotation must prefer "soon".
	for _, c := range []struct {
		id, key   string
		priority  int
		expiresAt string
	}{
		{"conn-late", "key-late", 9, "2027-06-01T00:00:00Z"},
		{"conn-soon", "key-soon", 1, "2026-12-18T00:00:00Z"},
	} {
		if _, err := p.db.Conn().Exec(`
			INSERT INTO connections (id, name, base_url, api_key, format, chat_path, auth_header, auth_prefix, is_active, priority, subscription_ends_at)
			VALUES (?, ?, ?, ?, 'openai', '/v1/chat/completions', 'Authorization', 'Bearer ', 1, ?, ?)`,
			c.id, c.id, srv.URL, c.key, c.priority, c.expiresAt); err != nil {
			t.Fatalf("insert %s: %v", c.id, err)
		}
		if _, err := p.db.Conn().Exec(`INSERT INTO discovered_models (connection_id, model_id, is_active) VALUES (?, 'm', 1)`, c.id); err != nil {
			t.Fatalf("insert model: %v", err)
		}
	}

	rr := doChatThroughProxy(t, p, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if got := atomic.LoadInt64(&hits[0]); got == 0 {
		t.Errorf("the soonest-expiring account was never used (soon=%d late=%d); rotation is not being applied",
			hits[0], hits[1])
	}
}
