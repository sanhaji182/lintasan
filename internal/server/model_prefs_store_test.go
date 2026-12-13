package server

import (
	"testing"

	"github.com/sanhaji182/lintasan-go/internal/config"
)

// Store tests for connection_model_prefs.
//
// These cover the three behaviours the plan calls out, plus the two invariants
// that would silently break routing if they regressed:
//   - "no rows" must mean EVERYTHING, not nothing (a bug here empties a
//     working provider and surfaces as an unexplained 502).
//   - an empty PUT must restore the provider, not empty it.
//
// A note on the DB: newTestServer opens ":memory:" with MaxOpenConns(1). That is
// the same configuration production runs by default, so a nested-query deadlock
// in the store shows up here as a test hang (the -timeout flag catches it)
// rather than as a hang in prod.

const prefTestMasterKey = "test-master-key-model-prefs-1234567890"

func newPrefsTestServer(t *testing.T) *Server {
	t.Helper()
	s, _ := newTestServer(t, &config.Config{MasterKey: prefTestMasterKey})
	return s
}

// seedPrefsConn inserts a connection plus its discovered models in one place so
// each test reads as setup-then-assert.
func seedPrefsConn(t *testing.T, s *Server, connID string, models ...string) {
	t.Helper()
	seedConn(t, s, connID, "https://"+connID+".test/v1", "/v1/chat/completions", 10)
	for _, m := range models {
		seedModel(t, s, connID, m)
	}
}

func modelIDsOf(ms []SelectedModel) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ModelID
	}
	return out
}

func wantModelIDs(t *testing.T, got []SelectedModel, want ...string) {
	t.Helper()
	ids := modelIDsOf(got)
	if len(ids) != len(want) {
		t.Fatalf("got %d models %v, want %d %v", len(ids), ids, len(want), want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("models = %v, want %v (ordered)", ids, want)
		}
	}
}

// ─── 1. Opt-in default: no preferences means every active model is eligible ───

func TestSelectedModelsFor_FallbackToActiveWhenNoPrefs(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna",
		"deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4")

	got := s.proxy.selectedModelsFor("conn-baruna")

	// ORDER BY model_id: d < g < g... actually deepseek < glm < gpt alphabetically.
	wantModelIDs(t, got, "deepseek-4.1-flash-1m", "glm-5.4", "gpt-6.2-sol")
	for _, m := range got {
		if m.Explicit {
			t.Fatalf("%s marked Explicit with zero preference rows; the feature must read as opt-in", m.ModelID)
		}
	}
}

// ─── 2. Explicit selection narrows the set ───────────────────────────────────

func TestSelectedModelsFor_HonoursExplicitPrefs(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna",
		"deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4")

	if _, err := s.proxy.ReplaceEnabledModelPrefs("conn-baruna", []string{"gpt-6.2-sol", "glm-5.4"}); err != nil {
		t.Fatalf("replace prefs: %v", err)
	}

	got := s.proxy.selectedModelsFor("conn-baruna")

	wantModelIDs(t, got, "glm-5.4", "gpt-6.2-sol")
	for _, m := range got {
		if !m.Explicit {
			t.Fatalf("%s not marked Explicit although prefs exist", m.ModelID)
		}
	}
}

// ─── 3. The whole point: the selection survives re-discovery ─────────────────

func TestSelectedModelsFor_PrefWinsEvenAfterRediscovery(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna", "deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4")

	if _, err := s.proxy.ReplaceEnabledModelPrefs("conn-baruna", []string{"gpt-6.2-sol"}); err != nil {
		t.Fatalf("replace prefs: %v", err)
	}

	// Simulate a sync: the discovery cache is wiped and repopulated verbatim the
	// way bulk_connections.go does it. The preference table is untouched by that
	// code path, which is the entire reason it exists.
	if _, err := s.db.Conn().Exec(`DELETE FROM discovered_models WHERE connection_id = ?`, "conn-baruna"); err != nil {
		t.Fatalf("wipe discovered_models: %v", err)
	}
	seedPrefsConnModelsOnly(t, s, "conn-baruna",
		"deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4")

	got := s.proxy.selectedModelsFor("conn-baruna")

	wantModelIDs(t, got, "gpt-6.2-sol")
}

// seedPrefsConnModelsOnly re-inserts discovered models for an existing
// connection (no second connections row).
func seedPrefsConnModelsOnly(t *testing.T, s *Server, connID string, models ...string) {
	t.Helper()
	for _, m := range models {
		seedModel(t, s, connID, m)
	}
}

// ─── 4. Empty selection restores the provider ────────────────────────────────

func TestReplaceEnabledModelPrefs_EmptyRestoresAllActiveModels(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna", "deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4")

	if _, err := s.proxy.ReplaceEnabledModelPrefs("conn-baruna", []string{"gpt-6.2-sol"}); err != nil {
		t.Fatalf("narrow prefs: %v", err)
	}
	if n, err := s.proxy.ReplaceEnabledModelPrefs("conn-baruna", nil); err != nil || n != 0 {
		t.Fatalf("clear prefs: n=%d err=%v", n, err)
	}

	// A cleared selection must NOT leave the provider with zero models.
	got := s.proxy.selectedModelsFor("conn-baruna")
	if len(got) != 3 {
		t.Fatalf("after clearing prefs got %d models %v, want all 3 — an emptied selection must restore the provider",
			len(got), modelIDsOf(got))
	}
	if s.proxy.hasModelPrefs("conn-baruna") {
		t.Fatal("preference rows still present after clearing; opt-in default not restored")
	}
}

// ─── 5. Toggling selection must not wipe hand-tuned tuning ───────────────────

func TestReplaceEnabledModelPrefs_PreservesRankBoostAndOverride(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	override := 0.93
	if err := s.proxy.UpsertModelPref(ModelPref{
		ConnectionID: "conn-baruna", ModelID: "gpt-6.2-sol", Enabled: true,
		RankBoost: 0.25, QualityOverride: &override, Note: "hand-picked",
	}); err != nil {
		t.Fatalf("seed pref: %v", err)
	}

	// User toggles something else on, then off — the classic way a naive
	// delete-and-reinsert store loses tuning.
	if _, err := s.proxy.ReplaceEnabledModelPrefs("conn-baruna", []string{"gpt-6.2-sol", "glm-5.4"}); err != nil {
		t.Fatalf("add model: %v", err)
	}
	if _, err := s.proxy.ReplaceEnabledModelPrefs("conn-baruna", []string{"gpt-6.2-sol"}); err != nil {
		t.Fatalf("remove model: %v", err)
	}

	pref, ok := s.proxy.modelPrefRow("conn-baruna", "gpt-6.2-sol")
	if !ok {
		t.Fatal("pref row for gpt-6.2-sol vanished")
	}
	if pref.RankBoost != 0.25 {
		t.Fatalf("rank_boost = %v, want 0.25 preserved across toggles", pref.RankBoost)
	}
	if pref.QualityOverride == nil || *pref.QualityOverride != 0.93 {
		t.Fatalf("quality_override = %v, want 0.93 preserved", pref.QualityOverride)
	}
	if pref.Note != "hand-picked" {
		t.Fatalf("note = %q, want %q preserved", pref.Note, "hand-picked")
	}
}

// ─── 6. Disabled rows are excluded even though the row still exists ──────────

func TestSelectedModelsFor_DisabledPrefRowExcluded(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	if err := s.proxy.UpsertModelPref(ModelPref{
		ConnectionID: "conn-baruna", ModelID: "glm-5.4", Enabled: false,
	}); err != nil {
		t.Fatalf("seed disabled pref: %v", err)
	}
	if err := s.proxy.UpsertModelPref(ModelPref{
		ConnectionID: "conn-baruna", ModelID: "gpt-6.2-sol", Enabled: true,
	}); err != nil {
		t.Fatalf("seed enabled pref: %v", err)
	}

	got := s.proxy.selectedModelsFor("conn-baruna")
	wantModelIDs(t, got, "gpt-6.2-sol")
}

// ─── 7. is_active still gates, prefs can never widen the set ────────────────

func TestSelectedModelsFor_InactiveDiscoveredModelStaysExcluded(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	// An explicit "yes" for a model the discovery layer marked inactive must not
	// resurrect it: prefs narrow, they never loosen.
	if err := s.proxy.UpsertModelPref(ModelPref{
		ConnectionID: "conn-baruna", ModelID: "glm-5.4", Enabled: true,
	}); err != nil {
		t.Fatalf("seed pref: %v", err)
	}
	if err := s.proxy.UpsertModelPref(ModelPref{
		ConnectionID: "conn-baruna", ModelID: "gpt-6.2-sol", Enabled: true,
	}); err != nil {
		t.Fatalf("seed pref: %v", err)
	}
	if _, err := s.db.Conn().Exec(
		`UPDATE discovered_models SET is_active = 0 WHERE connection_id = ? AND model_id = ?`,
		"conn-baruna", "glm-5.4"); err != nil {
		t.Fatalf("deactivate model: %v", err)
	}

	got := s.proxy.selectedModelsFor("conn-baruna")
	wantModelIDs(t, got, "gpt-6.2-sol")
}

// ─── 8. Ranking inputs are carried through, zero stays "unknown" ────────────

func TestSelectedModelsFor_CarriesContextAndPrice(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol")

	if _, err := s.db.Conn().Exec(
		`UPDATE discovered_models SET max_input_tokens = 180000, price_factor = 0.5
		 WHERE connection_id = ? AND model_id = ?`, "conn-baruna", "gpt-6.2-sol"); err != nil {
		t.Fatalf("set model metadata: %v", err)
	}

	got := s.proxy.selectedModelsFor("conn-baruna")
	if len(got) != 1 {
		t.Fatalf("got %d models, want 1", len(got))
	}
	if got[0].ContextWindow != 180000 {
		t.Fatalf("ContextWindow = %d, want 180000", got[0].ContextWindow)
	}
	if got[0].PriceFactor != 0.5 {
		t.Fatalf("PriceFactor = %v, want 0.5", got[0].PriceFactor)
	}
}

// ─── 9. Drift: renamed upstream model is reported, not silently dropped ─────

func TestModelPrefsDriftFor_ReportsMissingAndNew(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	if _, err := s.proxy.ReplaceEnabledModelPrefs("conn-baruna", []string{"gpt-6.2-sol", "glm-5.4"}); err != nil {
		t.Fatalf("select prefs: %v", err)
	}

	// Upstream renames glm-5.4 → glm-5.5 and drops gpt-6.2-sol entirely.
	if _, err := s.db.Conn().Exec(`DELETE FROM discovered_models WHERE connection_id = ?`, "conn-baruna"); err != nil {
		t.Fatalf("wipe: %v", err)
	}
	seedPrefsConnModelsOnly(t, s, "conn-baruna", "glm-5.5", "qwen-3.8-27b")

	drift := s.proxy.ModelPrefsDriftFor("conn-baruna")

	if len(drift.Missing) != 2 || drift.Missing[0] != "glm-5.4" || drift.Missing[1] != "gpt-6.2-sol" {
		t.Fatalf("Missing = %v, want [glm-5.4 gpt-6.2-sol] (sorted)", drift.Missing)
	}
	if len(drift.New) != 2 || drift.New[0] != "glm-5.5" || drift.New[1] != "qwen-3.8-27b" {
		t.Fatalf("New = %v, want [glm-5.5 qwen-3.8-27b] (both are new, sorted)", drift.New)
	}
}

// ─── 10. No prefs = no drift noise ──────────────────────────────────────────

func TestModelPrefsDriftFor_EmptyWhenNoPrefs(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	drift := s.proxy.ModelPrefsDriftFor("conn-baruna")
	if len(drift.Missing) != 0 || len(drift.New) != 0 {
		t.Fatalf("drift on unconfigured connection = %+v, want empty", drift)
	}
}

// ─── 11. Drift sorts deterministically (map iteration must not leak out) ────

func TestModelPrefsDriftFor_DeterministicOrder(t *testing.T) {
	s := newPrefsTestServer(t)
	seedPrefsConn(t, s, "conn-baruna", "zeta-model", "alpha-model", "mid-model")
	if _, err := s.proxy.ReplaceEnabledModelPrefs("conn-baruna",
		[]string{"zeta-model", "alpha-model", "mid-model"}); err != nil {
		t.Fatalf("select prefs: %v", err)
	}
	if _, err := s.db.Conn().Exec(`DELETE FROM discovered_models WHERE connection_id = ?`, "conn-baruna"); err != nil {
		t.Fatalf("wipe: %v", err)
	}

	first := s.proxy.ModelPrefsDriftFor("conn-baruna").Missing
	for i := 0; i < 5; i++ {
		next := s.proxy.ModelPrefsDriftFor("conn-baruna").Missing
		if len(next) != len(first) {
			t.Fatalf("run %d length changed: %v vs %v", i, next, first)
		}
		for j := range first {
			if next[j] != first[j] {
				t.Fatalf("run %d order changed: %v vs %v", i, next, first)
			}
		}
	}
	if first[0] != "alpha-model" {
		t.Fatalf("Missing[0] = %q, want alphabetic first", first[0])
	}
}
