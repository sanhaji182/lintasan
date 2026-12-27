package server

// content_refusal.go — telling a REQUEST refusal apart from an ACCOUNT gating.
//
// WHY THIS EXISTS
//
// The proxy treats every upstream 401/403 on an OAuth connection as a HARD auth
// failure: recordOAuthAccountRejection(conn, true) → MarkOAuthAccountRejected →
// oauth_sessions.status = 'restricted'. That is right for "your token is dead"
// and catastrophic for "this one prompt was refused".
//
// Measured in production on 2026-12-26 14:57:02 UTC (oauth-xai, conn 4ac8c146):
//
//	403 {"code":"permission-denied","error":"I'm sorry, I can't help with that request."}
//
// That is a model declining one piece of content. The same account had answered
// 200 forty seconds earlier, and answered 200 again on other prompts. But the
// proxy marked the account 'restricted', nothing ever wrote it back to 'active',
// and from that moment the connection resolved to no credential at all:
//
//	48× 401 unauthenticated:no-credentials
//	87× 503 circuit breaker open for 4ac8c146-…
//
// ...for a full day, on a perfectly healthy account. One refused prompt turned
// into a model outage.
//
// RULE: a body that says the MODEL refused the CONTENT is a fact about this
// request. It must pass through to the caller unchanged, must not be attributed
// to the account, and must not count as a health failure. Anything else keeps
// the existing hard-auth handling untouched.
//
// The patterns are deliberately narrow: only wording that can ONLY mean a
// content/policy refusal. A generic 403 (FORBIDDEN, MODEL_NOT_FOUND, plan gates,
// TOS violations) does not match and keeps its current treatment.

import "strings"

// requestScopedRefusalMarkers are lowercase substrings whose presence in a 403
// body identifies a content/policy refusal rather than a credential problem.
var requestScopedRefusalMarkers = []string{
	// xAI / Grok wording, verbatim from the incident above.
	"i'm sorry, i can't help with that request",
	// Generic model-declines-the-prompt wording.
	"i cannot help with that request",
	"i can't help with that request",
	"i am unable to help with that request",
	"unable to comply with that request",
	// OpenAI-style moderation envelopes.
	`"code":"content_filter"`,
	`"type":"content_policy_violation"`,
	"content_policy_violation",
	// Google/Gemini style safety block surfaced through a relay.
	"blocked_by_safety",
	"safety_settings",
}

// isRequestScopedRefusal reports whether an upstream error body is the model
// refusing the CONTENT of one request.
//
// Only 403 is considered: a 401 is never a content refusal, and treating it as
// one would hide a genuinely dead token.
func isRequestScopedRefusal(status int, body []byte) bool {
	if status != 403 || len(body) == 0 {
		return false
	}
	lower := strings.ToLower(string(body))
	for _, marker := range requestScopedRefusalMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
