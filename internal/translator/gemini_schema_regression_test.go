package translator

import (
	"encoding/json"
	"os"
	"testing"
)

// Regression fixture captured from the LIVE Hermes request that Google rejected
// with 400 INVALID_ARGUMENT ("Unknown name const ... one_of[1]"). These four
// bfl_flux3_* tool definitions are the real-world shape that broke Antigravity.
func loadHermesConstTools(t *testing.T) []any {
	t.Helper()
	raw, err := os.ReadFile("testdata/hermes_tools_with_const.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var tools []any
	if err := json.Unmarshal(raw, &tools); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	if len(tools) == 0 {
		t.Fatal("fixture is empty")
	}
	return tools
}

func TestHermesToolFixtureActuallyContainsConst(t *testing.T) {
	// Guards the guard: if the fixture were regenerated from a request that no
	// longer has const, the regression test below would pass vacuously.
	tools := loadHermesConstTools(t)
	b, _ := json.Marshal(tools)
	if !containsSub(string(b), `"const"`) {
		t.Fatal("fixture no longer contains const — regression test would be vacuous")
	}
}

func TestHermesToolsSurviveGeminiSanitization(t *testing.T) {
	tools := loadHermesConstTools(t)
	clean := SanitizeGeminiTools(tools)

	b, err := json.Marshal(clean)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(b)

	// Everything Google rejects must be gone.
	for _, banned := range []string{`"const"`, `"patternProperties"`, `"$defs"`, `"examples"`} {
		if containsSub(got, banned) {
			t.Fatalf("%s survived sanitization", banned)
		}
	}

	// The tools must still be usable: same count, same names, and the
	// discriminated choices preserved as enums.
	if len(clean) != len(tools) {
		t.Fatalf("tool count changed: %d -> %d", len(tools), len(clean))
	}
	for i, tool := range clean {
		origName := tools[i].(map[string]any)["function"].(map[string]any)["name"]
		name := tool.(map[string]any)["function"].(map[string]any)["name"]
		if name != origName {
			t.Fatalf("tool %d renamed: %v -> %v", i, origName, name)
		}
	}
	if !containsSub(got, `"enum"`) {
		t.Fatal("const branches should have become enum")
	}
}

func TestHermesToolsThroughGeminiTranslator(t *testing.T) {
	// End-to-end through the same function the Antigravity adapter calls.
	tools := loadHermesConstTools(t)
	req := map[string]any{
		"model":    "gemini-4-hydrogen-sonar",
		"messages": []any{map[string]any{"role": "user", "content": "ping"}},
		"tools":    tools,
	}
	out := OpenAIToGeminiRequest(req)

	wire, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal translated request: %v", err)
	}
	got := string(wire)
	if containsSub(got, `"const"`) {
		t.Fatalf("const reached the Gemini wire payload: %s", got[:800])
	}
	if !containsSub(got, "functionDeclarations") {
		t.Fatal("tools were dropped entirely from the Gemini payload")
	}
}
