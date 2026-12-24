package server

import (
	"testing"
)

// TestMatchModelGlob covers the matcher directly. The `/` cases matter: a
// pref pattern like `deepseek*` must match a slash-containing model id, which is
// why path.Match/filepath.Match cannot be used here.
func TestMatchModelGlob(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		// literals
		{"deepseek-v4.1-flash", "deepseek-v4.1-flash", true},
		{"deepseek-v4.1-flash", "deepseek-v4.1-flash-1214", false},

		// star: any run, including empty and including '/'
		{"*", "anything-at-all", true},
		{"*", "deepseek/deepseek-v4.1-flash", true},
		{"deepseek*", "deepseek-v4.1-flash", true},
		{"deepseek*", "deepseek/deepseek-v4.1-flash", true},
		{"deepseek*", "glm-5.4", false},
		{"*-flash", "deepseek-v4.1-flash", true},
		{"*-flash", "deepseek-4.1-flash-1m", false},
		{"*flash*", "deepseek-v4.1-flash-1214", true},
		{"a*b*c", "aXXbYYc", true},
		{"a*b*c", "aXXbYY", false},
		{"*a*a*a*", "aaaa", true},
		{"*a*a*a*", "aa", false},

		// question mark: exactly one byte
		{"deepseek-v?.1-flash", "deepseek-v4.1-flash", true},
		{"deepseek-v?.1-flash", "deepseek-v44.1-flash", false},
		{"???", "abc", true},
		{"???", "ab", false},

		// case sensitivity is deliberate
		{"DeepSeek*", "deepseek-v4", false},

		// degenerate
		{"", "", true},
		{"", "x", false},
	}

	for _, c := range cases {
		if got := matchModelGlob(c.pattern, c.name); got != c.want {
			t.Errorf("matchModelGlob(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}

// TestIsModelPattern verifies that ordinary ids are never mistaken for patterns.
// A false positive here would turn a real model id into a matcher and silently
// widen the operator's selection.
func TestIsModelPattern(t *testing.T) {
	for _, id := range []string{
		"deepseek-v4.1-flash", "gpt-4o", "deepseek/deepseek-v4.1-flash", "",
	} {
		if isModelPattern(id) {
			t.Errorf("isModelPattern(%q) = true, want false", id)
		}
	}
	for _, id := range []string{"*", "deepseek*", "*-flash", "v?", "a*b?c"} {
		if !isModelPattern(id) {
			t.Errorf("isModelPattern(%q) = false, want true", id)
		}
	}
}

// TestSelectedModels_PatternSurvivesRename is the regression test for the
// actual problem: an upstream renames its catalogue, and the operator's
// selection must keep working without a routing edit.
//
// A literal pref list goes inert on rename (that is what happened with Baruna's
// 4 pinned entries). A pattern pref keeps selecting the same FAMILY under the
// new names.
func TestSelectedModels_PatternSurvivesRename(t *testing.T) {
	s, _ := newTestServer(t, nil)
	conn := "conn-pattern"

	seedPrefsConn(t, s, conn, "deepseek-v4.1-flash", "deepseek-v4.1-flash-1214", "glm-5.4")

	// Operator allows the deepseek flash family, not glm.
	if _, err := s.proxy.ReplaceEnabledModelPrefs(conn, []string{"deepseek*-flash*"}); err != nil {
		t.Fatalf("store pattern pref: %v", err)
	}

	got := modelIDsOf(s.proxy.selectedModelsFor(conn))
	want := []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-1214"}
	assertSameSet(t, "pattern selection", got, want)

	// Upstream renames: the two flash models become new names, glm stays.
	if _, err := s.db.Conn().Exec(
		`DELETE FROM discovered_models WHERE connection_id = ?`, conn); err != nil {
		t.Fatalf("clear models: %v", err)
	}
	for _, m := range []string{"deepseek-v5-flash", "deepseek-v5-flash-1m", "glm-6.0"} {
		seedModel(t, s, conn, m)
	}

	got = modelIDsOf(s.proxy.selectedModelsFor(conn))
	want = []string{"deepseek-v5-flash", "deepseek-v5-flash-1m"}
	assertSameSet(t, "pattern selection after upstream rename", got, want)
}

// TestSelectedModels_LiteralPrefsGoInertOnRename documents the OLD behaviour, so
// the reason patterns exist is pinned in a test rather than only in a comment.
func TestSelectedModels_LiteralPrefsGoInertOnRename(t *testing.T) {
	s, _ := newTestServer(t, nil)
	conn := "conn-literal"

	seedPrefsConn(t, s, conn, "old-flash")
	if _, err := s.proxy.ReplaceEnabledModelPrefs(conn, []string{"old-flash"}); err != nil {
		t.Fatalf("store literal pref: %v", err)
	}
	assertSameSet(t, "literal selection", modelIDsOf(s.proxy.selectedModelsFor(conn)), []string{"old-flash"})

	// Rename: the literal no longer matches anything.
	if _, err := s.db.Conn().Exec(`DELETE FROM discovered_models WHERE connection_id = ?`, conn); err != nil {
		t.Fatalf("clear models: %v", err)
	}
	seedModel(t, s, conn, "new-flash")

	got := modelIDsOf(s.proxy.selectedModelsFor(conn))
	if len(got) != 0 {
		t.Fatalf("literal pref should select nothing after rename, got %v", got)
	}
}

// TestSelectedModels_PatternAndLiteralCombine verifies both kinds contribute.
func TestSelectedModels_PatternAndLiteralCombine(t *testing.T) {
	s, _ := newTestServer(t, nil)
	conn := "conn-mixed"
	seedPrefsConn(t, s, conn, "deepseek-v4-flash", "glm-5.4", "step-3.7-flash")

	if _, err := s.proxy.ReplaceEnabledModelPrefs(conn, []string{"deepseek*", "glm-5.4"}); err != nil {
		t.Fatalf("store prefs: %v", err)
	}
	got := modelIDsOf(s.proxy.selectedModelsFor(conn))
	assertSameSet(t, "mixed selection", got, []string{"deepseek-v4-flash", "glm-5.4"})
}

// TestSelectedModels_PatternRespectsUpstreamActiveFlag: a pattern must not
// resurrect a model the upstream marked inactive.
func TestSelectedModels_PatternRespectsUpstreamActiveFlag(t *testing.T) {
	s, _ := newTestServer(t, nil)
	conn := "conn-active-flag"
	seedPrefsConn(t, s, conn, "deepseek-v4-flash", "deepseek-dead-flash")

	if _, err := s.db.Conn().Exec(
		`UPDATE discovered_models SET is_active = 0 WHERE connection_id = ? AND model_id = ?`,
		conn, "deepseek-dead-flash"); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	if _, err := s.proxy.ReplaceEnabledModelPrefs(conn, []string{"deepseek*"}); err != nil {
		t.Fatalf("store pattern: %v", err)
	}

	got := modelIDsOf(s.proxy.selectedModelsFor(conn))
	assertSameSet(t, "pattern must not revive inactive models", got, []string{"deepseek-v4-flash"})
}

// TestModelPrefsDrift_PatternMatchingNothingIsMissing: a pattern that matches
// no live model is genuine drift and must be reported, otherwise the operator
// believes a dead allowlist is in force.
func TestModelPrefsDrift_PatternMatchingNothingIsMissing(t *testing.T) {
	s, _ := newTestServer(t, nil)
	conn := "conn-drift"
	seedPrefsConn(t, s, conn, "glm-5.4")

	if _, err := s.proxy.ReplaceEnabledModelPrefs(conn, []string{"gone*"}); err != nil {
		// ReplaceEnabledModelPrefs does not validate against discovered models;
		// that is the HTTP handler's job. Storing directly is fine here.
		t.Fatalf("store pattern: %v", err)
	}

	drift := s.proxy.ModelPrefsDriftFor(conn)
	if len(drift.Missing) != 1 || drift.Missing[0] != "gone*" {
		t.Fatalf("drift.Missing = %v, want [gone*]", drift.Missing)
	}
}

// TestModelPrefsDrift_PatternCoveringModelsIsNotMissing: the inverse — a healthy
// pattern must not be reported as drift, and the models it covers must not be
// reported as "new".
func TestModelPrefsDrift_PatternCoveringModelsIsNotMissing(t *testing.T) {
	s, _ := newTestServer(t, nil)
	conn := "conn-drift-ok"
	seedPrefsConn(t, s, conn, "deepseek-v4-flash", "deepseek-v4-flash-1m")

	if _, err := s.proxy.ReplaceEnabledModelPrefs(conn, []string{"deepseek*-flash*"}); err != nil {
		t.Fatalf("store pattern: %v", err)
	}

	drift := s.proxy.ModelPrefsDriftFor(conn)
	if len(drift.Missing) != 0 {
		t.Fatalf("drift.Missing = %v, want none", drift.Missing)
	}
	if len(drift.New) != 0 {
		t.Fatalf("drift.New = %v, want none (both covered by the pattern)", drift.New)
	}
}

// ---- helpers ----
//
// seedPrefsConn / modelIDsOf already exist in model_prefs_store_test.go and are
// reused here on purpose: a second copy would drift and quietly test a different
// schema than the production store.

func assertSameSet(t *testing.T, label string, got, want []string) {
	t.Helper()
	g := map[string]bool{}
	for _, id := range got {
		g[id] = true
	}
	w := map[string]bool{}
	for _, id := range want {
		w[id] = true
	}
	if len(g) != len(w) {
		t.Fatalf("%s: got %v, want %v", label, got, want)
	}
	for id := range w {
		if !g[id] {
			t.Fatalf("%s: got %v, want %v (missing %s)", label, got, want, id)
		}
	}
	for id := range g {
		if !w[id] {
			t.Fatalf("%s: got %v, want %v (unexpected %s)", label, got, want, id)
		}
	}
}
