package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sanhaji182/lintasan-go/internal/config"
)

// ─────────────────────────────────────────────────────────────────────────────
// Task 7 — behavioural tests for the model-selection API.
//
// These are driven over real HTTP through the full middleware stack, because the
// contract they pin down is the RESPONSE SHAPE the dashboard reads:
//
//	PUT {"enabled":["x"]} → GET → only x has explicit=true
//	PUT {"enabled":[]}    → no preference rows remain AND selectedModelsFor
//	                        returns every active model again
//
// The second one is the anti-footgun rule from the plan: an empty selection must
// RESTORE a provider, never empty it. Asserting it at the store level (as
// model_prefs_store_test.go already does) is not enough — the handler is what
// turns a cleared dashboard checkbox list into that request, and a handler that
// "helpfully" rewrote [] into a no-op or an all-disabled write would still pass
// the store tests while breaking operators.
// ─────────────────────────────────────────────────────────────────────────────

const modelPrefsHandlerMasterKey = "test-master-key-model-prefs-handlers-1234567890"

func newModelPrefsHandlerServer(t *testing.T) *Server {
	t.Helper()
	s, _ := newTestServer(t, &config.Config{MasterKey: modelPrefsHandlerMasterKey})
	return s
}

// prefsRequest performs one authenticated request against the real handler stack.
func prefsRequest(t *testing.T, s *Server, method, path, body string) (int, string) {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	r.Header.Set("Authorization", "Bearer "+modelPrefsHandlerMasterKey)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.corsMiddleware(s.authMiddleware(s.mux)).ServeHTTP(rec, r)
	return rec.Code, rec.Body.String()
}

func decodePrefs(t *testing.T, raw string) modelPrefsResponse {
	t.Helper()
	var out modelPrefsResponse
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode model-prefs response: %v\nbody: %s", err, raw)
	}
	return out
}

func viewFor(resp modelPrefsResponse, modelID string) (modelPrefsModelView, bool) {
	for _, m := range resp.Models {
		if m.ModelID == modelID {
			return m, true
		}
	}
	return modelPrefsModelView{}, false
}

// ─── 1. PUT then GET: only the selected model is explicit ────────────────────

func TestModelPrefsAPI_PutThenGetMarksOnlySelectedExplicit(t *testing.T) {
	s := newModelPrefsHandlerServer(t)
	seedPrefsConn(t, s, "conn-baruna", "deepseek-4.1-flash-1m", "glm-5.4", "gpt-6.2-sol")

	code, body := prefsRequest(t, s, http.MethodPut,
		"/api/connections/conn-baruna/model-prefs", `{"enabled":["gpt-6.2-sol"]}`)
	if code != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200 (body %s)", code, body)
	}
	var put struct {
		OK       bool `json:"ok"`
		Enabled  int  `json:"enabled"`
		Explicit bool `json:"explicit"`
	}
	if err := json.Unmarshal([]byte(body), &put); err != nil {
		t.Fatalf("decode PUT body: %v (%s)", err, body)
	}
	if !put.OK || put.Enabled != 1 || !put.Explicit {
		t.Fatalf("PUT response = %+v, want {ok:true, enabled:1, explicit:true}", put)
	}

	code, body = prefsRequest(t, s, http.MethodGet, "/api/connections/conn-baruna/model-prefs", "")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body %s)", code, body)
	}
	resp := decodePrefs(t, body)
	if len(resp.Models) != 3 {
		t.Fatalf("GET returned %d models, want all 3 discovered models listed", len(resp.Models))
	}
	if !resp.HasPrefs {
		t.Fatal("has_prefs = false after a successful PUT")
	}

	explicit := []string{}
	enabled := []string{}
	for _, m := range resp.Models {
		if m.Explicit {
			explicit = append(explicit, m.ModelID)
		}
		if m.Enabled {
			enabled = append(enabled, m.ModelID)
		}
	}
	if len(explicit) != 1 || explicit[0] != "gpt-6.2-sol" {
		t.Fatalf("explicit models = %v, want [gpt-6.2-sol] only", explicit)
	}
	if len(enabled) != 1 || enabled[0] != "gpt-6.2-sol" {
		t.Fatalf("enabled models = %v, want [gpt-6.2-sol] only", enabled)
	}
	// Deselected models must still be LISTED (so the UI can re-select them),
	// just not enabled.
	if m, ok := viewFor(resp, "glm-5.4"); !ok || m.Enabled || m.Explicit {
		t.Fatalf("glm-5.4 view = %+v ok=%v; want listed, enabled=false, explicit=false", m, ok)
	}
	if len(resp.Drift.Missing) != 0 {
		t.Fatalf("drift.missing = %v, want empty (the selected id is still discovered)", resp.Drift.Missing)
	}
	// drift.new is defined as "active model with NO preference row", so the two
	// models the user did not choose are exactly what it must report — that is
	// the strip the UI renders as "2 models not selected yet".
	if want := []string{"deepseek-4.1-flash-1m", "glm-5.4"}; !sameStrings(resp.Drift.New, want) {
		t.Fatalf("drift.new = %v, want %v (never-selected models)", resp.Drift.New, want)
	}
}

// sameStrings reports whether a and b hold the same values in the same order.
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ─── 2. Empty selection restores the provider ───────────────────────────────

func TestModelPrefsAPI_EmptySelectionRestoresAllActiveModels(t *testing.T) {
	s := newModelPrefsHandlerServer(t)
	seedPrefsConn(t, s, "conn-baruna", "deepseek-4.1-flash-1m", "glm-5.4", "gpt-6.2-sol")

	if code, body := prefsRequest(t, s, http.MethodPut,
		"/api/connections/conn-baruna/model-prefs", `{"enabled":["gpt-6.2-sol","glm-5.4"]}`); code != http.StatusOK {
		t.Fatalf("narrow PUT status = %d, body %s", code, body)
	}

	code, body := prefsRequest(t, s, http.MethodPut,
		"/api/connections/conn-baruna/model-prefs", `{"enabled":[]}`)
	if code != http.StatusOK {
		t.Fatalf("clear PUT status = %d, want 200 (body %s)", code, body)
	}
	var put struct {
		OK       bool `json:"ok"`
		Enabled  int  `json:"enabled"`
		Explicit bool `json:"explicit"`
	}
	if err := json.Unmarshal([]byte(body), &put); err != nil {
		t.Fatalf("decode clear response: %v (%s)", err, body)
	}
	// enabled counts the EFFECTIVE selection: "everything" means 3 here, not 0.
	if !put.OK || put.Enabled != 3 || put.Explicit {
		t.Fatalf("clear response = %+v, want {ok:true, enabled:3, explicit:false}", put)
	}

	// Store level: no rows left, every active model eligible again.
	var rows int
	if err := s.db.Conn().QueryRow(
		`SELECT COUNT(*) FROM connection_model_prefs WHERE connection_id = ?`, "conn-baruna").Scan(&rows); err != nil {
		t.Fatalf("count pref rows: %v", err)
	}
	if rows != 0 {
		t.Fatalf("%d preference rows remain after {\"enabled\":[]}; want 0", rows)
	}
	got := s.proxy.selectedModelsFor("conn-baruna")
	if len(got) != 3 {
		t.Fatalf("selectedModelsFor after clear = %v, want all 3 active models", modelIDsOf(got))
	}
	for _, m := range got {
		if m.Explicit {
			t.Fatalf("%s still marked Explicit after clearing the selection", m.ModelID)
		}
	}

	// API level: nothing is explicit, drift is silent.
	code, body = prefsRequest(t, s, http.MethodGet, "/api/connections/conn-baruna/model-prefs", "")
	if code != http.StatusOK {
		t.Fatalf("GET after clear status = %d, body %s", code, body)
	}
	resp := decodePrefs(t, body)
	if resp.HasPrefs {
		t.Fatal("has_prefs = true after clearing the selection")
	}
	for _, m := range resp.Models {
		if m.Explicit || !m.Enabled {
			t.Fatalf("%s = {explicit:%v enabled:%v} after clear; want every active model enabled and nothing explicit",
				m.ModelID, m.Explicit, m.Enabled)
		}
	}
	if len(resp.Drift.New) != 0 {
		t.Fatalf("drift.new = %v with no preferences stored; it must be empty until the user chooses", resp.Drift.New)
	}
}

// ─── 3. Typo guardrail: an all-unknown selection is refused, not stored ──────

func TestModelPrefsAPI_UnknownOnlySelectionRejected(t *testing.T) {
	s := newModelPrefsHandlerServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	code, body := prefsRequest(t, s, http.MethodPut,
		"/api/connections/conn-baruna/model-prefs", `{"enabled":["gpt-6.2-soll"]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("PUT of an unknown-only selection status = %d, want 400 (body %s)", code, body)
	}
	var rows int
	if err := s.db.Conn().QueryRow(
		`SELECT COUNT(*) FROM connection_model_prefs WHERE connection_id = ?`, "conn-baruna").Scan(&rows); err != nil {
		t.Fatalf("count pref rows: %v", err)
	}
	if rows != 0 {
		t.Fatalf("%d pref rows stored from a rejected request; a typo'd selection must not narrow (or empty) a provider", rows)
	}
	if got := s.proxy.selectedModelsFor("conn-baruna"); len(got) != 2 {
		t.Fatalf("selectedModelsFor = %v after rejected PUT, want both active models", modelIDsOf(got))
	}
}

// ─── 4. Partial unknowns are stored but reported ────────────────────────────

func TestModelPrefsAPI_PartiallyUnknownSelectionStoredAndReported(t *testing.T) {
	s := newModelPrefsHandlerServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	code, body := prefsRequest(t, s, http.MethodPut,
		"/api/connections/conn-baruna/model-prefs", `{"enabled":["gpt-6.2-sol","ghost-model"]}`)
	if code != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200 (body %s)", code, body)
	}
	var put struct {
		Enabled int      `json:"enabled"`
		Unknown []string `json:"unknown"`
	}
	if err := json.Unmarshal([]byte(body), &put); err != nil {
		t.Fatalf("decode PUT body: %v (%s)", err, body)
	}
	if put.Enabled != 1 {
		t.Fatalf("enabled = %d, want 1 (only the known id is stored)", put.Enabled)
	}
	if len(put.Unknown) != 1 || put.Unknown[0] != "ghost-model" {
		t.Fatalf("unknown = %v, want [ghost-model] reported back", put.Unknown)
	}
}

// ─── 5. Drift: a retired model is reported missing, a new one as new ────────

func TestModelPrefsAPI_DriftReportsRetiredAndNewModels(t *testing.T) {
	s := newModelPrefsHandlerServer(t)
	seedPrefsConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	if code, body := prefsRequest(t, s, http.MethodPut,
		"/api/connections/conn-baruna/model-prefs", `{"enabled":["gpt-6.2-sol","glm-5.4"]}`); code != http.StatusOK {
		t.Fatalf("PUT status = %d, body %s", code, body)
	}

	// Simulate an upstream rename: the selected id disappears from discovery and
	// a fresh model appears. This is the state the UI must surface instead of
	// pretending the selection is still in force.
	if _, err := s.db.Conn().Exec(
		`UPDATE discovered_models SET model_id = 'glm-5.5' WHERE connection_id = 'conn-baruna' AND model_id = 'glm-5.4'`); err != nil {
		t.Fatalf("rename model: %v", err)
	}

	code, body := prefsRequest(t, s, http.MethodGet, "/api/connections/conn-baruna/model-prefs", "")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, body %s", code, body)
	}
	resp := decodePrefs(t, body)
	if len(resp.Drift.Missing) != 1 || resp.Drift.Missing[0] != "glm-5.4" {
		t.Fatalf("drift.missing = %v, want [glm-5.4]", resp.Drift.Missing)
	}
	if len(resp.Drift.New) != 1 || resp.Drift.New[0] != "glm-5.5" {
		t.Fatalf("drift.new = %v, want [glm-5.5]", resp.Drift.New)
	}
	// The renamed model must appear in the list (as a new, unselected model) and
	// the stale preference must NOT quietly enable it.
	if m, ok := viewFor(resp, "glm-5.5"); !ok || m.Enabled || m.Explicit {
		t.Fatalf("glm-5.5 view = %+v ok=%v; want listed but not enabled (the user never picked it)", m, ok)
	}
}

// ─── 6. Ordering: smartest first, deterministically ────────────────────────

func TestModelPrefsAPI_RanksSmartestFirst(t *testing.T) {
	s := newModelPrefsHandlerServer(t)
	// Deliberately seeded out of order; the panel sorts client-side by rank.
	seedPrefsConn(t, s, "conn-baruna", "deepseek-4.1-flash-1m", "gpt-6.2-sol", "qwen-3.8-27b")

	code, body := prefsRequest(t, s, http.MethodGet, "/api/connections/conn-baruna/model-prefs", "")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, body %s", code, body)
	}
	resp := decodePrefs(t, body)
	if len(resp.Models) < 2 {
		t.Fatalf("got %d models, want 3", len(resp.Models))
	}
	for i := 1; i < len(resp.Models); i++ {
		if resp.Models[i-1].Score < resp.Models[i].Score {
			t.Fatalf("models not ordered smartest-first: %s (%.4f) before %s (%.4f)",
				resp.Models[i-1].ModelID, resp.Models[i-1].Score, resp.Models[i].ModelID, resp.Models[i].Score)
		}
		if resp.Models[i-1].Rank < resp.Models[i].Rank {
			t.Fatalf("rank percentile not monotonic at index %d", i)
		}
	}
	if resp.Models[0].Rank != 1.0 {
		t.Fatalf("top model rank = %v, want 1.0", resp.Models[0].Rank)
	}
	if last := resp.Models[len(resp.Models)-1]; last.Rank != 0.0 {
		t.Fatalf("bottom model rank = %v, want 0.0", last.Rank)
	}
	// A flash model must not outrank the sol model — the whole point of the
	// heuristic, and the exact failure mode a substring matcher produced.
	if resp.Models[0].ModelID != "gpt-6.2-sol" {
		t.Fatalf("top-ranked model = %q, want gpt-6.2-sol (smartness heuristic)", resp.Models[0].ModelID)
	}
}

// ─── 7. Unknown connection is a 404, not an empty 200 ──────────────────────

func TestModelPrefsAPI_UnknownConnection404(t *testing.T) {
	s := newModelPrefsHandlerServer(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/connections/nope/model-prefs"},
		{http.MethodPut, "/api/connections/nope/model-prefs"},
	} {
		code, body := prefsRequest(t, s, tc.method, tc.path, `{"enabled":[]}`)
		if code != http.StatusNotFound {
			t.Fatalf("%s %s status = %d, want 404 (body %s)", tc.method, tc.path, code, body)
		}
	}
}
