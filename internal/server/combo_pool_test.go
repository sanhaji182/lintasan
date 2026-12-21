package server

import (
	"testing"
)

// seedPoolFixture inserts one openai connection "baruna" with the given models
// plus a second connection "other" that must never be reached by a scoped pool.
func seedPoolFixture(t *testing.T, s *Server, models []string) {
	t.Helper()
	if _, err := s.db.Conn().Exec(`INSERT INTO connections(id,name,base_url,api_key,format,chat_path,is_active,priority,provider_kind)
		VALUES('baruna','Baruna','https://baruna.dev/v1','k','openai','/chat/completions',1,10,'llm')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Conn().Exec(`INSERT INTO connections(id,name,base_url,api_key,format,chat_path,is_active,priority,provider_kind)
		VALUES('other','Other','https://other.example/v1','k','openai','/chat/completions',1,5,'llm')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Conn().Exec(`INSERT INTO discovered_models(id,connection_id,model_id,is_active)
		VALUES('mo','other','other-model',1)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		if _, err := s.db.Conn().Exec(`INSERT INTO discovered_models(id,connection_id,model_id,is_active,price_factor)
			VALUES(?, 'baruna', ?, 1, 1.0)`, "m-"+m, m); err != nil {
			t.Fatal(err)
		}
	}
}

func poolComboJSON(model string) string {
	return `[{"name":"core","strategy":"priority","entries":[` +
		`{"model":"` + model + `","provider_id":"provider:openai:https://baruna.dev/v1/chat/completions"}]}]`
}

func TestPoolEntryExpandsOnlySelectedModelsOfItsProvider(t *testing.T) {
	s := newRESTTestServer(t)
	seedPoolFixture(t, s, []string{"alpha", "beta", "gamma"})

	if err := s.proxy.cmb.LoadFromSettings(poolComboJSON("*")); err != nil {
		t.Fatal(err)
	}

	// Operator narrowed the provider to two of its three models.
	if _, err := s.proxy.ReplaceEnabledModelPrefs("baruna", []string{"alpha", "gamma"}); err != nil {
		t.Fatal(err)
	}

	got, model, ok := s.proxy.resolveCombo("core")
	if !ok || len(got) == 0 {
		t.Fatalf("resolveCombo() = (%v,%q,%v)", got, model, ok)
	}
	if model == "" || model == "*" {
		t.Fatalf("resolved model must be a concrete model id, got %q", model)
	}
	seen := map[string]bool{}
	for _, c := range got {
		if c.ID != "baruna" {
			t.Fatalf("pool leaked to connection %q", c.ID)
		}
		if c.TargetModel == "beta" {
			t.Fatal("disabled model 'beta' was expanded: selection is not the allowlist")
		}
		if c.TargetModel == "other-model" {
			t.Fatal("pool leaked another provider's model")
		}
		if seen[c.TargetModel] {
			t.Fatalf("duplicate candidate %q", c.TargetModel)
		}
		seen[c.TargetModel] = true
	}
	if len(seen) != 2 || !seen["alpha"] || !seen["gamma"] {
		t.Fatalf("expanded set = %v, want {alpha,gamma}", seen)
	}
}

func TestPoolEntryWithoutSelectionTakesAllActiveModels(t *testing.T) {
	s := newRESTTestServer(t)
	seedPoolFixture(t, s, []string{"alpha", "beta"})
	if err := s.proxy.cmb.LoadFromSettings(poolComboJSON("*")); err != nil {
		t.Fatal(err)
	}
	got, _, ok := s.proxy.resolveCombo("core")
	if !ok || len(got) != 2 {
		t.Fatalf("got %d candidates (ok=%v), want 2", len(got), ok)
	}
}

func TestPoolEntrySurvivesDeadPinnedEntryBeforeIt(t *testing.T) {
	s := newRESTTestServer(t)
	seedPoolFixture(t, s, []string{"alpha", "beta"})
	comboJSON := `[{"name":"core","strategy":"priority","entries":[` +
		`{"model":"deepseek-v4-1-flash-1017","provider_id":"provider:openai:https://baruna.dev/v1/chat/completions"},` +
		`{"model":"*","provider_id":"provider:openai:https://baruna.dev/v1/chat/completions"}]}]`
	if err := s.proxy.cmb.LoadFromSettings(comboJSON); err != nil {
		t.Fatal(err)
	}
	// The pinned name no longer exists upstream, so the pool entry must be the
	// one that still produces candidates.
	got, model, ok := s.proxy.resolveCombo("core")
	if !ok || len(got) != 2 {
		t.Fatalf("got %d candidates (ok=%v), want the 2 pooled models", len(got), ok)
	}
	if model == "deepseek-v4-1-flash-1017" {
		t.Fatal("resolved model must come from a live candidate, not the retired pin")
	}
}

func TestPoolEntrySkipsUnscopedWildcard(t *testing.T) {
	s := newRESTTestServer(t)
	seedPoolFixture(t, s, []string{"alpha"})
	comboJSON := `[{"name":"wide","strategy":"priority","entries":[{"model":"*"}]}]`
	if err := s.proxy.cmb.LoadFromSettings(comboJSON); err != nil {
		t.Fatal(err)
	}
	got, _, ok := s.proxy.resolveCombo("wide")
	if ok || len(got) != 0 {
		t.Fatalf("unscoped \"*\" must not widen to the whole fleet, got %d candidates", len(got))
	}
}
