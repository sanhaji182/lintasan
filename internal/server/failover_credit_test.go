package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// End-to-end failover for a spent account.
//
// Reproduces the 2026-12-15 production shape: two CommandCode accounts with zero
// credits, three with balance, and a plain model route that yields ONE candidate.
// Before the fix every request died on the highest-priority (spent) account with
// its 400 passed straight through, while the healthy accounts were never tried.
//
// The assertion is on behaviour, not on internals: the client must get a 200 and
// the spent account must stop being handed requests.

// ccFleetUpstream is a fake CommandCode upstream that answers per API key:
// spent keys get the real 400 body, healthy keys get a valid completion.
type ccFleetUpstream struct {
	srv       *httptest.Server
	spentHits int64
	liveHits  int64
	seen      []string
}

func newCCFleetUpstream(t *testing.T) *ccFleetUpstream {
	t.Helper()
	f := &ccFleetUpstream{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.HasPrefix(key, "spent-") {
			atomic.AddInt64(&f.spentHits, 1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"success":false,"error":{"code":"BAD_REQUEST","status":400,"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","docs":"https://commandcode.ai/docs/reference/errors/bad_request"}}`))
			return
		}
		atomic.AddInt64(&f.liveHits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// seedCCFleet inserts spendable accounts exactly as the real fleet had them:
// the SPENT account carries the highest priority, so priority alone picks a dead
// account first — that is the arrangement that hid the bug.
func seedCCFleet(t *testing.T, p *ProxyHandler, baseURL string) {
	t.Helper()
	insert := func(id, name, key string, priority int) {
		_, err := p.db.Conn().Exec(`
			INSERT INTO connections (id, name, base_url, api_key, format, chat_path, auth_header, auth_prefix, is_active, priority)
			VALUES (?, ?, ?, ?, 'commandcode', '/alpha/generate', 'Authorization', 'Bearer ', 1, ?)`,
			id, name, baseURL, key, priority)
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
	insert("conn-spent-hi", "spent-high-priority", "spent-key-1", 9)
	insert("conn-live-1", "live-one", "live-key-1", 5)
	insert("conn-live-2", "live-two", "live-key-2", 3)
}

func doChatThroughProxy(t *testing.T, p *ProxyHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	p.HandleChatCompletions(rr, req)
	return rr
}

// TestChatCompletions_FailsOverFromSpentAccount is THE regression test for
// "failover kenapa tidak berjalan": a spent account must not terminate the
// request while a healthy account for the same model is available.
func TestChatCompletions_FailsOverFromSpentAccount(t *testing.T) {
	up := newCCFleetUpstream(t)
	p := buildHandler(t, false)
	seedCCFleet(t, p, up.srv.URL)

	rr := doChatThroughProxy(t, p, `{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)

	if rr.Code != http.StatusOK {
		t.Fatalf("client got HTTP %d, want 200 — the request died on the spent account: %s",
			rr.Code, rr.Body.String())
	}
	if atomic.LoadInt64(&up.liveHits) == 0 {
		t.Fatal("a healthy account was never tried")
	}
	// The client must receive the model's answer, not the spent account's error.
	if !strings.Contains(rr.Body.String(), `"content":"ok"`) {
		t.Errorf("response is not the healthy account's completion: %s", rr.Body.String())
	}
}

// TestChatCompletions_SpentAccountStopsBeingPicked proves the account is
// ATTRIBUTED, not merely skipped once: without the cooldown the failover works
// per-request and the dead account is chosen again on the very next call.
func TestChatCompletions_SpentAccountStopsBeingPicked(t *testing.T) {
	up := newCCFleetUpstream(t)
	p := buildHandler(t, false)
	seedCCFleet(t, p, up.srv.URL)

	for i := 0; i < 3; i++ {
		rr := doChatThroughProxy(t, p, fmt.Sprintf(`{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"call %d"}],"max_tokens":16}`, i))
		if rr.Code != http.StatusOK {
			t.Fatalf("call %d: HTTP %d, want 200", i, rr.Code)
		}
	}

	// Once the spent account is cooled down, it should stop taking traffic. Allow
	// the first request to hit it (that is how the cooldown is discovered).
	if hits := atomic.LoadInt64(&up.spentHits); hits > 1 {
		t.Errorf("spent account was tried %d times across 3 requests; it should be cooled down after the first failure", hits)
	}
}

// TestChatCompletions_Malformed400DoesNotCoolDownAccounts documents a deliberate
// scope boundary rather than a desired behaviour.
//
// A malformed request is answered identically by every account, so retrying it
// across the fleet turns one caller bug into N upstream calls. The proxy's
// existing "more candidates => try the next" rule still applies to 4xx, so the
// request IS attempted on a second candidate. What must NOT happen is that a
// caller's bug cools down healthy accounts: the breaker only opens after three
// consecutive failures and a success resets it, so accounts must remain usable.
func TestChatCompletions_Malformed400DoesNotCoolDownAccounts(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"messages must not be empty"}}`))
	}))
	t.Cleanup(srv.Close)

	p := buildHandler(t, false)
	for i, id := range []string{"conn-a", "conn-b"} {
		if _, err := p.db.Conn().Exec(`
			INSERT INTO connections (id, name, base_url, api_key, format, chat_path, auth_header, auth_prefix, is_active, priority)
			VALUES (?, ?, ?, ?, 'openai', '/v1/chat/completions', 'Authorization', 'Bearer ', 1, ?)`,
			id, id, srv.URL, "key-"+id, 9-i); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		if _, err := p.db.Conn().Exec(`INSERT INTO discovered_models (connection_id, model_id, is_active) VALUES (?, 'm', 1)`, id); err != nil {
			t.Fatalf("insert model: %v", err)
		}
	}

	rr := doChatThroughProxy(t, p, `{"model":"m","messages":[],"max_tokens":16}`)

	// The client must see the upstream's real error, not a synthesized one.
	if rr.Code != http.StatusBadRequest {
		t.Errorf("client should receive the upstream 400, got %d: %s", rr.Code, rr.Body.String())
	}
	// And a caller bug must not be attributed as a stop-class account failure.
	for _, id := range []string{"conn-a", "conn-b"} {
		if !p.getBreaker(id).Allow() {
			t.Errorf("account %s was cooled down by a MALFORMED REQUEST; a caller bug must not disable capacity", id)
		}
	}
}

// TestResolveRoute_OrdersByExpiryEndToEnd proves the rotation reaches the real
// candidate list, not just the helper: resolveRoute must return the
// soonest-expiring account first.
//
// Widening is deliberately NOT resolveRoute's job (it runs before the hedge
// decision), so this test widens explicitly the way the request path does.
func TestResolveRoute_OrdersByExpiryEndToEnd(t *testing.T) {
	up := newCCFleetUpstream(t)
	p := buildHandler(t, false)
	seedCCFleet(t, p, up.srv.URL)

	// Give the two live accounts different period ends; the one expiring sooner
	// must be tried first even though it has lower priority.
	if _, err := p.db.Conn().Exec(`UPDATE connections SET subscription_ends_at='2026-12-20T00:00:00Z', priority=1 WHERE id='conn-live-2'`); err != nil {
		t.Fatalf("set expiry: %v", err)
	}
	if _, err := p.db.Conn().Exec(`UPDATE connections SET subscription_ends_at='2027-01-20T00:00:00Z', priority=8 WHERE id='conn-live-1'`); err != nil {
		t.Fatalf("set expiry: %v", err)
	}
	if _, err := p.db.Conn().Exec(`UPDATE connections SET subscription_ends_at='2026-12-16T00:00:00Z' WHERE id='conn-spent-hi'`); err != nil {
		t.Fatalf("set expiry: %v", err)
	}
	// Clear the memo cache so the new values are read.
	subscriptionExpiryMu.Lock()
	subscriptionExpiryCache = map[string]subscriptionExpiryCacheEntry{}
	subscriptionExpiryMu.Unlock()

	candidates, _, _, err := p.resolveRoute("deepseek/deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("resolveRoute: %v", err)
	}

	// resolveRoute returns the router's intended order for the accounts it picked.
	candidates = p.widenCandidatesForRotation(candidates, "deepseek/deepseek-v4.1-flash")

	if len(candidates) < 3 {
		t.Fatalf("expected the rotation to widen to all 3 accounts, got %d (%v)", len(candidates), idsOf(candidates))
	}
	if candidates[0].ID != "conn-spent-hi" {
		t.Errorf("soonest-expiring account should be first, got %q (order: %v)",
			candidates[0].ID, idsOf(candidates))
	}
	if candidates[1].ID != "conn-live-2" {
		t.Errorf("second soonest should follow, got %q (order: %v)", candidates[1].ID, idsOf(candidates))
	}

	// And the request must still succeed by falling over the spent account.
	rr := doChatThroughProxy(t, p, `{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200: %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
}
