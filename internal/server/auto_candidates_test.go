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

// ─── Contract: the single-model defect is GONE ──────────────────────────────

// TestBuildAutoProviders_AllModelsPerConnection_Baseline replaces the former
// characterization test.
//
// HISTORY: this test used to assert the DEFECT — "1 connection with 3 models
// yields 1 provider, the alphabetically first model". It was written to fail
// loudly the moment the selection logic changed, with an instruction to replace
// it rather than loosen it. Task 5 is that change, so the same shape now asserts
// the fixed contract: 3 models in, 3 providers out, and the order is by
// smartness rather than alphabet.
//
// It also pins the property the old map could not express: provider IDs are
// per-(connection, model), so the three providers are DISTINCT keys. With a bare
// connection id they would collide and two models would be unreachable.
func TestBuildAutoProviders_AllModelsPerConnection_Baseline(t *testing.T) {
	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	seedAutoConn(t, s, "conn-baruna", "deepseek-4.1-flash-1m", "gpt-6.2-sol", "glm-5.4")

	providers, connByID, modelByID := s.proxy.buildAutoProviders()

	if len(providers) != 3 {
		t.Fatalf("got %d providers for a 1-connection/3-model setup, want 3 (one per selected model); got %v",
			len(providers), providerModels(providers))
	}

	// Deterministic ranking: gpt-6.2-sol is the smartest by name, so it must lead.
	if providers[0].Model != "gpt-6.2-sol" {
		t.Fatalf("top provider model = %q, want gpt-6.2-sol (highest smartness score); order = %v",
			providers[0].Model, providerModels(providers))
	}

	// Distinct composite identities — with a bare connection id these three
	// providers would share one map key and two models would be unreachable.
	seen := map[string]bool{}
	for _, pr := range providers {
		if pr.ID == "" {
			t.Fatal("provider has empty ID")
		}
		if seen[pr.ID] {
			t.Fatalf("duplicate provider ID %q — connection+model identity is not unique", pr.ID)
		}
		seen[pr.ID] = true
		if pr.ConnectionID != "conn-baruna" {
			t.Fatalf("provider %q ConnectionID = %q, want conn-baruna", pr.ID, pr.ConnectionID)
		}
		if got := modelByID[pr.ID]; got != pr.Model {
			t.Fatalf("modelByID[%q] = %q, want %q", pr.ID, got, pr.Model)
		}
		if connByID[pr.ID] == nil {
			t.Fatalf("connByID[%q] missing", pr.ID)
		}
	}
	// A connection with several models must NOT get a bare-id alias: that would
	// resolve to "whichever model happened to be written last".
	if _, ok := modelByID["conn-baruna"]; ok {
		t.Fatal("ambiguous bare connection id registered while the connection has 3 models")
	}
}

// ─── Target contract (RED — Task 5 makes these GREEN) ───────────────────────

// TestAutoCandidates_AllSelectedModelsAreConsidered is the RED test.
//
// Three active models on ONE connection must produce three routing candidates.
// Today it produces one, so this fails with
//
//	"got 1 candidates, want 3"
//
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
