package server

import (
	"testing"

	"github.com/sanhaji182/lintasan-go/internal/combo"
	"github.com/sanhaji182/lintasan-go/internal/config"
)

// ─────────────────────────────────────────────────────────────────────────────
// Task 0 — baseline for the "one model per connection" defect.
//
// THE DEFECT, in one line of SQL (proxy.go buildAutoProviders):
//
//	(SELECT m.model_id FROM discovered_models m
//	  WHERE m.connection_id = c.id AND m.is_active = 1
//	  ORDER BY m.model_id LIMIT 1) AS model_id
//
// `LIMIT 1` means a connection contributes exactly ONE model to auto-routing,
// and the one it contributes is alphabetically first — not the best, not the
// healthiest, not the one the user chose. A provider advertising 28 models
// (Baruna in production) is represented by one string starting with
// "deepseek-…", so `auto` can only ever send that model upstream.
//
// This file holds two kinds of test, on purpose:
//
//   - TestBuildAutoProviders_OnlyOneModelPerConnection_Baseline
//     CHARACTERIZATION. Asserts today's behaviour and PASSES. Its job is to
//     fail loudly the moment someone changes the selection logic, so the
//     behaviour shift is deliberate and visible in a diff instead of silent.
//
//   - TestAutoCandidates_* — the TARGET contract. These are RED today and go
//     GREEN in Task 5, which replaces the single-model subquery with one
//     candidate per selected model. They are committed red because that is the
//     point of a red-first task: the failing test is the specification.
//
// STATUS AT TIME OF WRITING (branch feat/model-selection-smart-auto):
//   Baseline   → PASS (documents the bug)
//   AutoCandidates → FAIL (asserts the fix; Task 5 owns turning this green)
// ─────────────────────────────────────────────────────────────────────────────

const autoCandidatesMasterKey = "test-master-key-auto-candidates-1234567890"

// seedAutoConn inserts one connection with the given models, all active.
// seedConn/seedModel are the package's existing helpers (nonchat_routing_test.go)
// — reused deliberately rather than reinvented.
func seedAutoConn(t *testing.T, s *Server, connID string, models ...string) {
	t.Helper()
	seedConn(t, s, connID, "https://"+connID+".test/v1", "/v1/chat/completions", 10)
	for _, m := range models {
		seedModel(t, s, connID, m)
	}
}

// ─── Characterization: today one connection yields one provider ─────────────

// TestBuildAutoProviders_OnlyOneModelPerConnection_Baseline locks in the current
// defective behaviour. It is SUPPOSED to pass right now.
//
// If this test starts failing, someone changed the selection semantics — which
// is exactly what Task 5 does. When that lands, replace this test with the new
// contract rather than "fixing" it to match, or the regression it documents
// becomes invisible again.
func TestBuildAutoProviders_OnlyOneModelPerConnection_Baseline(t *testing.T) {
	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	seedAutoConn(t, s, "conn-baruna", "deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4")

	providers, _, modelByID := s.proxy.buildAutoProviders()

	if len(providers) != 1 {
		t.Fatalf("baseline assumption broken: %d providers for a 1-connection/3-model setup, want 1. "+
			"If this changed, the single-model defect was fixed — update this characterization test "+
			"to the new contract instead of loosening it.", len(providers))
	}
	if got := modelByID["conn-baruna"]; got != "deepseek-4.1-flash-1m" {
		t.Fatalf("baseline model = %q, want %q (alphabetically first, NOT the best)", got, "deepseek-4.1-flash-1m")
	}
	// The map is keyed by connection ID alone, which is why a second model has
	// nowhere to live even in principle: modelByID[conn] holds one string.
	if got := providers[0].Model; got != "deepseek-4.1-flash-1m" {
		t.Fatalf("provider model = %q, want the same single alphabetically-first model", got)
	}
}

// ─── Target contract (RED — Task 5 makes these GREEN) ───────────────────────

// TestAutoCandidates_AllSelectedModelsAreConsidered is the RED test.
//
// Three active models on ONE connection must produce three routing candidates.
// Today it produces one, so this fails with
//   "got 1 candidates, want 3"
// which is the defect stated as an assertion.
//
// It deliberately does NOT prescribe a new type name (autoCandidate vs
// combo.Provider) — it asserts the observable contract Task 5 must satisfy:
// every selected model on a healthy connection is reachable by auto-routing.
func TestAutoCandidates_AllSelectedModelsAreConsidered(t *testing.T) {
	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	seedAutoConn(t, s, "conn-baruna", "deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4")

	providers, _, _ := s.proxy.buildAutoProviders()

	if len(providers) != 3 {
		t.Fatalf("RED: got %d candidate(s) for 1 connection with 3 active models, want 3 — "+
			"buildAutoProviders collapses every connection to a single model "+
			"(ORDER BY model_id LIMIT 1), so two of the three selected models can never be used "+
			"by auto-routing. Got: %v", len(providers), providerModels(providers))
	}

	seen := map[string]bool{}
	for _, pr := range providers {
		seen[pr.Model] = true
	}
	for _, want := range []string{"deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4"} {
		if !seen[want] {
			t.Fatalf("model %q missing from candidates %v", want, providerModels(providers))
		}
	}
}

// TestAutoCandidates_DisabledPrefIsExcluded: an explicitly disabled model must
// not be a candidate, while the rest of the connection keeps working.
//
// RED today for the opposite reason: the disabled model may or may not be the
// alphabetically-first one, and the model that was NOT disabled cannot appear
// because only one slot exists. The assertion that catches both is "candidates
// == exactly the enabled set".
func TestAutoCandidates_DisabledPrefIsExcluded(t *testing.T) {
	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	seedAutoConn(t, s, "conn-baruna", "deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4")

	// User disables the two they do not want, keeping gpt-6.2-sol.
	if _, err := s.proxy.ReplaceEnabledModelPrefs("conn-baruna", []string{"gpt-6.2-sol"}); err != nil {
		t.Fatalf("set prefs: %v", err)
	}

	providers, _, _ := s.proxy.buildAutoProviders()

	if len(providers) != 1 {
		t.Fatalf("RED: got %d candidates %v, want exactly 1 (the enabled model)",
			len(providers), providerModels(providers))
	}
	if providers[0].Model != "gpt-6.2-sol" {
		t.Fatalf("candidate model = %q, want gpt-6.2-sol — the user's selection is not consulted "+
			"by buildAutoProviders at all", providers[0].Model)
	}
}

// providerModels flattens provider model names for failure messages.
func providerModels(ps []combo.Provider) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Model
	}
	return out
}
