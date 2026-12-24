package server

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/sanhaji182/lintasan-go/internal/combo"
)

// model_prefs_handlers.go — the dashboard-facing API for per-connection model
// selection (`connection_model_prefs`, see model_prefs_store.go).
//
// WHY THIS EXISTS: the store can already answer "which models are eligible", but
// an operator cannot see or change the answer. Before this file the only way to
// express "use these 3 of my 28 models" was to edit SQLite. The dashboard needs
// three things the store alone cannot give:
//
//  1. The FULL discovered list (not just the selected subset), so deselected
//     models are still visible and re-selectable.
//  2. Per-model liveness, so a dead model is visibly dead before it is picked.
//  3. Drift, so a selection that no longer matches upstream is reported instead
//     of silently inert (upstream renames models freely).
//
// TWO RULES THAT ARE LOAD-BEARING, not conveniences:
//
//  - `PUT {"enabled": []}` means "back to everything". It deletes the pref rows
//    and returns the connection to its opt-in default. A UI that sends an empty
//    selection after the user cleared every checkbox must RESTORE the provider,
//    never empty it. The store implements this; the handler must not "fix" it
//    into writing zero enabled rows.
//  - A PUT whose every model_id is unknown to discovered_models is REJECTED with
//    400. Storing such a selection would resolve to zero candidates — i.e. a
//    working provider with nothing to serve — which is the exact bug this
//    feature exists to prevent. Unknown ids are reported, not silently stored.
//
// HEALTH IS NOT RE-DERIVED HERE. The badge comes from ProxyHandler.modelHealth,
// the same function the ranker uses, so the dashboard cannot tell an operator a
// model is alive while routing treats it as dead (or the reverse). It costs two
// queries per model; this is an admin page, not the request path.

// modelPrefsHealthView is the per-model liveness summary the UI badges on.
//
// Attempts == 0 is meaningful, not empty: it means "no evidence yet", which the
// UI renders as `cold` rather than alive. Collapsing that into alive would let
// an untested model look proven.
type modelPrefsHealthView struct {
	Alive         bool    `json:"alive"`
	SuccessRate   float64 `json:"success_rate"`
	Attempts      int     `json:"attempts"`
	LatencyMS     float64 `json:"latency_ms"`
	LastErrorCode string  `json:"last_error_code,omitempty"`
}

// modelPrefsModelView is one row of the selection panel.
//
// Rank is a 0..1 POSITIONAL percentile (1.0 = smartest in this connection), not
// the raw composite score — the score is unbounded-ish and the UI only needs an
// ordering. Score is included so a curious operator can see the separation
// between models the percentile would flatten.
type modelPrefsModelView struct {
	ModelID       string               `json:"model_id"`
	IsActive      bool                 `json:"is_active"`
	Enabled       bool                 `json:"enabled"`
	Explicit      bool                 `json:"explicit"`
	ContextWindow int64                `json:"context_window"`
	PriceFactor   float64              `json:"price_factor"`
	Health        modelPrefsHealthView `json:"health"`
	Rank          float64              `json:"rank"`
	Score         float64              `json:"score"`
	RankBoost     float64              `json:"rank_boost"`
	// QualityOverride is the operator's hand-tuned capability score (nil = unset).
	// When non-nil it REPLACES the name heuristic for the smartness axis, exactly
	// as it does in the live router — Score below is computed with it applied, so
	// the panel's order matches what auto-routing will actually do.
	QualityOverride *float64 `json:"quality_override"`
	// SmartnessSource is "override" or "name": where this model's smartness axis
	// came from. Locked decision #1 requires the source to be visible — a score
	// of 0.95 that a human typed must not read as a measurement.
	SmartnessSource string `json:"smartness_source"`
	Note            string `json:"note,omitempty"`
}

// modelPrefsDriftView mirrors ModelPrefsDrift with stable JSON names.
type modelPrefsDriftView struct {
	Missing []string `json:"missing"`
	New     []string `json:"new"`
}

// modelPrefsResponse is the GET payload. No {"data": ...} envelope: this is a
// single-object resource, and the plan's contract spells the shape out.
type modelPrefsResponse struct {
	Models []modelPrefsModelView `json:"models"`
	Drift  modelPrefsDriftView   `json:"drift"`
	// HasPrefs distinguishes "user never chose" (opt-in, everything eligible,
	// drift.New always empty) from "user chose a subset". Without it the UI
	// cannot tell an implicit full selection from an explicit one when every
	// model happens to be selected.
	HasPrefs bool `json:"has_prefs"`
}

// prefRow is one connection_model_prefs row, loaded in bulk.
type prefRow struct {
	enabled  bool
	boost    float64
	override *float64
	note     string
}

// GET /api/connections/{id}/model-prefs
func (s *Server) handleGetModelPrefs(w http.ResponseWriter, r *http.Request) {
	connID := strings.TrimSpace(r.PathValue("id"))
	if connID == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "connection id required"})
		return
	}
	if !s.connectionExists(connID) {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "connection not found"})
		return
	}

	// 1) Every discovered model, active or not, so the panel can show what the
	//    upstream advertised even after the user narrowed the selection.
	//    Drained + closed BEFORE any nested query (SQLite MaxOpenConns(1)).
	rows, err := s.db.Conn().Query(
		`SELECT model_id, COALESCE(is_active,1), COALESCE(max_input_tokens,0), COALESCE(price_factor,0)
		 FROM discovered_models
		 WHERE connection_id = ?
		 ORDER BY model_id`, connID)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": "failed to query discovered models"})
		return
	}
	type discoveredRow struct {
		id     string
		active bool
		ctx    int64
		price  float64
	}
	var discovered []discoveredRow
	for rows.Next() {
		var d discoveredRow
		if rows.Scan(&d.id, &d.active, &d.ctx, &d.price) != nil {
			continue
		}
		discovered = append(discovered, d)
	}
	rows.Close() // before the preference query

	// 2) Stored preferences, in bulk. Reading them one-by-one here would add a
	//    query per model for data we already need as a set.
	prefs := map[string]prefRow{}
	if prows, err := s.db.Conn().Query(
		`SELECT model_id, COALESCE(enabled,1), COALESCE(rank_boost,0), quality_override, COALESCE(note,'')
		 FROM connection_model_prefs
		 WHERE connection_id = ?`, connID); err == nil {
		for prows.Next() {
			var (
				id      string
				enabled int
				pr      prefRow
				over    sql.NullFloat64
			)
			if prows.Scan(&id, &enabled, &pr.boost, &over, &pr.note) != nil {
				continue
			}
			pr.enabled = enabled == 1
			if over.Valid {
				v := over.Float64
				pr.override = &v
			}
			prefs[id] = pr
		}
		prows.Close()
	}
	hasPrefs := len(prefs) > 0

	weights := s.proxy.rankWeights()

	// 3) Score + rank. Rank ALL discovered models (not only the selected ones)
	//    so a deselected model can still be presented in smartness order — the
	//    panel's whole job is helping the operator pick.
	type scored struct {
		view  modelPrefsModelView
		score float64
	}
	scoredRows := make([]scored, 0, len(discovered))
	for _, d := range discovered {
		h := s.proxy.modelHealth(connID, d.id)
		pr, hasRow := prefs[d.id]

		enabled := d.active
		if hasPrefs {
			// Preferences only ever NARROW the global active filter; they never
			// re-enable a model the upstream retired.
			enabled = hasRow && pr.enabled && d.active
		}

		cand := combo.ModelCandidate{
			ConnectionID:  connID,
			ModelID:       d.id,
			ContextWindow: d.ctx,
			PriceFactor:   d.price,
			Health: combo.ModelHealthInfo{
				Alive:       h.Alive,
				SuccessRate: h.SuccessRate,
				LatencyMS:   h.LatencyMS,
				Attempts:    h.Attempts,
			},
			RankBoost: pr.boost,
			// The panel must score with the SAME inputs the router uses, or it
			// silently disagrees with the routing decision it is meant to explain.
			QualityOverride: pr.override,
		}
		breakdown := combo.ExplainRank(cand, weights)

		view := modelPrefsModelView{
			ModelID:       d.id,
			IsActive:      d.active,
			Enabled:       enabled,
			Explicit:      hasPrefs && hasRow,
			ContextWindow: d.ctx,
			PriceFactor:   d.price,
			Health: modelPrefsHealthView{
				Alive:         h.Alive,
				SuccessRate:   h.SuccessRate,
				Attempts:      h.Attempts,
				LatencyMS:     h.LatencyMS,
				LastErrorCode: h.LastErrorCode,
			},
			Score:           breakdown.Score,
			RankBoost:       pr.boost,
			QualityOverride: pr.override,
			SmartnessSource: breakdown.SmartnessSource,
			Note:            pr.note,
		}
		scoredRows = append(scoredRows, scored{view: view, score: breakdown.Score})
	}

	// Order best-first, with a deterministic tie-break (model_id) so two calls
	// with the same data return byte-identical JSON — the UI sorts on this and a
	// jittering order would look like models "moving" between refreshes.
	sort.SliceStable(scoredRows, func(i, j int) bool {
		if scoredRows[i].score != scoredRows[j].score {
			return scoredRows[i].score > scoredRows[j].score
		}
		return scoredRows[i].view.ModelID < scoredRows[j].view.ModelID
	})

	n := len(scoredRows)
	views := make([]modelPrefsModelView, 0, n)
	for i, row := range scoredRows {
		if n > 1 {
			row.view.Rank = 1.0 - float64(i)/float64(n-1)
		} else if i == 0 {
			row.view.Rank = 1.0
		}
		views = append(views, row.view)
	}

	// 4) Drift needs a clean connection: it issues its own queries internally.
	//    The two lists are normalised to [] rather than left nil: a nil slice
	//    marshals to `null`, and a client that does `drift.missing.length` (or a
	//    strict TypeScript consumer) would then break on a connection that simply
	//    has no drift. "No drift" must be an empty list, never null.
	drift := s.proxy.ModelPrefsDriftFor(connID)
	missing := drift.Missing
	if missing == nil {
		missing = []string{}
	}
	fresh := drift.New
	if fresh == nil {
		fresh = []string{}
	}

	writeJSON(w, modelPrefsResponse{
		Models:   views,
		Drift:    modelPrefsDriftView{Missing: missing, New: fresh},
		HasPrefs: hasPrefs,
	})
}

// modelPrefsPUTRequest is the full-replace body.
type modelPrefsPUTRequest struct {
	Enabled []string `json:"enabled"`
}

// PUT /api/connections/{id}/model-prefs
//
// Full replace. `{"enabled": []}` (or `null`) clears the connection's rows and
// returns it to "every active model" — see ReplaceEnabledModelPrefs.
func (s *Server) handlePutModelPrefs(w http.ResponseWriter, r *http.Request) {
	connID := strings.TrimSpace(r.PathValue("id"))
	if connID == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "connection id required"})
		return
	}
	if !s.connectionExists(connID) {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "connection not found"})
		return
	}

	var body modelPrefsPUTRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON: expected {\"enabled\": [model_id, ...]}"})
			return
		}
	}

	// Clean here rather than relying on the store's own cleaning: the handler
	// must report exactly what it wrote, and must classify unknown ids itself.
	requested := make([]string, 0, len(body.Enabled))
	seen := make(map[string]bool, len(body.Enabled))
	for _, id := range body.Enabled {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		requested = append(requested, id)
	}

	// Which ids actually exist on this connection (active or not — a model the
	// user disabled upstream still deserves a selectable row so the state is
	// explicit rather than dropped).
	known := map[string]bool{}
	if rows, err := s.db.Conn().Query(
		`SELECT model_id FROM discovered_models WHERE connection_id = ?`, connID); err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				known[id] = true
			}
		}
		rows.Close() // before the write transaction
	}

	keep := make([]string, 0, len(requested))
	unknown := make([]string, 0)
	for _, id := range requested {
		if known[id] {
			keep = append(keep, id)
			continue
		}
		// A glob is valid when it matches at least one discovered model on this
		// connection. Requiring an exact hit would make patterns unsaveable,
		// and accepting an unmatched pattern would store a selection that
		// resolves to zero candidates — the exact bug the guardrail below
		// exists to prevent. "Matches nothing today" is still rejected, but the
		// error explains it is a pattern, not a typo.
		if isModelPattern(id) {
			matched := false
			for modelID := range known {
				if matchModelGlob(id, modelID) {
					matched = true
					break
				}
			}
			if matched {
				keep = append(keep, id)
				continue
			}
		}
		unknown = append(unknown, id)
	}

	// THE GUARDRAIL. A non-empty request that matches nothing would store a
	// selection resolving to zero candidates: a healthy provider taken out of
	// rotation by a typo. Reject it and say why.
	if len(requested) > 0 && len(keep) == 0 {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{
			"error":   "none of the requested model ids exist on this connection",
			"unknown": unknown,
			"hint":    "GET /api/connections/{id}/model-prefs lists the available model ids; send {\"enabled\": []} to restore every active model",
		})
		return
	}

	n, err := s.proxy.ReplaceEnabledModelPrefs(connID, keep)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": "failed to store model preferences"})
		return
	}

	// `enabled` reports the EFFECTIVE number of models after the write, not the
	// number of pref rows: an empty selection means "everything", which for a
	// 28-model provider is 28 and not 0. Reporting 0 there would read as "I just
	// emptied your provider" to the operator who did the opposite.
	effective := n
	explicit := true
	if len(keep) == 0 {
		explicit = false
		// Reuse the existing full-active-set reader rather than adding a COUNT
		// query that duplicates it: same filter, same fail-safe (nil on error).
		effective = len(s.proxy.allActiveModelsFor(connID))
	}

	s.audit("connection.model_prefs.update", "dashboard", connID, map[string]any{
		"requested": len(requested),
		"stored":    len(keep),
		"explicit":  explicit,
		"unknown":   unknown,
	})

	resp := map[string]any{"ok": true, "enabled": effective, "explicit": explicit}
	if len(unknown) > 0 {
		resp["unknown"] = unknown
	}
	writeJSON(w, resp)
}

// connectionExists reports whether a connection row with this id exists.
//
// Existence is checked so a typo'd id returns 404 instead of a cheerful 200 with
// an empty model list, which would look like "this provider advertises nothing".
func (s *Server) connectionExists(connID string) bool {
	if connID == "" {
		return false
	}
	var one int
	if err := s.db.Conn().QueryRow(`SELECT 1 FROM connections WHERE id = ?`, connID).Scan(&one); err != nil {
		return false
	}
	return one == 1
}
