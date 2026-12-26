package discover

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sanhaji182/lintasan-go/internal/db"
)

// insertConnForSync inserts a minimal active connection row and returns its id.
// The sync path only needs id/name/base_url/format/models_path to run.
func insertConnForSync(t *testing.T, database *db.DB, id, name, baseURL string) {
	t.Helper()
	_, err := database.Conn().Exec(
		`INSERT INTO connections (id, name, base_url, api_key, format, models_path, is_active, priority)
		 VALUES (?, ?, ?, '', 'openai', '/v1/models', 1, 1)`,
		id, name, baseURL,
	)
	if err != nil {
		t.Fatalf("insert connection: %v", err)
	}
}

// readSyncState reads the four columns the fix is responsible for.
func readSyncState(t *testing.T, database *db.DB, id string) (lastSync, lastSyncAt, syncError, syncErrorAt string) {
	t.Helper()
	err := database.Conn().QueryRow(
		`SELECT COALESCE(last_sync,''), COALESCE(last_sync_at,''),
		        COALESCE(sync_error,''), COALESCE(sync_error_at,'')
		   FROM connections WHERE id = ?`, id,
	).Scan(&lastSync, &lastSyncAt, &syncError, &syncErrorAt)
	if err != nil {
		t.Fatalf("read sync state: %v", err)
	}
	return
}

// TestSyncFailureIsRecorded is the core regression. Before the fix a failed
// sync returned an error to the caller but left the row byte-identical to a
// connection that had never been synced — measured on a real 402-insufficient
// credit connection, where the HTTP response said "HTTP 402" and the DB said
// NULL|NULL|NULL|0. The dashboard could not tell "never attempted" from
// "failing every time".
func TestSyncFailureIsRecorded(t *testing.T) {
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired) // 402, the real ghrocx shape
	}))
	defer srv.Close()

	const cid = "conn-fail"
	insertConnForSync(t, database, cid, "failing", srv.URL)

	d := NewDiscoverer(database)
	res, err := d.SyncConnection(cid)
	if err != nil {
		t.Fatalf("SyncConnection must report the failure in the result, not as a Go error: %v", err)
	}
	if res.Status != "error" {
		t.Fatalf("status = %q, want error", res.Status)
	}

	lastSync, lastSyncAt, syncError, syncErrorAt := readSyncState(t, database, cid)
	if syncError == "" {
		t.Fatal("sync_error must record the failure; before this fix it stayed empty")
	}
	if syncErrorAt == "" {
		t.Error("sync_error_at must record when the failure happened")
	}
	if lastSyncAt == "" {
		t.Error("last_sync_at must record the ATTEMPT even when it failed")
	}
	// last_sync keeps its original success-only meaning.
	if lastSync != "" {
		t.Errorf("last_sync = %q, want empty (success-only column)", lastSync)
	}
}

// TestSyncSuccessClearsPreviousError guards the contract between the two
// columns: the MESSAGE must not outlive the condition that caused it, while the
// TIMESTAMP stays as the history of when the connection last broke. A flapping
// upstream needs both facts — clearing the timestamp too would erase evidence
// of a connection that fails every few hours just because one sync succeeded.
func TestSyncSuccessClearsPreviousError(t *testing.T) {
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	fail := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"model-a"},{"id":"model-b"}]}`))
	}))
	defer srv.Close()

	const cid = "conn-recover"
	insertConnForSync(t, database, cid, "recovering", srv.URL)

	d := NewDiscoverer(database)
	if _, err := d.SyncConnection(cid); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if _, _, syncError, _ := readSyncState(t, database, cid); syncError == "" {
		t.Fatal("precondition: first sync should have recorded an error")
	}

	fail = false
	res, err := d.SyncConnection(cid)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if res.Status != "ok" || res.ModelsCount != 2 {
		t.Fatalf("second sync result = %+v, want ok with 2 models", res)
	}

	lastSync, lastSyncAt, syncError, syncErrorAt := readSyncState(t, database, cid)
	if syncError != "" {
		t.Errorf("sync_error = %q, want cleared after a successful sync", syncError)
	}
	if lastSync == "" {
		t.Error("last_sync must be set on success")
	}
	if lastSyncAt == "" {
		t.Error("last_sync_at must be set on success")
	}
	// The failure timestamp is HISTORY and must survive the success. Losing it
	// would make a connection that broke an hour ago look like it never broke.
	if syncErrorAt == "" {
		t.Error("sync_error_at must be kept as history after a successful sync; it records when the connection last broke")
	}
	if result := recoveryErrorAt(t, database, cid); result == "" {
		t.Error("sync_error_at must still be readable after the error message was cleared")
	}
}

// recoveryErrorAt re-reads sync_error_at on its own so the assertion above cannot
// pass merely because readSyncState scanned a zero value.
func recoveryErrorAt(t *testing.T, database *db.DB, id string) string {
	t.Helper()
	var v string
	if err := database.Conn().QueryRow(
		`SELECT COALESCE(sync_error_at,'') FROM connections WHERE id = ?`, id,
	).Scan(&v); err != nil {
		t.Fatalf("re-read sync_error_at: %v", err)
	}
	return v
}
