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

// TestProxy_CancelledClientStopsBeforeNextCandidate is the regression test for
// the v0.29.3-326-g79bfae2 production incident.
//
// THE BUG: Task 6 made every (connection, model) pair its own `auto` candidate
// (2,424 of them in production). The attempt loop in proxy.go had no client-gone
// check, so a client that disconnected mid-request left the loop walking every
// remaining candidate. Each attempt failed instantly against the dead context
// and wrote a 502 "context canceled" row to request_logs — ONE cancelled client
// request produced 2,424 rows (69x the previous release's 35).
//
// WHY THAT MATTERS BEYOND WASTE: model_health reads the last 20 request_logs
// rows per (connection, model) and marks a model dead below a 0.2 success rate.
// Three such bursts declared 2,410 of 2,461 pairs dead, including a model that
// had answered 200 seconds earlier. The dashboard then ranked on poisoned data.
//
// WHAT THIS ASSERTS, AND WHY NOT UPSTREAM HITS: an earlier version of this test
// counted hits on the mock upstream. That measurement CANNOT see this bug. Once
// the request context is cancelled, the HTTP client refuses to dial at all, so
// the upstream sees the same 1 hit whether the loop stops or walks 2,424
// candidates. The quantity that actually exploded in production is the number of
// request_logs ROWS written per failed attempt, so that is what this test counts.
//
// Measured both ways on this test's setup (2 candidates, sequential):
//   - guard present: 1-2 log rows for the cancelled request
//   - guard removed: one 502 row per candidate, walking the whole list
//
// The guard is `if r.Context().Err() != nil { return }` at the top of the
// attempt loop. Cancellation is not an upstream failure, so it writes no row and
// touches no breaker.
func TestProxy_CancelledClientStopsBeforeNextCandidate(t *testing.T) {
	cfg := &config.Config{MasterKey: "test-master-key-cancel-next-cand-1234567890"}
	s, ts := newTestServer(t, cfg)
	makeKnownAdmin(t, s, "cancel-admin", "cancel-pass-123")

	// The upstream blocks on the FIRST request until it is released, so the
	// client cancellation definitely lands while an attempt is in flight. Without
	// this the whole walk finishes in microseconds and the cancel arrives too
	// late to be observed.
	var hits int64
	release := make(chan struct{})
	var cancelReq context.CancelFunc
	var firedOnce int32
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&hits, 1)
		if n == 1 && cancelReq != nil && atomic.CompareAndSwapInt32(&firedOnce, 0, 1) {
			// Client leaves while this attempt is still in flight.
			cancelReq()
			close(release)
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
	}))
	t.Cleanup(mockUpstream.Close)

	// One model per connection, N independent connections. The circuit breaker is
	// per-connection, so N connections means no single breaker can short-circuit
	// the walk and mask a missing client-gone guard. This is the production shape
	// (2,424 candidates spread over 34 active connections), just smaller.
	const nConns = 6
	connIDs := make([]string, 0, nConns)
	for i := 0; i < nConns; i++ {
		connID := fmt.Sprintf("cancel-next-conn-%02d", i)
		modelID := fmt.Sprintf("cancel-next-model-%02d", i)
		connIDs = append(connIDs, connID)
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
		t.Fatalf("expected at least %d auto candidates, got %d", nConns, len(cands))
	}

	// Baseline AFTER seeding: request_logs is empty in a fresh test DB, but read
	// it rather than assuming, so a future fixture change cannot silently make
	// this test assert nothing.
	before := countRequestLogRows(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelReq = cancel

	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`
	req, _ := http.NewRequestWithContext(ctx, "POST", ts.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-master-key-cancel-next-cand-1234567890")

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
		t.Fatalf("proxy did not return after client cancellation (rows so far: %d, candidates: %d)",
			countRequestLogRows(t, s)-before, len(cands))
	}

	// WAIT FOR THE SERVER-SIDE LOOP TO SETTLE, NOT JUST FOR THE CLIENT TO RETURN.
	//
	// This is the bug that made two earlier versions of this test worthless: the
	// handler runs in the server's goroutine, and the client's Do() returns the
	// moment the context is cancelled — long before the attempt loop has decided
	// what to do with its remaining candidates. Reading the row count at that
	// instant measured a race, not the loop's behaviour (observed 1, 3 and 40
	// rows for the same setup). Poll until the count stops changing instead.
	rows := waitForStableRequestLogRows(t, s, before)
	t.Logf("request_logs rows written for ONE cancelled request: %d (candidates=%d, connections=%d, upstream hits=%d)",
		rows, len(cands), nConns, atomic.LoadInt64(&hits))

	// One in-flight attempt legitimately logs its own outcome; walking the rest of
	// the pool is the bug. Allow a small constant, not a fraction of the list.
	if rows > 2 {
		t.Fatalf("a cancelled client wrote %d request_logs rows across %d candidates: the attempt loop must stop when the client is gone (each row feeds model_health, and a burst marks healthy models dead)",
			rows, len(cands))
	}
}

// waitForStableRequestLogRows polls request_logs until the count has stopped
// changing for a few consecutive samples, then returns the delta over `before`.
//
// The server-side attempt loop keeps running after the client's Do() returns, so
// a single read races it. Stability (not a fixed sleep) is the signal: the loop
// is done writing when the count plateaus.
func waitForStableRequestLogRows(t *testing.T, s *Server, before int) int {
	t.Helper()
	const (
		stableSamples = 4
		sampleEvery   = 100 * time.Millisecond
		maxWait       = 30 * time.Second
	)
	last := countRequestLogRows(t, s)
	stable := 0
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		time.Sleep(sampleEvery)
		cur := countRequestLogRows(t, s)
		if cur == last {
			stable++
			if stable >= stableSamples {
				return cur - before
			}
			continue
		}
		last, stable = cur, 0
	}
	t.Fatalf("request_logs count never stabilised within %s (last=%d, baseline=%d)", maxWait, last, before)
	return 0
}

// countRequestLogRows returns the number of request_logs rows visible to the test
// server. Used instead of counting upstream hits because a cancelled context
// stops the HTTP client from dialling at all — the log row is written either way,
// so only the row count can distinguish "stopped" from "walked the pool".
func countRequestLogRows(t *testing.T, s *Server) int {
	t.Helper()
	var n int
	if err := s.db.Conn().QueryRow(`SELECT COUNT(*) FROM request_logs`).Scan(&n); err != nil {
		t.Fatalf("count request_logs: %v", err)
	}
	return n
}
