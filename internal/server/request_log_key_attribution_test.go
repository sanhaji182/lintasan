package server

// request_log_key_attribution_test.go — which API key carried a request.
//
// Written because /dashboard/logs shipped without any key column and the answer
// to "request ini dibawa key siapa" was unrecoverable after the fact: the auth
// middleware resolved the key, then threw the identity away. These tests pin the
// contract at both ends — the writer persists the id verbatim (including the
// empty string for non-dashboard-key traffic), and the readers expose and filter
// on it without inventing attribution.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// reqWithKey builds a request whose context carries the given dashboard key
// policy, exactly as authMiddleware installs it.
func reqWithKey(id, name string) *http.Request {
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	ctx := withVirtualKeyPolicy(context.Background(), &VirtualKeyPolicy{ID: id, Name: name})
	return r.WithContext(ctx)
}

// TestLogRequestPersistsKeyID is the writer half: the id that authenticated the
// request lands on the row unchanged.
func TestLogRequestPersistsKeyID(t *testing.T) {
	h := newTestProxyHandler(t)
	const keyID = "ebd7492b-00a8-4516-9374-c18027f729a1"

	h.logRequest("m", "c-key", "prov", "", 200, 10, 5, 3, false, "", "chat", "normal", keyID)

	var got string
	if err := h.db.Conn().QueryRow(
		`SELECT COALESCE(key_id,'') FROM request_logs WHERE connection_id = 'c-key' LIMIT 1`,
	).Scan(&got); err != nil {
		t.Fatalf("query key_id: %v", err)
	}
	if got != keyID {
		t.Fatalf("key_id = %q, want %q — the key that authenticated the request must be persisted verbatim", got, keyID)
	}
}

// TestLogRequestPersistsEmptyKeyIDForNonKeyTraffic: master-key and dashboard-JWT
// traffic has no dashboard key, and the row must say so with ” rather than
// borrowing an identity. A fabricated attribution is worse than none.
func TestLogRequestPersistsEmptyKeyIDForNonKeyTraffic(t *testing.T) {
	h := newTestProxyHandler(t)

	h.logRequest("m", "c-nokey", "prov", "", 200, 10, 5, 3, false, "", "chat", "normal", "")

	var got string
	if err := h.db.Conn().QueryRow(
		`SELECT COALESCE(key_id,'') FROM request_logs WHERE connection_id = 'c-nokey' LIMIT 1`,
	).Scan(&got); err != nil {
		t.Fatalf("query key_id: %v", err)
	}
	if got != "" {
		t.Fatalf("key_id = %q, want empty for master-key/JWT traffic", got)
	}
}

// TestAPIKeyIDFromContext pins the context accessor both the proxy and the pool
// retry loop read. A nil policy and a nil request must both yield "" — not panic,
// and not a sentinel that a reader could mistake for a key id.
func TestAPIKeyIDFromContext(t *testing.T) {
	if got := apiKeyIDFromContext(reqWithKey("id-1", "zed")); got != "id-1" {
		t.Errorf("apiKeyIDFromContext = %q, want id-1", got)
	}
	if got := apiKeyIDFromContext(httptest.NewRequest("POST", "/v1/chat/completions", nil)); got != "" {
		t.Errorf("apiKeyIDFromContext on an unauthenticated-key request = %q, want empty", got)
	}
	if got := apiKeyIDFromContext(nil); got != "" {
		t.Errorf("apiKeyIDFromContext(nil) = %q, want empty", got)
	}
}

// TestLogsAPIExposesAndFiltersKeyID is the reader half: /api/logs must return the
// column and honour the `key` filter, including the `none` bucket.
func TestLogsAPIExposesAndFiltersKeyID(t *testing.T) {
	s := newRESTTestServer(t)

	if _, err := s.db.Conn().Exec(`
		INSERT INTO request_logs (id, connection_id, provider, model, status, created_at, key_id)
		VALUES
		 ('k1','c1','prov','m',200,'2026-12-24 10:00:00','key-a'),
		 ('k2','c1','prov','m',200,'2026-12-24 10:01:00','key-a'),
		 ('k3','c1','prov','m',200,'2026-12-24 10:02:00','key-b'),
		 ('k4','c1','prov','m',200,'2026-12-24 10:03:00','')`); err != nil {
		t.Fatalf("seed logs: %v", err)
	}

	get := func(url string) []map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleLogs(rec, httptest.NewRequest("GET", url, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got HTTP %d, want 200", url, rec.Code)
		}
		var resp struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: decode: %v", url, err)
		}
		return resp.Data
	}

	all := get("/api/logs")
	if len(all) != 4 {
		t.Fatalf("unfiltered = %d rows, want 4", len(all))
	}
	for _, row := range all {
		if _, ok := row["key_id"]; !ok {
			t.Fatalf("row %v has no key_id field — the UI cannot attribute the request", row)
		}
	}

	if a := get("/api/logs?key=key-a"); len(a) != 2 {
		t.Errorf("key=key-a = %d rows, want 2", len(a))
	} else if a[0]["key_id"] != "key-a" {
		t.Errorf("key=key-a returned key_id %v", a[0]["key_id"])
	}
	if b := get("/api/logs?key=key-b"); len(b) != 1 {
		t.Errorf("key=key-b = %d rows, want 1", len(b))
	}
	// `none` isolates master-key/JWT traffic. It must not mean "everything".
	none := get("/api/logs?key=none")
	if len(none) != 1 {
		t.Fatalf("key=none = %d rows, want 1 (the row with an empty key_id)", len(none))
	}
	if none[0]["id"] != "k4" {
		t.Errorf("key=none returned %v, want row k4", none[0]["id"])
	}
}

// TestKeysAPIScopesUsagePerKey: the Keys page counter must be per key, and a key
// that never served traffic must report an explicit zero rather than omitting the
// field — a missing counter is indistinguishable from a broken query in the UI.
func TestKeysAPIScopesUsagePerKey(t *testing.T) {
	s := newRESTTestServer(t)

	keys := []map[string]any{
		{"id": "used", "name": "used", "key": "sk-lintasan-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "allowed_models": []any{"m"}},
		{"id": "idle", "name": "idle", "key": "sk-lintasan-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	}
	s.setJSONSetting("api_keys", keys)
	if _, err := s.db.Conn().Exec(`
		INSERT INTO request_logs (id, connection_id, provider, model, status, input_tokens, output_tokens, created_at, key_id)
		VALUES
		 ('k1','c1','prov','m',200,10,5,datetime('now'),'used'),
		 ('k2','c1','prov','m',200,20,7,datetime('now'),'used'),
		 ('k3','c1','prov','m',429,0,0,datetime('now'),'used'),
		 ('orphan','c1','prov','m',200,99,99,datetime('now'),'')`); err != nil {
		t.Fatalf("seed logs: %v", err)
	}

	rec := httptest.NewRecorder()
	s.handleKeys(rec, httptest.NewRequest("GET", "/api/keys", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("got HTTP %d, want 200", rec.Code)
	}
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("got %d keys, want 2", len(resp.Data))
	}

	byID := map[string]map[string]any{}
	for _, k := range resp.Data {
		if _, leaked := k["key"]; leaked {
			t.Fatalf("key %v leaked the raw secret", k["id"])
		}
		u, ok := k["usage"].(map[string]any)
		if !ok {
			t.Fatalf("key %v has no usage block", k["id"])
		}
		byID[k["id"].(string)] = u
	}

	used := byID["used"]
	if used["requests"] != float64(3) || used["errors"] != float64(1) {
		t.Errorf("used usage = %v, want requests=3 errors=1", used)
	}
	if used["input_tokens"] != float64(30) || used["output_tokens"] != float64(12) {
		t.Errorf("used tokens = %v, want in=30 out=12", used)
	}
	if used["last_used"] == "" {
		t.Error("used key must report last_used")
	}
	idle := byID["idle"]
	if idle["requests"] != float64(0) {
		t.Errorf("idle requests = %v, want an explicit 0", idle["requests"])
	}
	if idle["last_used"] != "" {
		t.Errorf("idle last_used = %v, want empty", idle["last_used"])
	}
	// The ''-attributed row must not be folded into any key's counters.
	var total float64
	for _, u := range byID {
		total += u["requests"].(float64)
	}
	if total != 3 {
		t.Errorf("per-key request totals sum to %v, want 3 — unattributed rows must be excluded, not spread", total)
	}
}
