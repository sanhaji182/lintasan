package db

// connection_model_prefs — per-(connection, model) user selection.
//
// WHY THIS TABLE EXISTS, and why it is not a column on discovered_models:
// discovered_models is a CACHE of what the upstream advertises. It is wiped
// and repopulated on every sync (see bulk_connections.go's
// `DELETE FROM discovered_models WHERE connection_id = ?`). Anything the user
// chose, stored there, dies at the next sync — which is exactly the complaint
// this feature exists to fix: "provider punya 28 model, saya pilih 3, besok
// hilang". A separate table keyed on connection_id survives re-discovery.
//
// SEMANTICS (load-bearing, do not "simplify"):
//
//	no row at all for a connection  → feature is OPT-IN, every active
//	                                  discovered model stays eligible.
//	rows exist for a connection     → only model_id with enabled=1 are eligible.
//
// The "no rows = everything" rule is what stops a bug here from silently
// emptying a working provider. A provider must never lose its candidates
// because a preference table happened to be empty.
//
// COLUMNS:
//
//	enabled          0/1. The user's decision, independent of discovery.
//	rank_boost       additive score nudge (see combo.RankModels). Lets the
//	                 operator say "prefer this one" without a code change.
//	quality_override locked decision HE 2026-12-13 #1: when NOT NULL it wins
//	                 outright over the name-based SmartnessScore heuristic,
//	                 used as-is (0..1). The heuristic guesses from the model
//	                 name and upstream renames models freely; this is the
//	                 escape hatch. NULL = "no override, use the heuristic".
//	note             free text, shown in the UI.
//	updated_at       UTC (datetime('now'), not 'localtime') to match the
//	                 request_logs UTC contract; readers convert on render.
//
// IDEMPOTENCE: CREATE TABLE / CREATE INDEX IF NOT EXISTS, run through
// migrate()'s statement loop, which swallows "already exists" and "duplicate
// column" errors. Running it a hundred times is a no-op. No settings marker is
// needed because unlike the request_logs UTC backfill there is no data
// transformation that must happen exactly once.
//
// The index is on connection_id alone: every query is
// `WHERE connection_id = ?` (the store, the drift report, the API handler).
func modelPrefsMigrations() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS connection_model_prefs (
			connection_id    TEXT NOT NULL,
			model_id         TEXT NOT NULL,
			enabled          INTEGER NOT NULL DEFAULT 1,
			rank_boost       REAL NOT NULL DEFAULT 0,
			quality_override REAL DEFAULT NULL,
			note             TEXT NOT NULL DEFAULT '',
			updated_at       TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (connection_id, model_id),
			FOREIGN KEY (connection_id) REFERENCES connections(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_model_prefs_conn ON connection_model_prefs(connection_id)`,
	}
}
