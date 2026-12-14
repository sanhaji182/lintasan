package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/config"
)

// TestProxy_CancelledClientDoesNotFanOutAcrossConnections is the regression
// test for the v0.29.3-326-g79bfae2 production incident (2026-12-14, ~10:13 WIB).
//
// WHAT HAPPENED: Task 6 made every (connection, model) pair its own `auto`
// candidate — 2,424 of them across 34 active connections on the production
// catalogue. The attempt loop had no client-gone check, so a client that
// disconnected mid-request kept the loop walking the rest of the pool. Each
// remaining attempt failed instantly against the already-dead context and was
// still logged, producing 502 "context canceled" rows. Measured on production:
// 1,856 request_logs rows in ONE second (880 distinct models, 34 connections),
// against a whole-second maximum of 33 before the deploy. model_health reads
// the last 20 rows per (connection, model) and declares a model dead below a
// 0.2 success rate, so those bursts declared thousands of pairs dead —
// including models that had answered HTTP 200 moments earlier.
//
// WHY THE METRIC IS request_logs AND NOT UPSTREAM ATTEMPTS: once r.Context() is
// cancelled, the upstream HTTP call fails before it reaches the wire, so the
// mock upstream's hit counter stops growing no matter how long the loop runs.
// A hits-based assertion therefore PASSES against the bug (measured: 1 hit both
// with and without the guard). The row count is the quantity that actually
// exploded in production and the quantity model_health consumes, so that is
// what this test asserts.
//
// WHY ONE CONNECTION PER MODEL: the circuit breaker is per-connection
// (getBreaker(conn.ID)). With all models on a single connection, the breaker
// opens after a couple of failures and every later candidate is skipped by the
// `if !breaker.Allow()` branch — the loop stops by itself and hides a missing
// client-gone guard (measured: 3 hits for 120 candidates on one connection,
// with the guard removed). Production spread its candidates across 34
// connections, so no single breaker could stop the walk; this test mirrors that
// shape with 40 independent breakers.
//
// The guard is `if r.Context().Err() != nil { return }` at the top of the
// attempt loop in proxy.go. With it, a cancelled client writes at most the row
// for the attempt already in flight (~1-2). Without it, the loop writes one row
// per remaining candidate (~40). Deleting the guard makes this test fail.
func TestProxy_CancelledClientDoesNotFanOutAcrossConnections(t *testing.T) {
	cfg := &config.Config{MasterKey: "test-master-key-cancel-fanout-multi-1234567890"}
	s, ts := newTestServer(t, cfg)

	var hits int64
	var cancelReq context.CancelFunc
	var firedOnce int32
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		// The client leaves mid-flight: cancelled synchronously on the FIRST
		// upstream hit, so the cancellation is already visible to the loop when
		// it evaluates the next candidate. A delayed cancel is useless here —
		// local attempts complete in well under any sleep, so the loop would
		// finish before the client "leaves" and the test would measure nothing.
		if cancelReq != nil && atomic.CompareAndSwapInt32(&firedOnce, 0, 1) {
			cancelReq()
		}
		// Fail, so the loop keeps advancing to the next candidate — the exact
		// condition that produced the fan-out.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
	}))
	t.Cleanup(mockUpstream.Close)

	const nConns = 40
	for i := 0; i < nConns; i++ {
		connID := fmt.Sprintf("cancel-multi-conn-%03d", i)
		modelID := fmt.Sprintf("cancel-multi-model-%03d", i)
		if _, err := s.db.Conn().Exec(`
			INSERT INTO connections (id, name, base_url, api_key, format, chat_path, is_active, priority)
			VALUES (?, ?, ?, ?, ?, ?, 1, 10)`,
			connID, connID, mockUpstream.URL, "sk-mock-key", "openai", "/v1/chat/completions"); err != nil {
			t.Fatalf("seed connection %s: %v", connID, err)
		}
		if _, err := s.db.Conn().Exec(`
			INSERT INTO discovered_models (id, connection_id, model_id, model_name, is_active)
			VALUES (?, ?, ?, ?, 1)`,
			"dm-"+modelID, connID, modelID, modelID); err != nil {
			t.Fatalf("seed model %s: %v", modelID, err)
		}
	}

	cands, _, _, rerr := s.proxy.resolveRoute("auto")
	if rerr != nil {
		t.Fatalf("resolveRoute(auto): %v", rerr)
	}
	if len(cands) < nConns {
		t.Fatalf("expected at least %d auto candidates across %d connections, got %d", nConns, nConns, len(cands))
	}
	conns := map[string]struct{}{}
	for _, c := range cands {
		conns[c.ID] = struct{}{}
	}
	if len(conns) < nConns {
		t.Fatalf("expected %d distinct connections in the candidate pool, got %d", nConns, len(conns))
	}
	t.Logf("auto resolved to %d candidates across %d connections", len(cands), len(conns))

	before := countRequestLogs(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelReq = cancel

	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`
	req, _ := http.NewRequestWithContext(ctx, "POST", ts.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-master-key-cancel-fanout-multi-1234567890")

	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := ts.Client().Do(req)
		if err == nil && resp != nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatalf("proxy did not return after client cancellation (upstream hits so far: %d, rows so far: %d)",
			atomic.LoadInt64(&hits), countRequestLogs(t, s)-before)
	}

	// logRequest writes synchronously, but give any in-flight attempt a moment
	// to land its row so the count is not read mid-write.
	time.Sleep(150 * time.Millisecond)
	rows := countRequestLogs(t, s) - before
	t.Logf("ONE cancelled request: upstream hits=%d, request_logs rows=%d (candidates=%d, connections=%d)",
		atomic.LoadInt64(&hits), rows, len(cands), len(conns))

	// A couple of in-flight/settling rows are acceptable; one row per remaining
	// candidate is the production bug.
	if rows > int64(len(cands)/2) {
		t.Fatalf("cancelled client wrote %d request_logs rows across %d candidates (one per connection): the attempt loop must stop when the client is gone", rows, len(cands))
	}
	if rows > 4 {
		t.Fatalf("cancelled client should write only a few request_logs rows, got %d", rows)
	}
}

func countRequestLogs(t *testing.T, s *Server) int64 {
	t.Helper()
	var n int64
	if err := s.db.Conn().QueryRow(`SELECT COUNT(*) FROM request_logs`).Scan(&n); err != nil {
		t.Fatalf("count request_logs: %v", err)
	}
	return n
}
