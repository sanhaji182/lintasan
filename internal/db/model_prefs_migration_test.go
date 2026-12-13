package db

import (
	"path/filepath"
	"testing"
)

// TestModelPrefsMigration_IdempotentAndComplete proves the connection_model_prefs
// migration in three ways a code read cannot:
//
//  1. it creates the table with exactly the expected columns on a fresh DB,
//  2. re-running migrate() on an already-migrated DB is a no-op (no error, no
//     data loss) — the property the whole migrations []string loop depends on,
//  3. rows survive a reopen, so the preference really is persisted rather than
//     living in a per-connection cache.
//
// A file path is used instead of ":memory:" on purpose: an in-memory SQLite DB
// is per-connection, and MaxOpenConns(1) means the pool may hand out a
// different connection — the table would appear to vanish intermittently.
func TestModelPrefsMigration_IdempotentAndComplete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.db")

	d, err := Open(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}

	cols := map[string]string{}
	rows, err := d.Conn().Query(`PRAGMA table_info('connection_model_prefs')`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notnull   int
			dflt      any
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		cols[name] = typ
	}
	rows.Close()

	want := map[string]string{
		"connection_id":    "TEXT",
		"model_id":         "TEXT",
		"enabled":          "INTEGER",
		"rank_boost":       "REAL",
		"quality_override": "REAL",
		"note":             "TEXT",
		"updated_at":       "TEXT",
	}
	for name, typ := range want {
		got, ok := cols[name]
		if !ok {
			t.Fatalf("column %q missing from connection_model_prefs; got %v", name, cols)
		}
		if got != typ {
			t.Fatalf("column %q has type %q, want %q", name, got, typ)
		}
	}
	if len(cols) != len(want) {
		t.Fatalf("connection_model_prefs has %d columns %v, want %d — an unexpected column means the DDL drifted from the documented schema",
			len(cols), cols, len(want))
	}

	// Seed a connection (FK target) and one preference row.
	if _, err := d.Conn().Exec(
		`INSERT INTO connections (id, name, base_url) VALUES ('c1', 'C1', 'https://c1.test/v1')`); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	if _, err := d.Conn().Exec(
		`INSERT INTO connection_model_prefs (connection_id, model_id, enabled, rank_boost, quality_override, note)
		 VALUES ('c1', 'gpt-6.2-sol', 1, 0.5, 0.9, 'hand-picked')`); err != nil {
		t.Fatalf("seed pref: %v", err)
	}

	// Idempotency: run the full migration set again over live data.
	if err := d.migrate(); err != nil {
		t.Fatalf("second migrate failed (must be a no-op): %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Persistence across a reopen.
	d2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer d2.Close()

	var (
		enabled  int
		boost    float64
		override float64
		note     string
	)
	if err := d2.Conn().QueryRow(
		`SELECT enabled, rank_boost, quality_override, note
		 FROM connection_model_prefs WHERE connection_id='c1' AND model_id='gpt-6.2-sol'`).
		Scan(&enabled, &boost, &override, &note); err != nil {
		t.Fatalf("pref row did not survive reopen + re-migrate: %v", err)
	}
	if enabled != 1 || boost != 0.5 || override != 0.9 || note != "hand-picked" {
		t.Fatalf("pref row corrupted: enabled=%d boost=%v override=%v note=%q", enabled, boost, override, note)
	}

	// Primary key is (connection_id, model_id): a duplicate must be rejected
	// rather than silently doubling a model in the selection.
	if _, err := d2.Conn().Exec(
		`INSERT INTO connection_model_prefs (connection_id, model_id) VALUES ('c1', 'gpt-6.2-sol')`); err == nil {
		t.Fatal("duplicate (connection_id, model_id) accepted; PRIMARY KEY missing")
	}
}

// TestModelPrefsMigration_IndexExists guards the index every query in the store
// relies on. Without it the per-request selection query degrades to a full scan
// of the whole preference table.
func TestModelPrefsMigration_IndexExists(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "prefs-idx.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer d.Close()

	var name string
	if err := d.Conn().QueryRow(
		`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_model_prefs_conn'`).
		Scan(&name); err != nil {
		t.Fatalf("idx_model_prefs_conn missing: %v", err)
	}
}
