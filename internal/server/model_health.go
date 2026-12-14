package server

import (
	"sort"
	"strings"
	"time"
)

// ModelHealth is per-(connection, model) liveness evidence.
//
// WHY PER MODEL, NOT PER CONNECTION: a connection is not healthy or unhealthy —
// a MODEL on it is. Baruna advertises 28 models; one of them being renamed or
// retired upstream must not take the other 27 out of rotation, and a model being
// "the pro one" must not keep it winning after it started returning 404. The
// connection-level signal (circuit breaker, quality EWMA) answers "is this
// provider reachable"; this answers "is this particular model serving".
//
// EVIDENCE SOURCES, in the order they are trusted:
//  1. request_logs — the last modelHealthWindow attempts for this exact
//     (connection, model) pair. This is observed behaviour, not a guess.
//  2. connections.last_error_model / last_error_code — the single most recent
//     hard failure, already written per-model by the OAuth/quota wiring. This
//     is the only evidence available for a model that has never been called.
//
// COLD START (no requests yet): Alive=true, SuccessRate=0.8, Attempts=0. A model
// the user just selected has no history; treating "no data" as "dead" would make
// every newly enabled model unusable until someone else proved it works. The
// neutral 0.8 is deliberately *below* a proven-good model (so cold does not
// automatically win) and *above* a proven-bad one (so cold does not automatically
// lose). Attempts=0 is what tells a caller "this score is an assumption, not a
// measurement" — display it differently in the UI.
type ModelHealth struct {
	Attempts      int
	SuccessRate   float64 // 0..1
	LatencyMS     float64 // p50 of successful attempts in the window
	LastErrorCode string
	LastErrorAt   time.Time
	Alive         bool
}

const (
	modelHealthWindow   = 20  // ambil N request terakhir per model
	modelHealthMinTries = 3   // sample minimal sebelum berani menyatakan mati
	modelHealthDeadRate = 0.2 // success rate < 20% (dengan sample cukup) = mati

	// modelHealthColdRate is the assumed success rate for a model with no
	// history. See the COLD START note on ModelHealth: neutral, not optimistic.
	modelHealthColdRate = 0.8
)

// modelHealthHardErrors are error codes that mean "this model does not exist on
// this connection", as opposed to "the request happened to fail". They justify
// marking a model dead without waiting for modelHealthMinTries samples, because
// retrying will never succeed — the upstream has told us the name is wrong.
//
// Codes are compared lower-cased and trimmed; the writers
// (antigravity_wiring.go, qoder_quota_handlers.go) store their own constants and
// upstream text can leak in, so exact-case matching would silently miss them.
var modelHealthHardErrors = map[string]bool{
	"model_not_found":   true,
	"404":               true,
	"invalid_model":     true,
	"unsupported_model": true,
}

// modelHealth reads the liveness evidence for one (connection, model) pair.
//
// Cost: two queries, sequential. It must stay this cheap because the auto-router
// calls it once per candidate; callers that rank hundreds of candidates are
// expected to cache the result (see the ModelHealth cache note in buildAutoCandidates).
//
// DEADLOCK NOTE: SQLite runs with MaxOpenConns(1). The request_logs *sql.Rows is
// fully drained and Closed before the connections QueryRow runs. Do not
// interleave the two — it hangs with no error, no timeout.
func (p *ProxyHandler) modelHealth(connID, modelID string) ModelHealth {
	h := ModelHealth{Alive: true, SuccessRate: modelHealthColdRate}
	if p == nil || p.db == nil || p.db.Conn() == nil {
		return h
	}
	connID = strings.TrimSpace(connID)
	modelID = strings.TrimSpace(modelID)
	// Empty identifiers would match unrelated rows (or none); returning the
	// neutral cold result keeps a malformed candidate selectable instead of
	// silently dead.
	if connID == "" || modelID == "" {
		return h
	}

	var (
		total  int
		ok     int
		okLat  []float64 // latencies of SUCCESSFUL attempts
		anyLat []float64 // latencies of all attempts that reported one
	)
	rows, err := p.db.Conn().Query(`
		SELECT COALESCE(status,0), COALESCE(latency_ms,0)
		FROM request_logs
		WHERE connection_id = ? AND model = ?
		ORDER BY created_at DESC, rowid DESC LIMIT ?`, connID, modelID, modelHealthWindow)
	if err == nil {
		for rows.Next() {
			var status, lat int
			if rows.Scan(&status, &lat) != nil {
				continue
			}
			total++
			if status >= 200 && status < 300 {
				ok++
				if lat > 0 {
					okLat = append(okLat, float64(lat))
				}
			}
			if lat > 0 {
				anyLat = append(anyLat, float64(lat))
			}
		}
		rows.Close() // WAJIB sebelum query berikutnya (MaxOpenConns(1))
	}

	if total > 0 {
		h.Attempts = total
		h.SuccessRate = float64(ok) / float64(total)
		// Prefer the latency of attempts that actually produced a response. A
		// rejected request is fast for reasons that have nothing to do with the
		// model's serving speed, and letting 4xx/5xx into the sample makes a
		// broken model look *quick* — exactly backwards for ranking.
		lat := okLat
		if len(lat) == 0 {
			lat = anyLat
		}
		if len(lat) > 0 {
			sort.Float64s(lat)
			h.LatencyMS = modelHealthP50(lat)
		}
	}

	// Only now the second query: the Rows above is closed.
	var errModel, errCode, errAt string
	if err := p.db.Conn().QueryRow(
		`SELECT COALESCE(last_error_model,''), COALESCE(last_error_code,''), COALESCE(last_error_at,'')
		 FROM connections WHERE id = ?`, connID).Scan(&errModel, &errCode, &errAt); err == nil {
		// last_error_model is the discriminator: a failure attributed to a
		// different model on the same connection says nothing about this one.
		if strings.TrimSpace(errModel) == modelID && strings.TrimSpace(errCode) != "" {
			h.LastErrorCode = errCode
			// last_error_at is written with datetime('now','localtime') while
			// request_logs.created_at is UTC. Parse for display only — never
			// compare the two without normalizing the zone first.
			if t, e := time.Parse("2006-01-02 15:04:05", strings.TrimSpace(errAt)); e == nil {
				h.LastErrorAt = t
			}
		}
	}

	// Death by observation: enough samples, and almost all of them failed.
	if h.Attempts >= modelHealthMinTries && h.SuccessRate < modelHealthDeadRate {
		h.Alive = false
	}

	// Death by hard, explicit error. The plan blackholes these unconditionally;
	// we require that the evidence is not contradicted, because a stale
	// last_error_code is never cleared by the request path (only the OAuth/quota
	// wiring clears it) and would blackhole a model that has since recovered —
	// permanently, since nothing else in this read path could lift it.
	//
	// The contradiction test is timestamp-free on purpose: last_error_at is
	// server-local, request_logs.created_at is UTC, so comparing them would be
	// wrong by the zone offset. A window that is 100% successful with a real
	// sample size is direct proof the model works right now, whatever the clocks
	// say. Anything less (partial recovery, thin sample) leaves the hard error
	// in force.
	if modelHealthHardErrors[normalizeHealthErrCode(h.LastErrorCode)] && !h.provenHealthy() {
		h.Alive = false
	}

	return h
}

// provenHealthy reports whether the observed window alone is strong enough to
// override a hard "model not found" record.
func (h ModelHealth) provenHealthy() bool {
	return h.Attempts >= modelHealthMinTries && h.SuccessRate >= 1.0
}

func normalizeHealthErrCode(code string) string {
	return strings.ToLower(strings.TrimSpace(code))
}

// modelHealthP50 returns the nearest-rank 50th percentile of a sorted-ascending
// latency sample. Nearest rank (not the averaged median) is what monitoring
// tools report as p50, and it is the only definition that stays a real observed
// value: for 4 samples [1000,2000,3000,4000] it returns 2000, not the mean 2500
// and not the interpolated 2500.
func modelHealthP50(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := (n+1)/2 - 1 // ceil(0.5*n) - 1, clamped below
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}
