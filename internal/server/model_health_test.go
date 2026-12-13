package server

import (
	"fmt"
	"testing"
)

// ─────────────────────────────────────────────────────────────────────────────
// Task 3 — per-(connection, model) liveness.
//
// The defect these tests pin down: health used to be a property of the
// CONNECTION. One model returning 404 therefore either (a) kept winning because
// the connection was fine, or (b) took 27 healthy models off the air because the
// connection looked sick. Both are wrong; the unit of liveness is the model.
// ─────────────────────────────────────────────────────────────────────────────

// seedHealthLog inserts one request_logs row for (connID, modelID).
// created_at is left to the column default (datetime('now'), UTC) so ordering by
// created_at DESC, rowid DESC behaves exactly as it does in production.
func seedHealthLog(t *testing.T, s *Server, connID, modelID string, status, latencyMS int) {
	t.Helper()
	id := fmt.Sprintf("rl-%s-%s-%d-%d", connID, modelID, status, latencyMS)
	// id is the PK; the suffix above is not unique across repeated identical
	// inserts, so consult the row count to keep every call distinct.
	var n int
	if err := s.db.Conn().QueryRow(`SELECT COUNT(*) FROM request_logs WHERE id LIKE ?`, id+"%").Scan(&n); err != nil {
		t.Fatalf("count request_logs: %v", err)
	}
	if n > 0 {
		id = fmt.Sprintf("%s#%d", id, n)
	}
	if _, err := s.db.Conn().Exec(
		`INSERT INTO request_logs (id, connection_id, provider, model, status, latency_ms)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, connID, connID, modelID, status, latencyMS); err != nil {
		t.Fatalf("seed request_log for %s/%s: %v", connID, modelID, err)
	}
}

func TestModelHealth_DeadModelExcluded(t *testing.T) {
	s, _ := newTestServer(t, nil)
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	// 12 consecutive 500s for gpt-6.2-sol only.
	for i := 0; i < 12; i++ {
		seedHealthLog(t, s, "conn-baruna", "gpt-6.2-sol", 500, 120)
	}
	// glm-5.4 is fine.
	for i := 0; i < 4; i++ {
		seedHealthLog(t, s, "conn-baruna", "glm-5.4", 200, 300)
	}

	dead := s.proxy.modelHealth("conn-baruna", "gpt-6.2-sol")
	if dead.Alive {
		t.Fatalf("gpt-6.2-sol with 12/12 500s is Alive=true; want false (attempts=%d rate=%.2f)",
			dead.Attempts, dead.SuccessRate)
	}
	if dead.Attempts != 12 {
		t.Fatalf("attempts = %d, want 12 (window = %d)", dead.Attempts, modelHealthWindow)
	}
	if dead.SuccessRate != 0 {
		t.Fatalf("success rate = %v, want 0", dead.SuccessRate)
	}

	// The healthy model on the SAME connection is untouched. This is the whole
	// point: one dead model must not evacuate its neighbours.
	alive := s.proxy.modelHealth("conn-baruna", "glm-5.4")
	if !alive.Alive {
		t.Fatalf("glm-5.4 on the same connection is Alive=false; a dead sibling must not")
	}
	if alive.SuccessRate != 1.0 {
		t.Fatalf("glm-5.4 success rate = %v, want 1.0", alive.SuccessRate)
	}
}

func TestModelHealth_ColdModelIsAliveButUnproven(t *testing.T) {
	s, _ := newTestServer(t, nil)
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol")

	h := s.proxy.modelHealth("conn-baruna", "gpt-6.2-sol")

	if !h.Alive {
		t.Fatal("never-called model is Alive=false; a newly selected model must stay reachable")
	}
	if h.Attempts != 0 {
		t.Fatalf("attempts = %d, want 0 — Attempts=0 is how callers distinguish an assumption from a measurement", h.Attempts)
	}
	if h.SuccessRate != modelHealthColdRate {
		t.Fatalf("cold success rate = %v, want the neutral %v", h.SuccessRate, modelHealthColdRate)
	}
	if h.LatencyMS != 0 {
		t.Fatalf("cold latency = %v, want 0 (no measurement to report)", h.LatencyMS)
	}
	if h.LastErrorCode != "" {
		t.Fatalf("cold last_error_code = %q, want empty", h.LastErrorCode)
	}
}

func TestModelHealth_LastErrorModelMarksOnlyThatModel(t *testing.T) {
	s, _ := newTestServer(t, nil)
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4", "qwen-3.8-max")

	if _, err := s.db.Conn().Exec(
		`UPDATE connections SET last_error_code = 'model_not_found', last_error_model = 'glm-5.4',
		        last_error_at = datetime('now','localtime') WHERE id = 'conn-baruna'`); err != nil {
		t.Fatalf("seed last_error: %v", err)
	}

	dead := s.proxy.modelHealth("conn-baruna", "glm-5.4")
	if dead.Alive {
		t.Fatalf("glm-5.4 has last_error_code=model_not_found but Alive=true; a hard model-scoped "+
			"error must not need %d samples to be believed", modelHealthMinTries)
	}
	if dead.LastErrorCode != "model_not_found" {
		t.Fatalf("last_error_code = %q, want model_not_found", dead.LastErrorCode)
	}
	if dead.LastErrorAt.IsZero() {
		t.Fatal("last_error_at was not parsed; the UI needs it to say when the model broke")
	}

	for _, other := range []string{"gpt-6.2-sol", "qwen-3.8-max"} {
		h := s.proxy.modelHealth("conn-baruna", other)
		if !h.Alive {
			t.Fatalf("%s marked dead by an error attributed to glm-5.4", other)
		}
		if h.LastErrorCode != "" {
			t.Fatalf("%s picked up last_error_code %q belonging to another model", other, h.LastErrorCode)
		}
	}
}

// TestModelHealth_HardErrorClearedByFullRecovery guards the failure mode that
// makes a blackhole permanent: `connections.last_error_code` is only cleared by
// the OAuth/quota wiring, so an old `model_not_found` would otherwise keep a
// model dead forever regardless of it now serving 100% of requests.
func TestModelHealth_HardErrorClearedByFullRecovery(t *testing.T) {
	s, _ := newTestServer(t, nil)
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol")

	if _, err := s.db.Conn().Exec(
		`UPDATE connections SET last_error_code = 'model_not_found', last_error_model = 'gpt-6.2-sol'
		 WHERE id = 'conn-baruna'`); err != nil {
		t.Fatalf("seed last_error: %v", err)
	}
	if h := s.proxy.modelHealth("conn-baruna", "gpt-6.2-sol"); h.Alive {
		t.Fatal("precondition: model with a hard error and no samples should read as dead")
	}

	// Now it demonstrably serves: full sample, every attempt successful.
	for i := 0; i < modelHealthMinTries; i++ {
		seedHealthLog(t, s, "conn-baruna", "gpt-6.2-sol", 200, 250)
	}

	h := s.proxy.modelHealth("conn-baruna", "gpt-6.2-sol")
	if !h.Alive {
		t.Fatalf("model with a stale model_not_found but %d/%d successful attempts is Alive=false; "+
			"nothing in this read path could ever lift that blackhole", h.Attempts, h.Attempts)
	}
	if h.LastErrorCode != "model_not_found" {
		t.Fatalf("last_error_code = %q, want it still reported as history (Alive is the verdict, "+
			"the code is the evidence)", h.LastErrorCode)
	}
}

func TestModelHealth_P50Latency(t *testing.T) {
	s, _ := newTestServer(t, nil)
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol")

	// Five successes with latencies 100..500 plus one failure that "returned"
	// fast in 10ms. The failure must not drag p50 down: a 500 says nothing about
	// serving speed, and counting it makes a broken model look quickest.
	for _, lat := range []int{100, 200, 300, 400, 500} {
		seedHealthLog(t, s, "conn-baruna", "gpt-6.2-sol", 200, lat)
	}
	seedHealthLog(t, s, "conn-baruna", "gpt-6.2-sol", 500, 10)

	h := s.proxy.modelHealth("conn-baruna", "gpt-6.2-sol")
	if h.Attempts != 6 {
		t.Fatalf("attempts = %d, want 6", h.Attempts)
	}
	if h.LatencyMS != 300 {
		t.Fatalf("p50 latency = %v, want 300 (median of the 5 successful attempts; "+
			"the 10ms failure must be excluded and the mean 300 is a coincidence)", h.LatencyMS)
	}
}

func TestModelHealth_WindowIsBoundedAndNewestFirst(t *testing.T) {
	s, _ := newTestServer(t, nil)
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol")

	// Old failures beyond the window must not count once newer successes exist:
	// this is what lets a recovered model come back without waiting for the old
	// rows to age out of the table.
	for i := 0; i < modelHealthWindow; i++ {
		seedHealthLog(t, s, "conn-baruna", "gpt-6.2-sol", 500, 100)
	}
	for i := 0; i < modelHealthWindow; i++ {
		seedHealthLog(t, s, "conn-baruna", "gpt-6.2-sol", 200, 200)
	}

	h := s.proxy.modelHealth("conn-baruna", "gpt-6.2-sol")
	if h.Attempts != modelHealthWindow {
		t.Fatalf("attempts = %d, want exactly the window %d", h.Attempts, modelHealthWindow)
	}
	if h.SuccessRate != 1.0 {
		t.Fatalf("success rate = %v, want 1.0 — the window must be the NEWEST %d rows only",
			h.SuccessRate, modelHealthWindow)
	}
	if !h.Alive {
		t.Fatal("recovered model is Alive=false; stale rows outside the window are still being counted")
	}
}

// TestModelHealth_Table drives the thresholds as a table so the boundary
// conditions are explicit rather than implied by whichever fixture happens to
// exist. Every row asserts the Alive verdict AND the sample size, because a
// verdict reached with too few samples is an accident, not a decision.
func TestModelHealth_Table(t *testing.T) {
	tests := []struct {
		name      string
		ok, fail  int // counts of 200 / 500 rows
		wantAlive bool
		wantRate  float64
		wantWhy   string
	}{
		{
			name: "two failures is below min tries", ok: 0, fail: 2,
			wantAlive: true, wantRate: 0,
			wantWhy: "2 < modelHealthMinTries: not enough data to declare death",
		},
		{
			name: "exactly min tries all failing", ok: 0, fail: modelHealthMinTries,
			wantAlive: false, wantRate: 0,
			wantWhy: "dead threshold reached on the exact sample boundary",
		},
		{
			name: "one success in five is exactly the 20 percent boundary", ok: 1, fail: 4,
			wantAlive: true, wantRate: 0.2,
			wantWhy: "rate 0.2 is not < 0.2 — the dead threshold is exclusive, so the boundary stays alive",
		},
		{
			name: "one success in ten is under 20 percent", ok: 1, fail: 9,
			wantAlive: false, wantRate: 0.1,
			wantWhy: "rate 0.1 < 0.2 with 10 samples: dead",
		},
		{
			name: "two successes in five is 40 percent", ok: 2, fail: 3,
			wantAlive: true, wantRate: 0.4,
			wantWhy: "partially degraded models are demoted by score, not excluded here",
		},
		{
			name: "healthy", ok: 20, fail: 0,
			wantAlive: true, wantRate: 1,
			wantWhy: "clean window",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t, nil)
			seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol")
			for i := 0; i < tc.ok; i++ {
				seedHealthLog(t, s, "conn-baruna", "gpt-6.2-sol", 200, 200)
			}
			for i := 0; i < tc.fail; i++ {
				seedHealthLog(t, s, "conn-baruna", "gpt-6.2-sol", 500, 200)
			}

			h := s.proxy.modelHealth("conn-baruna", "gpt-6.2-sol")

			if h.Attempts != tc.ok+tc.fail {
				t.Fatalf("attempts = %d, want %d", h.Attempts, tc.ok+tc.fail)
			}
			if h.SuccessRate != tc.wantRate {
				t.Fatalf("success rate = %v, want %v", h.SuccessRate, tc.wantRate)
			}
			if h.Alive != tc.wantAlive {
				t.Fatalf("alive = %v, want %v (%s)", h.Alive, tc.wantAlive, tc.wantWhy)
			}
		})
	}
}

func TestModelHealthP50(t *testing.T) {
	tests := []struct {
		name string
		in   []float64
		want float64
	}{
		{"empty", nil, 0},
		{"single", []float64{42}, 42},
		{"even count takes lower of the pair", []float64{100, 200, 300, 400}, 200},
		{"odd count", []float64{100, 200, 300, 400, 500}, 300},
		{"two samples", []float64{10, 20}, 10},
		{"three samples", []float64{10, 20, 30}, 20},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelHealthP50(tc.in); got != tc.want {
				t.Fatalf("modelHealthP50(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestModelHealth_NilAndEmptyInputsAreNeutralNotDead(t *testing.T) {
	s, _ := newTestServer(t, nil)
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol")

	// A malformed candidate must stay selectable: the router is allowed to try
	// it and surface a real upstream error, but it must not be filtered out on
	// the strength of an identifier that failed to resolve.
	for _, tc := range []struct{ conn, model string }{
		{"", "gpt-6.2-sol"},
		{"conn-baruna", ""},
		{"   ", "   "},
	} {
		h := s.proxy.modelHealth(tc.conn, tc.model)
		if !h.Alive {
			t.Fatalf("modelHealth(%q,%q).Alive = false, want true (neutral)", tc.conn, tc.model)
		}
		if h.Attempts != 0 {
			t.Fatalf("modelHealth(%q,%q).Attempts = %d, want 0", tc.conn, tc.model, h.Attempts)
		}
	}
}
