package server

import (
	"database/sql"
	"sort"
	"strings"
)

// SelectedModel is one model eligible for auto-routing on a connection.
//
// It carries the metadata the ranker needs (context window, price factor) so
// the ranking pass does not have to re-query per candidate — every extra query
// here is paid on the request path.
type SelectedModel struct {
	ModelID       string
	ContextWindow int64   // 0 = unknown
	PriceFactor   float64 // 0 = unknown
	Explicit      bool    // true = the user chose this set deliberately
}

// ModelPref is one stored preference row.
//
// QualityOverride is a pointer on purpose: nil means "no override, fall back to
// the name-based heuristic", while 0 is a legitimate (terrible) explicit score.
// Collapsing the two would make "override to 0" indistinguishable from "unset".
type ModelPref struct {
	ConnectionID    string
	ModelID         string
	Enabled         bool
	RankBoost       float64
	QualityOverride *float64
	Note            string
	UpdatedAt       string
}

// ─────────────────────────────────────────────────────────────────────────────
// DEADLOCK NOTE — read before adding a query to this file.
//
// SQLite runs with MaxOpenConns(1) by default (db.Open, LINTASAN_DB_MAX_CONNS
// can raise it, so do NOT rely on it being 1). That means: while a *sql.Rows is
// open, issuing another query on the same *sql.DB blocks forever waiting for
// the single connection — a silent hang, no error, no timeout, request never
// returns.
//
// Rules followed below, and required of anything added here:
//  1. Every rows loop is fully drained + Closed BEFORE the next query.
//  2. Multi-statement writes use a transaction and only touch that tx
//     (tx.Exec / tx.QueryRow), never p.db.Conn() in between.
//  3. Counts needed for branching are taken BEFORE opening the rows they would
//     otherwise race with.
// ─────────────────────────────────────────────────────────────────────────────

// selectedModelsFor returns the models eligible for auto-routing on connID.
//
// Rule: discovered_models.is_active = 1 AND
//
//	(the connection has NO preference rows at all OR the model is selected).
//
// "Selected" means either an enabled pref row naming the model exactly, or an
// enabled pref row whose model_id is a glob (`*`, `?`) matching it. Patterns let
// an allowlist survive upstream renames — see model_prefs_pattern.go.
//
// The "no rows at all" branch is the safety valve: this feature is opt-in, and
// a connection that has never been configured must keep its full discovered
// set. Getting this wrong would silently empty a working provider — the request
// loop would then have nothing to try and the operator would see a 502 with no
// obvious cause.
//
// QUERY BUDGET: exactly one preference query plus one model query per call, no
// matter how many patterns exist. The pattern set is small (an operator writes a
// handful), and expanding it in Go avoids a self-join whose cost would grow with
// the number of patterns on a MaxOpenConns(1) handle.
func (p *ProxyHandler) selectedModelsFor(connID string) []SelectedModel {
	if connID == "" {
		return nil
	}

	// Take the branch decision first: this is a QueryRow (no open Rows), and it
	// must not run while the list query's Rows are live.
	hasPrefs := p.hasModelPrefs(connID)
	if !hasPrefs {
		return p.activeModelsQuery(connID, false, nil, nil)
	}

	// Load every enabled preference once, split into literals and patterns, so
	// the model selection below is pure in-memory filtering.
	literals := map[string]bool{}
	var patterns []string
	prows, err := p.db.Conn().Query(
		`SELECT model_id FROM connection_model_prefs
		 WHERE connection_id = ? AND enabled = 1`, connID)
	if err != nil {
		// Fail SAFE, as before: an unreadable preference table must not take the
		// provider out of rotation. Treat it as "no selection" (all active).
		return p.activeModelsQuery(connID, false, nil, nil)
	}
	for prows.Next() {
		var id string
		if prows.Scan(&id) != nil {
			continue
		}
		if isModelPattern(id) {
			patterns = append(patterns, id)
		} else {
			literals[id] = true
		}
	}
	prows.Close() // before the next query

	// An enabled-but-unmatched selection yielding zero candidates is a real
	// state the operator must be able to see (drift reports it), so this
	// deliberately does NOT fall back to "everything".
	return p.activeModelsQuery(connID, true, literals, patterns)
}

// activeModelsQuery loads the active models for connID and filters them by the
// supplied selection. When filtered is false the selection arguments are ignored
// and every active model is returned (the opt-in default).
//
// The model query itself always stays `is_active = 1`-only: preferences NARROW
// the upstream's active set and never resurrect a model the upstream retired.
func (p *ProxyHandler) activeModelsQuery(connID string, filtered bool, literals map[string]bool, patterns []string) []SelectedModel {
	rows, err := p.db.Conn().Query(
		`SELECT model_id, COALESCE(max_input_tokens,0), COALESCE(price_factor,0)
		 FROM discovered_models
		 WHERE connection_id = ? AND is_active = 1
		 ORDER BY model_id`, connID)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []SelectedModel
	for rows.Next() {
		var m SelectedModel
		if rows.Scan(&m.ModelID, &m.ContextWindow, &m.PriceFactor) != nil {
			continue
		}
		if filtered && !literals[m.ModelID] && !matchesAnyModelGlob(patterns, m.ModelID) {
			continue
		}
		m.Explicit = filtered
		out = append(out, m)
	}
	return out
}

// hasModelPrefs reports whether connID carries ANY preference row (enabled or
// not). This is the switch between "opt-in, everything eligible" and
// "user narrowed the set".
func (p *ProxyHandler) hasModelPrefs(connID string) bool {
	if connID == "" {
		return false
	}
	var n int
	if err := p.db.Conn().QueryRow(
		`SELECT COUNT(*) FROM connection_model_prefs WHERE connection_id = ?`,
		connID).Scan(&n); err != nil {
		// Fail SAFE: on a read error treat the connection as unconfigured, which
		// keeps all active models eligible. The alternative — treating it as
		// configured — would yield an empty candidate list and take the provider
		// out of rotation over a transient DB error.
		return false
	}
	return n > 0
}

// modelPrefRow loads one preference row. found=false when there is no row.
func (p *ProxyHandler) modelPrefRow(connID, modelID string) (pref ModelPref, found bool) {
	if connID == "" || modelID == "" {
		return ModelPref{}, false
	}
	var (
		enabled  int
		override sql.NullFloat64
	)
	err := p.db.Conn().QueryRow(
		`SELECT enabled, rank_boost, quality_override, note, updated_at
		 FROM connection_model_prefs
		 WHERE connection_id = ? AND model_id = ?`,
		connID, modelID).Scan(&enabled, &pref.RankBoost, &override, &pref.Note, &pref.UpdatedAt)
	if err != nil {
		return ModelPref{}, false
	}
	pref.ConnectionID = connID
	pref.ModelID = modelID
	pref.Enabled = enabled == 1
	if override.Valid {
		v := override.Float64
		pref.QualityOverride = &v
	}
	return pref, true
}

// modelRankTuning reads the two per-model ranking knobs — rank_boost and
// quality_override — in ONE query.
//
// WHY ONE HELPER: both live in the same connection_model_prefs row, and this is
// called once per candidate on the request path. Two separate accessors (the
// previous modelRankBoost/modelQualityOverride pair) read that row twice, so a
// 28-model provider did 56 serialised round-trips against a MaxOpenConns(1)
// SQLite handle instead of 28.
//
// override is nil when the column is NULL: 0.0 is a legitimate score and must
// not be confused with "unset". A missing row or a read failure yields
// (0, nil) — both knobs are preferences, never filters, so failing to read them
// must not change which models are eligible.
func (p *ProxyHandler) modelRankTuning(connID, modelID string) (boost float64, override *float64) {
	pref, ok := p.modelPrefRow(connID, modelID)
	if !ok {
		return 0, nil
	}
	return pref.RankBoost, pref.QualityOverride
}

// UpsertModelPref writes one preference row, preserving fields the caller did
// not intend to change would require a full struct; this is the explicit-write
// path used by the API handler where the whole row is known.
func (p *ProxyHandler) UpsertModelPref(pref ModelPref) error {
	var override any
	if pref.QualityOverride != nil {
		override = *pref.QualityOverride
	}
	enabled := 0
	if pref.Enabled {
		enabled = 1
	}
	_, err := p.db.Conn().Exec(
		`INSERT INTO connection_model_prefs
		   (connection_id, model_id, enabled, rank_boost, quality_override, note, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, datetime('now'))
		 ON CONFLICT(connection_id, model_id) DO UPDATE SET
		   enabled          = excluded.enabled,
		   rank_boost       = excluded.rank_boost,
		   quality_override = excluded.quality_override,
		   note             = excluded.note,
		   updated_at       = excluded.updated_at`,
		pref.ConnectionID, pref.ModelID, enabled, pref.RankBoost, override, pref.Note)
	return err
}

// ReplaceEnabledModelPrefs makes modelIDs the exact enabled set for connID and
// returns how many are enabled afterwards.
//
// An empty (or nil) modelIDs means "back to everything": ALL preference rows
// for the connection are removed, which returns the connection to the opt-in
// default. That is deliberate — a UI that sends an empty selection after the
// user cleared every checkbox must restore the provider, not empty it.
//
// Re-selecting a model that already had a row KEEPS its rank_boost /
// quality_override / note. Deleting every row and re-inserting would silently
// wipe hand-tuned overrides every time the user toggled anything, so the write
// is a diff — delete the deselected, upsert the selected — inside one
// transaction.
func (p *ProxyHandler) ReplaceEnabledModelPrefs(connID string, modelIDs []string) (int, error) {
	if connID == "" {
		return 0, nil
	}

	clean := make([]string, 0, len(modelIDs))
	seen := make(map[string]bool, len(modelIDs))
	for _, id := range modelIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		clean = append(clean, id)
	}

	tx, err := p.db.Conn().Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() // no-op after a successful Commit

	if len(clean) == 0 {
		if _, err := tx.Exec(
			`DELETE FROM connection_model_prefs WHERE connection_id = ?`, connID); err != nil {
			return 0, err
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		return 0, nil
	}

	// Disable what the user deselected but keep the row (and its tuning) so a
	// later re-selection restores the operator's boost/override.
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(clean)), ",")
	args := make([]any, 0, len(clean)+1)
	args = append(args, connID)
	for _, id := range clean {
		args = append(args, id)
	}
	if _, err := tx.Exec(
		`UPDATE connection_model_prefs SET enabled = 0, updated_at = datetime('now')
		 WHERE connection_id = ? AND model_id NOT IN (`+placeholders+`)`, args...); err != nil {
		return 0, err
	}

	for _, id := range clean {
		if _, err := tx.Exec(
			`INSERT INTO connection_model_prefs (connection_id, model_id, enabled, updated_at)
			 VALUES (?, ?, 1, datetime('now'))
			 ON CONFLICT(connection_id, model_id) DO UPDATE SET
			   enabled = 1, updated_at = datetime('now')`,
			connID, id); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(clean), nil
}

// ModelPrefsDrift describes how the stored selection has diverged from what the
// upstream currently advertises. Both lists are (connection, model) honest
// gaps, not errors:
//
//	Missing — the user selected it but discovered_models no longer has it. The
//	          model was renamed or retired upstream, so the preference is inert.
//	          Surfacing this is the whole point: without it the user believes
//	          their selection is in force while the provider quietly serves
//	          something else.
//	New     — upstream added it and it has no preference row yet. Only reported
//	          once the connection HAS preferences; before that "new" is
//	          meaningless because everything is implicitly eligible.
type ModelPrefsDrift struct {
	Missing []string
	New     []string
}

// ModelPrefsDriftFor computes the drift report for connID.
//
// Pattern prefs (`*`, `?`) are handled explicitly. A pattern is only "missing"
// when it matches NOTHING the upstream currently advertises — not because no
// discovered model is literally named `deepseek*-flash`. Without this, every
// pattern would be reported as drift and the operator would learn to ignore the
// panel.
func (p *ProxyHandler) ModelPrefsDriftFor(connID string) ModelPrefsDrift {
	var out ModelPrefsDrift
	if connID == "" {
		return out
	}
	hasPrefs := p.hasModelPrefs(connID)
	if !hasPrefs {
		// Nothing selected yet: no drift to report, by definition.
		return out
	}

	active := map[string]bool{}
	if rows, err := p.db.Conn().Query(
		`SELECT model_id FROM discovered_models WHERE connection_id = ?`, connID); err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				active[id] = true
			}
		}
		rows.Close() // before the next query
	}

	if rows, err := p.db.Conn().Query(
		`SELECT model_id FROM connection_model_prefs
		 WHERE connection_id = ? AND enabled = 1`, connID); err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) != nil {
				continue
			}
			if isModelPattern(id) {
				// A pattern covers whatever it matches; those models are not
				// "new" (the operator selected them) and the pattern is not
				// "missing" while it matches at least one live id.
				covered := false
				for modelID := range active {
					if matchModelGlob(id, modelID) {
						covered = true
						delete(active, modelID)
					}
				}
				if !covered {
					out.Missing = append(out.Missing, id)
				}
				continue
			}
			if !active[id] {
				out.Missing = append(out.Missing, id)
			}
			delete(active, id)
		}
		rows.Close()
	}

	for id := range active {
		out.New = append(out.New, id)
	}
	sortStrings(out.Missing)
	sortStrings(out.New)
	return out
}

// sortStrings is a small local wrapper so the drift report has a stable order
// (map iteration order would otherwise make the API response and its tests
// non-deterministic).
func sortStrings(s []string) { sort.Strings(s) }
