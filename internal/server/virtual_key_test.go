package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVirtualKeyPolicy_AllowsModelAndExpiry(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

	p := &VirtualKeyPolicy{
		ID:            "vk-1",
		AllowedModels: []string{"gpt-4o-mini", "claude-sonnet-*"},
		RPMLimit:      20,
		ExpiresAt:     now.Add(1 * time.Hour).Format(time.RFC3339),
	}
	if !p.AllowsModel("gpt-4o-mini") {
		t.Fatal("expected exact model match to be allowed")
	}
	if !p.AllowsModel("claude-sonnet-4-5") {
		t.Fatal("expected wildcard prefix match to be allowed")
	}
	if p.AllowsModel("gpt-5") {
		t.Fatal("expected unlisted model gpt-5 to be denied")
	}
	if p.IsExpired(now) {
		t.Fatal("expected future expiry not to be expired")
	}

	expired := &VirtualKeyPolicy{ExpiresAt: now.Add(-1 * time.Minute).Format(time.RFC3339)}
	if !expired.IsExpired(now) {
		t.Fatal("expected past expiry to be expired")
	}
}

func TestEnsureTraceHeaders_MintsAndPropagates(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	reqID, tp := ensureTraceHeaders(rec, req)
	if !strings.HasPrefix(reqID, "req_") {
		t.Fatalf("unexpected minted request id: %q", reqID)
	}
	parts := strings.Split(tp, "-")
	if len(parts) != 4 || parts[0] != "00" || len(parts[1]) != 32 || len(parts[2]) != 16 || parts[3] != "01" {
		t.Fatalf("invalid W3C traceparent: %q", tp)
	}
	if rec.Header().Get("X-Request-ID") != reqID || rec.Header().Get("traceparent") != tp {
		t.Fatal("expected trace headers on response")
	}

	// Incoming headers are preserved verbatim.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/health", nil)
	req2.Header.Set("X-Request-ID", "client-req-42")
	req2.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	id2, tp2 := ensureTraceHeaders(rec2, req2)
	if id2 != "client-req-42" || tp2 != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" {
		t.Fatalf("did not preserve incoming trace headers: %q %q", id2, tp2)
	}
}
