package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sanhaji182/lintasan-go/internal/combo"
	"github.com/sanhaji182/lintasan-go/internal/config"
)

// ─────────────────────────────────────────────────────────────────────────────
// Locked decision #1, server side — the wiring, not the accessor.
//
// The defect this file pins: connection_model_prefs.quality_override existed, the
// store could read it, the API displayed it — and NOTHING passed it to the
// ranker. modelQualityOverride had zero callers, so buildAutoCandidates built
// every candidate with the name heuristic and the operator's hand-tuned value was
// inert.
//
// A test that only proves "the store can read a row" would have passed against
// the broken code. These tests therefore drive buildAutoCandidates (and the live
// buildAutoProviders path) end to end through the real DB, and assert on the
// RANKING that comes out — the only observable that changes when the override is
// actually consumed.
// ─────────────────────────────────────────────────────────────────────────────

// setPrefRow writes a full preference row, including quality_override.
//
// Written with raw SQL rather than UpsertModelPref so the test controls the
// column's NULL value explicitly: UpsertModelPref takes a *float64 too, but going
// through the store's own writer here would hide a bug in that writer behind the
// store's own tests. nil → SQL NULL, non-nil → the value (0.0 included).
func setPrefRow(t *testing.T, s *Server, connID, modelID string, enabled bool, boost float64, override *float64) {
	t.Helper()
	var ov any
	if override != nil {
		ov = *override
	}
	en := 0
	if enabled {
		en = 1
	}
	if _, err := s.db.Conn().Exec(
		`INSERT INTO connection_model_prefs (connection_id, model_id, enabled, rank_boost, quality_override, note)
		 VALUES (?, ?, ?, ?, ?, '')
		 ON CONFLICT(connection_id, model_id) DO UPDATE SET
		   enabled = excluded.enabled,
		   rank_boost = excluded.rank_boost,
		   quality_override = excluded.quality_override`,
		connID, modelID, en, boost, ov); err != nil {
		t.Fatalf("set pref row %s/%s: %v", connID, modelID, err)
	}
}

// candidatesFor returns the built candidates for a connection, keyed by model.
func candidatesFor(t *testing.T, s *Server, connID string) (map[string]autoCandidate, []string) {
	t.Helper()
	built := s.proxy.buildAutoCandidates()
	byModel := map[string]autoCandidate{}
	order := make([]string, 0, len(built))
	for _, ac := range built {
		if ac.conn.ID != connID {
			continue
		}
		byModel[ac.model] = ac
		order = append(order, ac.model)
	}
	return byModel, order
}

// ─── 1. The override actually reaches the candidate ─────────────────────────

// TestAutoCandidates_CarriesQualityOverrideFromDB is the direct wiring assertion:
// a stored override must appear on the candidate and on the ranker's input, and
// a NULL column must stay nil.
//
// The nil/0 distinction is asserted here too, because it is the whole reason the
// field is a pointer: 0.0 stored means "score 0", NULL means "no override".
func TestAutoCandidates_CarriesQualityOverrideFromDB(t *testing.T) {
	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4", "qwen-3.8-27b")

	// sol: override 0.93. glm: override 0.0 (a real score). qwen: no row at all.
	setPrefRow(t, s, "conn-baruna", "gpt-6.2-sol", true, 0, f64srv(0.93))
	setPrefRow(t, s, "conn-baruna", "glm-5.4", true, 0, f64srv(0.0))

	byModel, _ := candidatesFor(t, s, "conn-baruna")

	sol, ok := byModel["gpt-6.2-sol"]
	if !ok {
		t.Fatalf("gpt-6.2-sol missing from candidates")
	}
	if sol.quality == nil {
		t.Fatal("candidate for gpt-6.2-sol has quality == nil despite a stored override of 0.93 — " +
			"the value is not reaching the ranker, which is the exact gap this task closes")
	}
	if *sol.quality != 0.93 {
		t.Fatalf("candidate override = %v, want 0.93", *sol.quality)
	}

	glm, ok := byModel["glm-5.4"]
	if !ok {
		t.Fatalf("glm-5.4 missing from candidates")
	}
	if glm.quality == nil {
		t.Fatal("candidate for glm-5.4 has quality == nil despite a stored override of 0.0 — " +
			"an explicit 0 must not be collapsed into 'unset'")
	}
	if *glm.quality != 0.0 {
		t.Fatalf("candidate override = %v, want 0.0", *glm.quality)
	}

	// qwen has a pref row too in the second half of the test; but the point here
	// is a model with NO row must stay nil.
	setPrefRow(t, s, "conn-baruna", "qwen-3.8-27b", true, 0, nil)
	byModel, _ = candidatesFor(t, s, "conn-baruna")
	qwen := byModel["qwen-3.8-27b"]
	if qwen.quality != nil {
		t.Fatalf("candidate override = %v for a NULL column, want nil (unset must not read as 0)",
			*qwen.quality)
	}

	// And the ranker's input type must receive it, not just the server struct.
	ranks := toRankCandidates([]autoCandidate{sol, glm, qwen})
	for _, rc := range ranks {
		switch rc.ModelID {
		case "gpt-6.2-sol":
			if rc.QualityOverride == nil || *rc.QualityOverride != 0.93 {
				t.Fatalf("combo.ModelCandidate override for gpt-6.2-sol = %v, want 0.93", rc.QualityOverride)
			}
		case "glm-5.4":
			if rc.QualityOverride == nil || *rc.QualityOverride != 0.0 {
				t.Fatalf("combo.ModelCandidate override for glm-5.4 = %v, want 0.0", rc.QualityOverride)
			}
		case "qwen-3.8-27b":
			if rc.QualityOverride != nil {
				t.Fatalf("combo.ModelCandidate override for qwen-3.8-27b = %v, want nil", *rc.QualityOverride)
			}
		}
	}
}

// f64srv is the local pointer helper (the combo-package one is not importable
// into this package's test binary).
func f64srv(v float64) *float64 { return &v }

// ─── 2. The override changes the routing ORDER, end to end ──────────────────

// TestAutoCandidates_QualityOverrideChangesRoutingOrder is the behavioural test.
//
// Without the override, "qwen-3.8-27b" (0.442 by name) loses to "gpt-6.2-sol"
// (0.886). With an operator override of 0.99 on qwen and NOTHING else changed,
// qwen must lead the ranked candidates — the exact order the retry loop walks.
//
// Written as red-green over the same seed data: the same server, the same models,
// the same health. Only the value of the preference row differs.
//
// NOTE ON SETUP: the first preference row on a connection switches
// selectedModelsFor from "everything active" to "only rows with enabled = 1", so
// both models need a row here. That is the selection feature working as designed,
// not something this test should fight — the assertion is on ORDER, and it counts
// the candidates to prove nothing was silently narrowed away.
func TestAutoCandidates_QualityOverrideChangesRoutingOrder(t *testing.T) {
	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol", "qwen-3.8-27b")

	// Baseline: the name heuristic leads with the sol model, and both models are
	// present (no pref rows yet, so the full active set is eligible).
	_, order := candidatesFor(t, s, "conn-baruna")
	if len(order) != 2 {
		t.Fatalf("got %d candidates %v, want 2", len(order), order)
	}
	if order[0] != "gpt-6.2-sol" {
		t.Fatalf("baseline order = %v, want gpt-6.2-sol first (name heuristic); "+
			"if this changed the override assertion below proves nothing", order)
	}

	// Both models explicitly enabled; the operator says qwen is the better one.
	setPrefRow(t, s, "conn-baruna", "gpt-6.2-sol", true, 0, nil)
	setPrefRow(t, s, "conn-baruna", "qwen-3.8-27b", true, 0, f64srv(0.99))

	_, order = candidatesFor(t, s, "conn-baruna")
	if len(order) != 2 {
		t.Fatalf("got %d candidates %v after enabling both, want 2", len(order), order)
	}
	if order[0] != "qwen-3.8-27b" {
		t.Fatalf("order = %v, want qwen-3.8-27b first after a 0.99 override — the stored value is "+
			"not reaching the ranker", order)
	}
}

// ─── 3. An override of 0.0 must bury a model, not be ignored ────────────────

// TestAutoCandidates_QualityOverrideZeroDemotes is the server-side twin of
// TestRankModels_QualityOverrideZeroIsHonoured: the pointer must survive the DB
// round-trip, so a 0.0 written by an operator still means "score zero" after
// coming back out of SQLite as a REAL.
//
// Both models get a pref row so the selection JOIN keeps both eligible (see the
// note on the ordering test above) — the sol row's override is NULL, so it still
// ranks by its 0.886 name score.
func TestAutoCandidates_QualityOverrideZeroDemotes(t *testing.T) {
	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol", "qwen-3.8-27b")

	// Baseline says sol leads.
	_, order := candidatesFor(t, s, "conn-baruna")
	if order[0] != "gpt-6.2-sol" {
		t.Fatalf("baseline order = %v, want gpt-6.2-sol first", order)
	}

	// Bury it explicitly. qwen is enabled with no override.
	setPrefRow(t, s, "conn-baruna", "gpt-6.2-sol", true, 0, f64srv(0.0))
	setPrefRow(t, s, "conn-baruna", "qwen-3.8-27b", true, 0, nil)

	byModel, order := candidatesFor(t, s, "conn-baruna")
	if len(order) != 2 {
		t.Fatalf("got %d candidates %v, want 2", len(order), order)
	}
	if order[0] != "qwen-3.8-27b" {
		t.Fatalf("order = %v, want qwen-3.8-27b first — an override of 0.0 must demote the sol "+
			"model, not be read as 'unset' and fall back to its 0.886 name score", order)
	}
	if sol := byModel["gpt-6.2-sol"]; sol.quality == nil || *sol.quality != 0.0 {
		t.Fatalf("gpt-6.2-sol candidate override = %v, want 0.0", sol.quality)
	}
}

// ─── 4. rank_boost and quality_override are read from ONE row, both applied ──

// TestAutoCandidates_BoostAndOverrideBothApply proves the single-query loader
// (modelRankTuning) returns BOTH knobs. A refactor that returned only one would
// silently drop the other, and the two features would stop composing.
func TestAutoCandidates_BoostAndOverrideBothApply(t *testing.T) {
	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol", "qwen-3.8-27b")

	setPrefRow(t, s, "conn-baruna", "qwen-3.8-27b", true, 0.25, f64srv(0.44))

	byModel, _ := candidatesFor(t, s, "conn-baruna")
	qwen := byModel["qwen-3.8-27b"]
	if qwen.boost != 0.25 {
		t.Fatalf("boost = %v, want 0.25 — the shared loader must not drop rank_boost", qwen.boost)
	}
	if qwen.quality == nil || *qwen.quality != 0.44 {
		t.Fatalf("override = %v, want 0.44 — the shared loader must not drop quality_override", qwen.quality)
	}
}

// ─── 5. The API must not disagree with the router ───────────────────────────

// TestModelPrefsAPI_ScoresWithOverrideAndReportsSource closes the second half of
// locked decision #1: the SURFACE must show the same score the router uses, and
// must say where that score came from.
//
// Before this change the panel computed ExplainRank without the override, so an
// operator who set 0.99 saw a score computed as if they had not — the panel
// explained a decision the router was not making.
func TestModelPrefsAPI_ScoresWithOverrideAndReportsSource(t *testing.T) {
	s := newModelPrefsHandlerServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol", "qwen-3.8-27b")

	// Override qwen downwards so the panel's ordering must be driven by the value
	// rather than the name, and give sol no override.
	setPrefRow(t, s, "conn-baruna", "qwen-3.8-27b", true, 0, f64srv(0.99))

	code, body := prefsRequest(t, s, http.MethodGet, "/api/connections/conn-baruna/model-prefs", "")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, body %s", code, body)
	}
	var resp modelPrefsResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}

	qwen, ok := viewFor(resp, "qwen-3.8-27b")
	if !ok {
		t.Fatal("qwen-3.8-27b missing from the panel")
	}
	if qwen.SmartnessSource != combo.SmartnessSourceOverride {
		t.Fatalf("qwen smartness_source = %q, want %q — a hand-set score must be labelled as one",
			qwen.SmartnessSource, combo.SmartnessSourceOverride)
	}
	if qwen.QualityOverride == nil || *qwen.QualityOverride != 0.99 {
		t.Fatalf("qwen quality_override = %v, want 0.99", qwen.QualityOverride)
	}

	// The score must be computed WITH the override. Name-only, qwen scores 0.442
	// against sol's 0.886, so a score that still puts sol ahead proves the panel
	// ignored the override.
	sol, _ := viewFor(resp, "gpt-6.2-sol")
	if sol.SmartnessSource != combo.SmartnessSourceName {
		t.Fatalf("sol smartness_source = %q, want %q (no override set)",
			sol.SmartnessSource, combo.SmartnessSourceName)
	}
	if qwen.Score <= sol.Score {
		t.Fatalf("panel scores qwen=%.4f sol=%.4f — qwen's 0.99 override must put it ahead of a "+
			"model with no override; the panel is still ranking by name", qwen.Score, sol.Score)
	}
	if resp.Models[0].ModelID != "qwen-3.8-27b" {
		t.Fatalf("panel top model = %q, want qwen-3.8-27b (the overridden one)",
			resp.Models[0].ModelID)
	}
}

// TestModelPrefsAPI_NoOverrideReportsNameSource is the negative half: with no
// override stored, the panel must say "name" and must NOT claim an override.
func TestModelPrefsAPI_NoOverrideReportsNameSource(t *testing.T) {
	s := newModelPrefsHandlerServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol")

	code, body := prefsRequest(t, s, http.MethodGet, "/api/connections/conn-baruna/model-prefs", "")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, body %s", code, body)
	}
	var resp modelPrefsResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	sol, ok := viewFor(resp, "gpt-6.2-sol")
	if !ok {
		t.Fatal("gpt-6.2-sol missing from the panel")
	}
	if sol.SmartnessSource != combo.SmartnessSourceName {
		t.Fatalf("smartness_source = %q, want %q", sol.SmartnessSource, combo.SmartnessSourceName)
	}
	if sol.QualityOverride != nil {
		t.Fatalf("quality_override = %v for a connection with no prefs, want nil", *sol.QualityOverride)
	}
}
