package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// createKeyForTest issues a dashboard key through the real action handler so the
// stored shape matches production (key + key_hash + created_at).
func createKeyForTest(t *testing.T, s *Server, body map[string]any) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleKeysAction(rec, reqWithPath("POST", "/api/keys", body, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("create key: got %d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode created key: %v", err)
	}
	return out
}

// storedKey finds a key row by id in the settings-backed store.
func storedKey(t *testing.T, s *Server, id string) map[string]any {
	t.Helper()
	for _, item := range asSlice(s.getJSONSetting("api_keys", []any{})) {
		m := asMap(item)
		if fmt.Sprint(m["id"]) == id {
			return m
		}
	}
	t.Fatalf("key %s not found in store", id)
	return nil
}

// The whole point of a separate PATCH is that editing policy must not rotate the
// secret: every client already holding the key would break, and the operator has
// no way to learn the new plaintext (it is shown once, at creation).
func TestKeyPatchDoesNotRotateSecret(t *testing.T) {
	s := newRESTTestServer(t)
	created := createKeyForTest(t, s, map[string]any{"action": "create", "name": "ci"})
	id := fmt.Sprint(created["id"])
	secretBefore := fmt.Sprint(storedKey(t, s, id)["key"])
	hashBefore := fmt.Sprint(storedKey(t, s, id)["key_hash"])

	rec := httptest.NewRecorder()
	s.handleKeyPatch(rec, reqWithPath("PATCH", "/api/keys/"+id, map[string]any{
		"allowed_models": []any{"core", "hemat"},
	}, map[string]string{"id": id}))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: got %d body=%s", rec.Code, rec.Body.String())
	}

	after := storedKey(t, s, id)
	if got := fmt.Sprint(after["key"]); got != secretBefore {
		t.Errorf("secret rotated by a policy edit: %q -> %q", secretBefore, got)
	}
	if got := fmt.Sprint(after["key_hash"]); got != hashBefore {
		t.Errorf("key_hash rotated by a policy edit: %q -> %q", hashBefore, got)
	}
	got, _ := after["allowed_models"].([]any)
	if len(got) != 2 || got[0] != "core" || got[1] != "hemat" {
		t.Errorf("allowed_models not persisted, got %#v", after["allowed_models"])
	}
}

// Clearing the list must return the key to "all models permitted", which is the
// documented meaning of an empty list in VirtualKeyPolicy.AllowsModel.
func TestKeyPatchClearsAllowlistWithEmptyList(t *testing.T) {
	s := newRESTTestServer(t)
	created := createKeyForTest(t, s, map[string]any{
		"action": "create", "name": "scoped", "allowed_models": []any{"core"},
	})
	id := fmt.Sprint(created["id"])

	rec := httptest.NewRecorder()
	s.handleKeyPatch(rec, reqWithPath("PATCH", "/api/keys/"+id, map[string]any{
		"allowed_models": []any{},
	}, map[string]string{"id": id}))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: got %d body=%s", rec.Code, rec.Body.String())
	}
	got, _ := storedKey(t, s, id)["allowed_models"].([]any)
	if len(got) != 0 {
		t.Errorf("empty list must clear the allowlist, got %#v", got)
	}

	policy := parseVirtualKeyPolicy(storedKey(t, s, id))
	if !policy.AllowsModel("anything-at-all") {
		t.Error("cleared allowlist must permit every model")
	}
}

func TestKeyPatchRejectsMalformedAllowedModels(t *testing.T) {
	s := newRESTTestServer(t)
	created := createKeyForTest(t, s, map[string]any{"action": "create", "name": "bad"})
	id := fmt.Sprint(created["id"])

	for _, bad := range []any{"core", 42, map[string]any{"core": true}} {
		rec := httptest.NewRecorder()
		s.handleKeyPatch(rec, reqWithPath("PATCH", "/api/keys/"+id, map[string]any{
			"allowed_models": bad,
		}, map[string]string{"id": id}))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("allowed_models=%#v: got %d, want 400 (body=%s)", bad, rec.Code, rec.Body.String())
			continue
		}
		if !strings.Contains(rec.Body.String(), "allowed_models") {
			t.Errorf("error must name the field, got %s", rec.Body.String())
		}
	}
}

func TestKeyPatchRejectsBadExpiryAndUnknownID(t *testing.T) {
	s := newRESTTestServer(t)
	created := createKeyForTest(t, s, map[string]any{"action": "create", "name": "exp"})
	id := fmt.Sprint(created["id"])

	rec := httptest.NewRecorder()
	s.handleKeyPatch(rec, reqWithPath("PATCH", "/api/keys/"+id, map[string]any{
		"expires_at": "next tuesday",
	}, map[string]string{"id": id}))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad expiry: got %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handleKeyPatch(rec, reqWithPath("PATCH", "/api/keys/nope", map[string]any{
		"allowed_models": []any{"core"},
	}, map[string]string{"id": "nope"}))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown id: got %d, want 404", rec.Code)
	}
}

// Immutable fields must be ignored even if a client sends them: letting PATCH
// rewrite key or key_hash would defeat the point of hashing.
func TestKeyPatchIgnoresImmutableFields(t *testing.T) {
	s := newRESTTestServer(t)
	created := createKeyForTest(t, s, map[string]any{"action": "create", "name": "immutable"})
	id := fmt.Sprint(created["id"])
	before := storedKey(t, s, id)
	secret, hash, createdAt := fmt.Sprint(before["key"]), fmt.Sprint(before["key_hash"]), fmt.Sprint(before["created_at"])

	rec := httptest.NewRecorder()
	s.handleKeyPatch(rec, reqWithPath("PATCH", "/api/keys/"+id, map[string]any{
		"key": "sk-lintasan-attacker", "key_hash": "deadbeef", "created_at": "1999-01-01T00:00:00Z",
		"name": "renamed",
	}, map[string]string{"id": id}))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: got %d body=%s", rec.Code, rec.Body.String())
	}
	after := storedKey(t, s, id)
	if fmt.Sprint(after["key"]) != secret || fmt.Sprint(after["key_hash"]) != hash || fmt.Sprint(after["created_at"]) != createdAt {
		t.Errorf("immutable fields were modified: %#v", after)
	}
	if fmt.Sprint(after["name"]) != "renamed" {
		t.Errorf("name should be editable, got %q", after["name"])
	}
}

// End-to-end through the enforcement function: the list saved by PATCH is what
// decides a 403 in proxy.go.
func TestKeyPatchPolicyDrivesAllowsModel(t *testing.T) {
	s := newRESTTestServer(t)
	created := createKeyForTest(t, s, map[string]any{"action": "create", "name": "e2e"})
	id := fmt.Sprint(created["id"])

	rec := httptest.NewRecorder()
	s.handleKeyPatch(rec, reqWithPath("PATCH", "/api/keys/"+id, map[string]any{
		"allowed_models": []any{"core", "gpt-4*"},
	}, map[string]string{"id": id}))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: got %d", rec.Code)
	}

	policy := parseVirtualKeyPolicy(storedKey(t, s, id))
	for model, want := range map[string]bool{
		"core":             true,
		"gpt-4o":           true,
		"gpt-4o-mini":      true,
		"hemera":           false,
		"anthropic/claude": false,
	} {
		if got := policy.AllowsModel(model); got != want {
			t.Errorf("AllowsModel(%q) = %v, want %v", model, got, want)
		}
	}
}
