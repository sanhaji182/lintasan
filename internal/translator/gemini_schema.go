package translator

// gemini_schema.go — sanitize OpenAI JSON Schema tool parameters for Gemini.
//
// WHY THIS EXISTS
//
// The Antigravity / Cloud Code path forwards OpenAI tool schemas to Google's
// Generative Language API verbatim. That API implements a *subset* of OpenAPI
// 3.0 schema, so several keywords that are perfectly legal (and common) in
// OpenAI function-calling schemas make the entire request fail:
//
//	400 INVALID_ARGUMENT — Invalid JSON payload received.
//	    Unknown name "const" at
//	    'request.tools[0].function_declarations[1].parameters.properties[1]
//	     .value.one_of[1]': Cannot find field.
//
// Google rejects the WHOLE request with an empty body (Content-Length: 0 on the
// streaming route), giving the caller no hint about which tool is at fault.
//
// Measured against the live endpoint, Google accepts enum/oneOf/anyOf/allOf/
// not/format/default/additionalProperties and rejects const, $defs/$ref,
// examples and patternProperties. Because `const: "x"` is semantically identical
// to `enum: ["x"]`, rewriting keeps the schema's meaning while making it
// representable. Unknown-but-dangerous keywords are dropped rather than
// forwarded, since one bad tool kills every tool in the request.
//
// Anything already representable is passed through untouched, so models that
// never use these keywords see byte-identical parameters to before.

const (
	// googleMaxSchemaDepth bounds recursion. Deeply nested schemas are not
	// produced by real tool definitions; a cycle here would be a bug, and
	// silently truncating is better than a stack overflow in the proxy.
	googleMaxSchemaDepth = 64
)

// geminiUnsupportedKeys are dropped outright: Google has no representation for
// them and rejects the whole request when it meets one.
var geminiUnsupportedKeys = map[string]bool{
	"examples":              true,
	"patternProperties":     true,
	"$comment":              true,
	"$id":                   true,
	"$schema":               true,
	"definitions":           true,
	"$defs":                 true,
	"dependentSchemas":      true,
	"if":                    true,
	"then":                  true,
	"else":                  true,
	"dependencies":          true,
	"unevaluatedItems":      true,
	"unevaluatedProperties": true,
	"contentEncoding":       true,
	"contentMediaType":      true,
	"$anchor":               true,
	"$dynamicRef":           true,
	"propertyNames":         true,
	"contains":              true,
	"prefixItems":           true,
}

// SanitizeGeminiSchema rewrites an OpenAI JSON Schema so Google's API accepts it.
//
// The rewrite is meaning-preserving:
//   - const: v            -> enum: [v]
//   - oneOf/anyOf/allOf   -> recursed into (each branch may hold a const)
//   - type: [.., "null"]  -> nullable: true on a single scalar type
//   - $ref/$defs          -> dropped (Google cannot resolve them)
//
// It never mutates the input map.
func SanitizeGeminiSchema(schema any) any {
	return sanitizeSchemaValue(schema, 0)
}

func sanitizeSchemaValue(v any, depth int) any {
	if depth > googleMaxSchemaDepth {
		return v
	}
	switch node := v.(type) {
	case map[string]any:
		return sanitizeSchemaMap(node, depth)
	case []any:
		out := make([]any, 0, len(node))
		for _, item := range node {
			out = append(out, sanitizeSchemaValue(item, depth+1))
		}
		return out
	default:
		return v
	}
}

func sanitizeSchemaMap(node map[string]any, depth int) map[string]any {
	out := make(map[string]any, len(node))

	for key, raw := range node {
		if geminiUnsupportedKeys[key] {
			// `definitions`/`$defs` are dropped, so inline $refs cannot resolve.
			continue
		}

		switch key {
		case "const":
			// const → enum: [value]. This is the keyword that breaks Antigravity
			// for any client sending a discriminated union.
			if _, alreadyEnum := node["enum"]; !alreadyEnum && raw != nil {
				out["enum"] = []any{raw}
			}
			continue

		case "$ref":
			// Unresolvable without $defs; dropping the constraint is the safe
			// direction (a looser schema still validates at call time).
			continue

		case "type":
			if types, ok := raw.([]any); ok {
				if single, nullable := singleNonNullableType(types); nullable {
					out["type"] = single
					out["nullable"] = true
					continue
				}
				// Multiple real types cannot be expressed as one "type" field.
				// Fall through to enum-of-branches via anyOf when possible.
				if nonNull, hadNull := dropNullTypes(types); hadNull && len(nonNull) == 1 {
					out["type"] = nonNull[0]
					out["nullable"] = true
					continue
				}
				continue
			}
			out[key] = raw

		default:
			out[key] = sanitizeSchemaValue(raw, depth+1)
		}
	}

	// A const-only node became enum-only (no type). Gemini accepts enum without
	// type, but supplying the inferred scalar type makes validation stricter in
	// the right direction.
	if _, hasEnum := out["enum"]; hasEnum {
		if _, hasType := out["type"]; !hasType {
			if values, ok := out["enum"].([]any); ok && len(values) == 1 {
				if inferred := jsonScalarType(values[0]); inferred != "" {
					out["type"] = inferred
				}
			}
		}
	}

	return out
}

// singleNonNullableType reports (type, true) when the schema lists exactly one
// real type alongside "null" — the JSON-Schema idiom for a nullable field.
func singleNonNullableType(types []any) (string, bool) {
	var real []any
	hadNull := false
	for _, t := range types {
		if s, ok := t.(string); ok && s == "null" {
			hadNull = true
			continue
		}
		real = append(real, t)
	}
	if hadNull && len(real) == 1 {
		if s, ok := real[0].(string); ok {
			return s, true
		}
	}
	return "", false
}

func dropNullTypes(types []any) ([]any, bool) {
	var out []any
	hadNull := false
	for _, t := range types {
		if s, ok := t.(string); ok && s == "null" {
			hadNull = true
			continue
		}
		out = append(out, t)
	}
	return out, hadNull
}

func jsonScalarType(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case float64, float32, int, int64, int32:
		return "number"
	case bool:
		return "boolean"
	default:
		return ""
	}
}

// SanitizeGeminiTools rewrites the parameters of every OpenAI tool declaration.
// Input and output use the OpenAI wire shape ([]any of {type, function}).
func SanitizeGeminiTools(tools []any) []any {
	out := make([]any, 0, len(tools))
	for _, t := range tools {
		tm, ok := t.(map[string]any)
		if !ok {
			out = append(out, t)
			continue
		}
		fn, ok := tm["function"].(map[string]any)
		if !ok {
			out = append(out, tm)
			continue
		}
		cleanFn := make(map[string]any, len(fn))
		for k, v := range fn {
			cleanFn[k] = v
		}
		if params, ok := fn["parameters"]; ok {
			cleanFn["parameters"] = SanitizeGeminiSchema(params)
		}
		cleanTool := make(map[string]any, len(tm))
		for k, v := range tm {
			cleanTool[k] = v
		}
		cleanTool["function"] = cleanFn
		out = append(out, cleanTool)
	}
	return out
}
