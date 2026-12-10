package translator

import (
	"encoding/json"
	"testing"
)

// The exact schema shape Google rejected in production: a oneOf discriminated
// union built from const branches (Hermes tool definitions do this).
func hermesConstUnion() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"oneOf": []any{
					map[string]any{"const": "start"},
					map[string]any{"const": "stop"},
				},
			},
		},
		"required": []any{"action"},
	}
}

func TestSanitizeGeminiSchemaConstBecomesEnum(t *testing.T) {
	out := SanitizeGeminiSchema(hermesConstUnion())

	b, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got := string(b); containsSub(got, `"const"`) {
		t.Fatalf("const survived sanitization: %s", got)
	}

	props := out.(map[string]any)["properties"].(map[string]any)
	action := props["action"].(map[string]any)
	branches := action["oneOf"].([]any)
	if len(branches) != 2 {
		t.Fatalf("expected 2 oneOf branches, got %d", len(branches))
	}
	for i, want := range []string{"start", "stop"} {
		branch := branches[i].(map[string]any)
		enum, ok := branch["enum"].([]any)
		if !ok || len(enum) != 1 {
			t.Fatalf("branch %d: expected enum of 1, got %#v", i, branch["enum"])
		}
		if enum[0] != want {
			t.Fatalf("branch %d: enum[0] = %v, want %v", i, enum[0], want)
		}
		if branch["type"] != "string" {
			t.Fatalf("branch %d: expected inferred type string, got %#v", i, branch["type"])
		}
	}
}

func TestSanitizeGeminiSchemaDropsUnsupported(t *testing.T) {
	in := map[string]any{
		"type":                 "object",
		"patternProperties":    map[string]any{"^x": map[string]any{"type": "string"}},
		"additionalProperties": false,
		"properties": map[string]any{
			"m": map[string]any{
				"type":     "string",
				"examples": []any{"a"},
			},
		},
	}
	out := SanitizeGeminiSchema(in).(map[string]any)

	if _, ok := out["patternProperties"]; ok {
		t.Fatal("patternProperties should be dropped")
	}
	if _, ok := out["additionalProperties"]; !ok {
		t.Fatal("additionalProperties is supported by Gemini and must be kept")
	}
	m := out["properties"].(map[string]any)["m"].(map[string]any)
	if _, ok := m["examples"]; ok {
		t.Fatal("examples should be dropped")
	}
	if m["type"] != "string" {
		t.Fatalf("type lost: %#v", m["type"])
	}
}

func TestSanitizeGeminiSchemaNullableUnion(t *testing.T) {
	in := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"n": map[string]any{"type": []any{"string", "null"}},
			"k": map[string]any{"type": []any{"integer", "null"}},
		},
	}
	props := SanitizeGeminiSchema(in).(map[string]any)["properties"].(map[string]any)

	for _, name := range []string{"n", "k"} {
		p := props[name].(map[string]any)
		if p["nullable"] != true {
			t.Fatalf("%s: expected nullable true, got %#v", name, p["nullable"])
		}
		if _, isSlice := p["type"].([]any); isSlice {
			t.Fatalf("%s: type should be a scalar, got %#v", name, p["type"])
		}
	}
	if props["n"].(map[string]any)["type"] != "string" {
		t.Fatalf("n type = %#v", props["n"].(map[string]any)["type"])
	}
}

func TestSanitizeGeminiSchemaKeepsSupportedKeywords(t *testing.T) {
	in := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"a": map[string]any{"type": "string", "enum": []any{"x", "y"}},
			"b": map[string]any{"anyOf": []any{
				map[string]any{"type": "string"},
				map[string]any{"type": "number"},
			}},
			"c": map[string]any{"type": "string", "format": "date-time", "default": "x"},
			"d": map[string]any{"allOf": []any{map[string]any{"type": "string"}}},
		},
	}
	b, _ := json.Marshal(SanitizeGeminiSchema(in))
	got := string(b)
	for _, want := range []string{`"enum"`, `"anyOf"`, `"format"`, `"default"`, `"allOf"`} {
		if !containsSub(got, want) {
			t.Fatalf("supported keyword %s was dropped: %s", want, got)
		}
	}
}

// Sanitization must not mutate the caller's schema: the same map may be reused
// for a non-Gemini provider in the same process.
func TestSanitizeGeminiSchemaDoesNotMutateInput(t *testing.T) {
	in := hermesConstUnion()
	before, _ := json.Marshal(in)
	_ = SanitizeGeminiSchema(in)
	after, _ := json.Marshal(in)
	if string(before) != string(after) {
		t.Fatalf("input mutated:\nbefore %s\nafter  %s", before, after)
	}
}

func TestSanitizeGeminiToolsWrapsDeclarations(t *testing.T) {
	tools := []any{
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "act",
				"description": "do",
				"parameters":  hermesConstUnion(),
			},
		},
	}
	out := SanitizeGeminiTools(tools)
	if len(out) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(out))
	}
	b, _ := json.Marshal(out)
	if containsSub(string(b), `"const"`) {
		t.Fatalf("const survived: %s", b)
	}

	// The original slice must be untouched.
	orig, _ := json.Marshal(tools)
	if !containsSub(string(orig), `"const"`) {
		t.Fatalf("input tools mutated: %s", orig)
	}
}

// A tool without parameters must not gain an empty schema, which would make
// Gemini validate an argument object that has no fields.
func TestSanitizeGeminiToolsNoParameters(t *testing.T) {
	tools := []any{map[string]any{
		"type":     "function",
		"function": map[string]any{"name": "noargs"},
	}}
	out := SanitizeGeminiTools(tools)
	fn := out[0].(map[string]any)["function"].(map[string]any)
	if _, ok := fn["parameters"]; ok {
		t.Fatalf("parameters must stay absent, got %#v", fn["parameters"])
	}
}

func TestSanitizeGeminiSchemaHandlesNilAndScalars(t *testing.T) {
	if got := SanitizeGeminiSchema(nil); got != nil {
		t.Fatalf("nil should stay nil, got %#v", got)
	}
	if got := SanitizeGeminiSchema("x"); got != "x" {
		t.Fatalf("scalar should pass through, got %#v", got)
	}
}

func containsSub(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
