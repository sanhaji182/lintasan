package server

import "strings"

// model_prefs_pattern.go — glob support for `connection_model_prefs`.
//
// WHY: an upstream can rename its whole catalogue whenever it likes. Baruna did
// exactly that (12 of 20 model ids turned over in a day), and a pref list of
// literal ids goes inert the moment the names change: the selection still exists,
// it just stops matching anything, and the operator is back to hand-editing
// routing every time the catalogue churns.
//
// A pref row whose model_id contains `*` or `?` is a PATTERN, not an id. It
// matches any discovered model id on the same connection. This keeps the
// allowlist intent ("only these kinds of models") while surviving renames.
//
// DELIBERATELY NOT filepath.Match/path.Match: those treat `/` as a separator, so
// `deepseek*` would fail to match `deepseek/deepseek-v4.1-flash` — which is
// exactly the kind of id this feature exists to catch. Matching here is on the
// whole id, `/` is an ordinary character.
//
// Case sensitivity is preserved: model ids are case-sensitive identifiers, and
// folding case would let a pattern silently capture a different family.

// isModelPattern reports whether id is a glob pattern rather than a literal
// model id. Only `*` and `?` are metacharacters; anything else is literal.
func isModelPattern(id string) bool {
	return strings.ContainsAny(id, "*?")
}

// matchModelGlob reports whether name matches pattern, where `*` matches any run
// of characters (including `/` and the empty string) and `?` matches exactly one
// character.
//
// Iterative two-pointer with backtracking: O(len(name)*len(pattern)) worst case,
// no allocation, no regexp compile. This runs on the request path (once per
// candidate per attempt), so it must not allocate.
func matchModelGlob(pattern, name string) bool {
	var (
		p, n         int
		star         = -1 // index in pattern of the last '*'
		starResumeAt = 0  // index in name to resume from after that '*'
	)
	for n < len(name) {
		switch {
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == name[n]):
			p++
			n++
		case p < len(pattern) && pattern[p] == '*':
			// Remember where to come back to if the rest fails.
			star = p
			starResumeAt = n
			p++
		case star >= 0:
			// Backtrack: let the last '*' absorb one more byte of name.
			p = star + 1
			starResumeAt++
			n = starResumeAt
		default:
			return false
		}
	}
	// Trailing '*'s in the pattern may match nothing.
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// matchesAnyModelGlob reports whether name matches any of patterns.
func matchesAnyModelGlob(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if matchModelGlob(pattern, name) {
			return true
		}
	}
	return false
}
