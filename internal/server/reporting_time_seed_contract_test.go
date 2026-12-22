package server

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestRequestLogsFixturesSeedUTC is a structural guard, not a behavioural one.
//
// request_logs.created_at has a UTC storage contract: the only production
// writer (proxy.go) inserts `datetime('now')`, and reporting_time.go buckets
// with `date(created_at, '+7 hours')`. A test that seeds the column with
// `datetime('now', 'localtime')` therefore writes a point 7 hours in the future
// on a WIB host. Whenever that prefix crosses Jakarta midnight - 10:00-16:59 UTC,
// i.e. most of the working day - the 7-day bucket query misses the row and any
// assertion like "expected at least one non-zero requestVolume entry" fails.
//
// That failure mode is time-of-day dependent, so it hides for ~17 hours a day
// and reappears in the evening. It has been misread as a handleStats bug at
// least once. A behavioural assertion cannot catch it cheaply (it depends on the
// wall clock), so instead this test forbids the offending fixture shape outright.
//
// If a future test genuinely needs a local-time timestamp for a *different*
// column (audit_events, oauth accounts, ...), seed that column - this guard only
// inspects INSERTs that target request_logs.
func TestRequestLogsFixturesSeedUTC(t *testing.T) {
	matches, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatalf("glob test files: %v", err)
	}
	if len(matches) == 0 {
		t.Fatal("no test files found - guard would silently pass")
	}

	insertStart := regexp.MustCompile(`(?i)INSERT\s+INTO\s+request_logs\b`)
	// A statement ends at the closing backtick of its Go string literal or when
	// the next SQL statement begins. Without this the match window runs into
	// unrelated statements further down the file and reports false positives.
	statementEnd := regexp.MustCompile("(?i)`|INSERT\\s+INTO|UPDATE\\s+|SELECT\\s+")

	for _, name := range matches {
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		text := string(body)
		for _, start := range insertStart.FindAllStringIndex(text, -1) {
			rest := text[start[1]:]
			if end := statementEnd.FindStringIndex(rest); end != nil {
				rest = rest[:end[0]]
			}
			if !strings.Contains(strings.ToLower(rest), "localtime") {
				continue
			}
			line := 1 + strings.Count(text[:start[0]], "\n")
			t.Errorf("%s:%d seeds request_logs with a 'localtime' value.\n"+
				"created_at must be UTC (use datetime('now')); seeding localtime "+
				"shifts the row +7h and makes the 7-day dashboard buckets miss it "+
				"between 10:00-16:59 UTC.", name, line)
		}
	}
}
