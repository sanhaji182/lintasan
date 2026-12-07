package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// createKeyForListTest issues a key through the real handler so the stored shape
// matches production.
func createKeyForListTest(t *testing.T, s *Server, name string, allow []any) string {
	t.Helper()
	body := map[string]any{"action": "create", "name": name}
	if allow != nil {
		body["allowed_models"] = allow
	}
	rec := httptest.NewRecorder()
	s.handleKeysAction(rec, reqWithPath("POST", "/api/keys", body, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("create key: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return fmtSprint(out["id"])
}

func fmtSprint(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func listModelIDs(t *testing.T, s *Server, policy *VirtualKeyPolicy) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	if policy != nil {
		req = req.WithContext(context.WithValue(req.Context(), virtualKeyPolicyCtxKey{}, policy))
	}
	s.handleModels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleModels: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	ids := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		ids = append(ids, fmtSprint(m["id"]))
	}
	return ids
}

// seedCatalogue gives the handler something to advertise.
func seedListCatalogue(t *testing.T, s *Server) {
	t.Helper()
	if _, err := s.db.Conn().Exec(`INSERT INTO connections (id, name, base_url, api_key, format, is_active, priority) VALUES (?,?,?,?,?,1,0)`,
		"conn-list", "list-test", "http://127.0.0.1:1", "k", "openai"); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	for _, id := range []string{"core", "hemat", "kiro", "deepseek/deepseek-v4.1-flash"} {
		if _, err := s.db.Conn().Exec(`INSERT INTO discovered_models (id, connection_id, model_id, owned_by, is_active) VALUES (?,?,?,?,1)`,
			"row-"+id, "conn-list", id, "test"); err != nil {
			t.Fatalf("seed model %s: %v", id, err)
		}
	}
}

// The regression: a key restricted to one model still saw the whole catalogue, so
// clients picked ids that then answered 403.
func TestModelsListRespectsAllowlist(t *testing.T) {
	s := newRESTTestServer(t)
	seedListCatalogue(t, s)

	all := listModelIDs(t, s, nil)
	if len(all) < 4 {
		t.Fatalf("expected the seeded catalogue to be advertised, got %v", all)
	}

	policy := &VirtualKeyPolicy{ID: "k1", AllowedModels: []string{"core"}}
	got := listModelIDs(t, s, policy)
	if len(got) != 1 || got[0] != "core" {
		t.Fatalf("an allowlist of [core] must advertise exactly core, got %v", got)
	}
}

func TestModelsListWildcardAllowlist(t *testing.T) {
	s := newRESTTestServer(t)
	seedListCatalogue(t, s)

	policy := &VirtualKeyPolicy{ID: "k2", AllowedModels: []string{"deepseek/*"}}
	got := listModelIDs(t, s, policy)
	if len(got) != 1 || got[0] != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("prefix pattern must filter the catalogue, got %v", got)
	}
}

// An empty allowlist means "all models permitted" everywhere else in the system,
// so it must NOT empty the catalogue.
func TestModelsListEmptyAllowlistShowsEverything(t *testing.T) {
	s := newRESTTestServer(t)
	seedListCatalogue(t, s)

	all := listModelIDs(t, s, nil)
	empty := listModelIDs(t, s, &VirtualKeyPolicy{ID: "k3"})
	if len(empty) != len(all) {
		t.Fatalf("empty allowlist must not filter: %d vs %d", len(empty), len(all))
	}
}

// Combos are appended after the per-connection rows, so they must be filtered by
// the same rule rather than leaking past it.
func TestModelsListFiltersCombosToo(t *testing.T) {
	s := newRESTTestServer(t)
	seedListCatalogue(t, s)
	s.setJSONSetting("combos", []any{
		map[string]any{"name": "cepat", "entries": []any{}},
		map[string]any{"name": "core", "entries": []any{}},
	})

	policy := &VirtualKeyPolicy{ID: "k4", AllowedModels: []string{"core"}}
	got := listModelIDs(t, s, policy)
	for _, id := range got {
		if id != "core" {
			t.Fatalf("combo %q leaked past the allowlist: %v", id, got)
		}
	}
	if len(got) == 0 {
		t.Fatal("expected at least the allowed combo/model to remain")
	}
}
