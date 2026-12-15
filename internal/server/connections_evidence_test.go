package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// GET /api/connections must surface the rotation evidence.
//
// The operator's model of this feature is "I can see which account expires when and
// which ones are refusing for credits, and I decide what to do". That requires the
// data to reach the API the dashboard reads. It must be informational: these fields
// never disable or reorder anything by themselves.

func getConnectionsJSON(t *testing.T, p *ProxyHandler, srv *Server) []map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/connections", nil)
	rr := httptest.NewRecorder()
	srv.handleGetConnections(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/connections = %d: %s", rr.Code, rr.Body.String())
	}
	var payload struct {
		Connections []map[string]any `json:"connections"`
		Data        []map[string]any `json:"data"`
	}
	var raw any
	body := rr.Body.Bytes()
	if err := json.Unmarshal(body, &payload); err != nil {
		// Shape may be a bare array; fall back.
		var arr []map[string]any
		if err2 := json.Unmarshal(body, &arr); err2 != nil {
			t.Fatalf("unparseable response: %v (%s)", err, string(body[:min(200, len(body))]))
		}
		return arr
	}
	_ = raw
	if payload.Connections != nil {
		return payload.Connections
	}
	return payload.Data
}

// TestConnectionsAPISurfacesSubscriptionExpiry proves the period end the balance
// fetch persists is visible through the dashboard API — the router and the UI must
// read the same fact.
func TestConnectionsAPISurfacesSubscriptionExpiry(t *testing.T) {
	p := buildHandler(t, false)
	srv := &Server{db: p.db}

	if _, err := p.db.Conn().Exec(`
		INSERT INTO connections (id, name, base_url, api_key, format, is_active, priority, subscription_ends_at, credit_limit_hits)
		VALUES ('conn-x', 'expiring-account', 'https://example.test', 'k', 'commandcode', 1, 3, '2026-12-17T00:00:00Z', 4)`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	conns := getConnectionsJSON(t, p, srv)
	if len(conns) == 0 {
		t.Fatal("no connections returned")
	}
	var found map[string]any
	for _, c := range conns {
		if c["id"] == "conn-x" {
			found = c
			break
		}
	}
	if found == nil {
		t.Fatal("connection conn-x missing from response")
	}

	if got, _ := found["subscription_ends_at"].(string); got != "2026-12-17T00:00:00Z" {
		t.Errorf("subscription_ends_at = %q, want the persisted period end", got)
	}
	// credit_limit_hits is the count of "no allowance left" refusals: the number
	// that tells an operator an account is drying up.
	if got, ok := found["credit_limit_hits"].(float64); !ok || int(got) != 4 {
		t.Errorf("credit_limit_hits = %v, want 4", found["credit_limit_hits"])
	}
}

// TestConnectionsAPIDoesNotDisableSpentAccount is the safety assertion: an account
// that has refused for credits must still report is_active=1, so the proxy keeps it
// in rotation and a human decides whether to disable it.
func TestConnectionsAPIDoesNotDisableSpentAccount(t *testing.T) {
	p := buildHandler(t, false)
	srv := &Server{db: p.db}

	if _, err := p.db.Conn().Exec(`
		INSERT INTO connections (id, name, base_url, api_key, format, is_active, priority, credit_limit_hits)
		VALUES ('conn-spent', 'spent', 'https://example.test', 'k', 'commandcode', 1, 3, 99)`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	conns := getConnectionsJSON(t, p, srv)
	for _, c := range conns {
		if c["id"] != "conn-spent" {
			continue
		}
		if got, _ := c["is_active"].(float64); int(got) != 1 {
			t.Errorf("is_active = %v after 99 credit refusals; an account must not be auto-disabled", c["is_active"])
		}
		return
	}
	t.Fatal("conn-spent missing from response")
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
