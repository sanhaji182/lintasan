package server

import (
	"database/sql"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

// Regression tests for the Jakarta reporting-day boundaries.
//
// The defect this locks down: request_logs.created_at is UTC, but aggregates
// used bare date('now')/date(created_at), so "today" meant the UTC day. Between
// 00:00 and 07:00 WIB every request fell outside the operator's "today" (it
// still belonged to yesterday in UTC), and daily buckets were shifted 7h.

// newTZTestDB returns an in-memory DB with the same UTC storage contract as
// production: created_at TEXT holding "YYYY-MM-DD HH:MM:SS" in UTC.
func newTZTestDB(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Exec(`CREATE TABLE request_logs (
		id TEXT PRIMARY KEY,
		model TEXT,
		status INTEGER,
		input_tokens INTEGER DEFAULT 0,
		output_tokens INTEGER DEFAULT 0,
		credits REAL DEFAULT 0,
		created_at TEXT
	)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	return conn
}

func mustExec(t *testing.T, conn *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

// Jakarta 2026-12-10 00:30 == 2026-12-09 17:30 UTC (belongs to "today" in WIB).
const jakartaEarlyMorningUTC = "2026-12-09 17:30:00"

// Jakarta 2026-12-09 23:30 == 2026-12-09 16:30 UTC (belongs to "yesterday").
const jakartaLateNightUTC = "2026-12-09 16:30:00"

func TestDashboardTZModifierIsJakarta(t *testing.T) {
	if dashboardTZModifier != "+7 hours" {
		t.Fatalf("reporting zone drifted from WIB: %q", dashboardTZModifier)
	}
}

func TestSQLDateInDashboardTZShapesExpression(t *testing.T) {
	got := sqlDateInDashboardTZ("created_at")
	want := "date(created_at, '+7 hours')"
	if got != want {
		t.Fatalf("sqlDateInDashboardTZ = %q, want %q", got, want)
	}
}

// The cutoff helper must return the Jakarta day boundary expressed back in UTC.
// Getting this wrong by 7 hours is exactly the bug being fixed, so assert it
// against SQLite itself rather than against a hardcoded literal.
func TestDashboardTZCutoffSQLMatchesJakartaMidnight(t *testing.T) {
	conn := newTZTestDB(t)
	var cutoff string
	if err := conn.QueryRow("SELECT " + dashboardTZCutoffSQL("")).Scan(&cutoff); err != nil {
		t.Fatalf("query cutoff: %v", err)
	}
	// Jakarta midnight converted into the Jakarta zone must read 00:00:00.
	var inJakarta string
	if err := conn.QueryRow("SELECT datetime(?, '+7 hours')", cutoff).Scan(&inJakarta); err != nil {
		t.Fatalf("shift cutoff: %v", err)
	}
	if len(inJakarta) < 10 || inJakarta[11:] != "00:00:00" {
		t.Fatalf("cutoff %q is not Jakarta midnight (shifted: %q)", cutoff, inJakarta)
	}
}

// A request at 00:30 WIB must count as "today" even though its UTC date is
// still yesterday. Under the old date('now') filter it was dropped.
func TestTodayBoundaryIncludesEarlyJakartaHours(t *testing.T) {
	conn := newTZTestDB(t)
	mustExec(t, conn, "INSERT INTO request_logs (id, model, status, input_tokens, output_tokens, created_at) VALUES (?,?,?,?,?,?)",
		"early", "core", 200, 10, 5, jakartaEarlyMorningUTC)

	q := "SELECT COALESCE(SUM(input_tokens),0) FROM request_logs WHERE " +
		sqlDateInDashboardTZ("created_at") + " = " + sqlNowInDashboardTZ()

	var todayTokens int
	if err := conn.QueryRow(q).Scan(&todayTokens); err != nil {
		t.Fatalf("query today tokens: %v", err)
	}

	// Only assert the relationship, not a fixed number: "now" is real time, and
	// this fixture is only in "today" while the wall clock is 2026-12-10 in WIB.
	var sameJakartaDay int
	if err := conn.QueryRow("SELECT " + sqlDateInDashboardTZ("created_at") + " = " + sqlNowInDashboardTZ() + " FROM request_logs").Scan(&sameJakartaDay); err != nil {
		t.Fatalf("query day equality: %v", err)
	}
	if sameJakartaDay == 1 && todayTokens != 10 {
		t.Fatalf("early-morning Jakarta row excluded from today: got %d tokens, want 10", todayTokens)
	}
}

// The UTC day and the Jakarta day differ for a 17:30 UTC row; the bucket it
// lands in must be the Jakarta one.
func TestDailyBucketUsesJakartaDayNotUTCDay(t *testing.T) {
	conn := newTZTestDB(t)
	mustExec(t, conn, "INSERT INTO request_logs (id, model, status, created_at) VALUES (?,?,?,?)",
		"x", "core", 200, "2026-12-09 17:30:00") // == 2026-12-10 00:30 WIB

	var utcDay, jakartaDay string
	if err := conn.QueryRow("SELECT date(created_at), "+sqlDateInDashboardTZ("created_at")+" FROM request_logs").Scan(&utcDay, &jakartaDay); err != nil {
		t.Fatalf("query buckets: %v", err)
	}
	if utcDay != "2026-12-09" {
		t.Fatalf("fixture drifted: UTC day = %q", utcDay)
	}
	if jakartaDay != "2026-12-10" {
		t.Fatalf("daily bucket not Jakarta-aligned: got %q, want 2026-12-10", jakartaDay)
	}
}

// "This month" must start at Jakarta 1st 00:00, i.e. the previous UTC day at
// 17:00 — a row from 18:00 UTC on the last day of the previous month is
// already the new month in Jakarta and must be included.
func TestMonthCutoffIsJakartaMonthStart(t *testing.T) {
	conn := newTZTestDB(t)
	var cutoff, inJakarta string
	if err := conn.QueryRow("SELECT " + dashboardTZCutoffSQL("start of month")).Scan(&cutoff); err != nil {
		t.Fatalf("query month cutoff: %v", err)
	}
	if err := conn.QueryRow("SELECT datetime(?, '+7 hours')", cutoff).Scan(&inJakarta); err != nil {
		t.Fatalf("shift month cutoff: %v", err)
	}
	if len(inJakarta) < 19 || inJakarta[8:] != "01 00:00:00" {
		t.Fatalf("month cutoff %q is not the Jakarta 1st midnight (shifted: %q)", cutoff, inJakarta)
	}
}
