package lb

import "testing"

// Credit exhaustion and the fallback policy. CommandCode answers a spent account
// with HTTP 400 "insufficient credits" — a status with no dedicated handling in
// the proxy loop, which is why two spent accounts out of five made every request
// on the model fail while three healthy accounts sat idle (measured 2026-12-15).

const ccInsufficientCreditsBody = `{"success":false,"error":{"code":"BAD_REQUEST","status":400,"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","docs":"https://commandcode.ai/docs/reference/errors/bad_request"}}`

// TestClassifyCreditExhaustionIsFallbackWorthy is the regression test for the
// classifier gap: before the credit rules, this returned ShouldFallback=false.
func TestClassifyCreditExhaustionIsFallbackWorthy(t *testing.T) {
	c := ClassifyUpstreamError("commandcode", 400, ccInsufficientCreditsBody, 0)
	if !c.ShouldFallback {
		t.Fatal("a spent account must be classified as failover-worthy; " +
			"otherwise the proxy passes the 400 to the client instead of trying the next account")
	}
	if !c.Backoff {
		t.Error("credit exhaustion should back off (recovery needs a top-up or a period reset), not use a fixed short cooldown")
	}
	if c.NewBackoffLevel < 1 {
		t.Errorf("backoff level = %d, want >= 1", c.NewBackoffLevel)
	}
}

// TestClassifyCreditExhaustionWordings covers the spellings other providers use,
// so the same policy applies beyond CommandCode.
func TestClassifyCreditExhaustionWordings(t *testing.T) {
	bodies := []string{
		`{"error":{"message":"You have insufficient credits to make this request."}}`,
		`{"error":{"message":"insufficient credit balance"}}`,
		`{"error":{"message":"Account has no credit remaining"}}`,
		`{"error":{"message":"Your credits exhausted for this period"}}`,
		`{"error":{"code":"insufficient_quota","message":"exceeded your current quota"}}`,
	}
	for _, b := range bodies {
		if c := ClassifyUpstreamError("", 400, b, 0); !c.ShouldFallback {
			t.Errorf("should fail over on: %s", b)
		}
	}
}

// TestClassifyBadRequestStillDeclines is the other half of the contract: NOT every
// 400 is a failover. A genuinely malformed request must keep its original
// behaviour, or a caller's bug becomes a silent fan-out across every account.
func TestClassifyBadRequestStillDeclines(t *testing.T) {
	declining := []string{
		`{"error":{"message":"messages must not be empty"}}`,
		`{"error":{"message":"max_tokens must be a positive integer"}}`,
		`{"error":{"message":"invalid JSON in request body"}}`,
		`{"error":{"message":"unknown field 'foo'"}}`,
	}
	for _, b := range bodiesOrSelf(declining) {
		if c := ClassifyUpstreamError("commandcode", 400, b, 0); c.ShouldFallback {
			t.Errorf("a malformed request must NOT fail over (it would fan out a caller bug): %s", b)
		}
	}
}

// bodiesOrSelf exists only to keep the slice literal readable above.
func bodiesOrSelf(in []string) []string { return in }

// TestClassifyCreditBackoffEscalates proves repeated hits of the same spent
// account lengthen its cooldown instead of retrying it forever at 2s.
func TestClassifyCreditBackoffEscalates(t *testing.T) {
	l1 := ClassifyUpstreamError("commandcode", 400, ccInsufficientCreditsBody, 0)
	l2 := ClassifyUpstreamError("commandcode", 400, ccInsufficientCreditsBody, l1.NewBackoffLevel)
	l3 := ClassifyUpstreamError("commandcode", 400, ccInsufficientCreditsBody, l2.NewBackoffLevel)

	if !(l1.Cooldown < l2.Cooldown && l2.Cooldown < l3.Cooldown) {
		t.Errorf("cooldowns should escalate: %v -> %v -> %v", l1.Cooldown, l2.Cooldown, l3.Cooldown)
	}
	if l3.Cooldown > BackoffMax {
		t.Errorf("cooldown %v exceeds BackoffMax %v", l3.Cooldown, BackoffMax)
	}
}

// TestStatusFallbackTableUnchanged pins that adding text rules did not disturb the
// status-based classification other providers rely on.
func TestStatusFallbackTableUnchanged(t *testing.T) {
	cases := []struct {
		status  int
		want    bool
		display string
	}{
		{401, true, "401"},
		{402, true, "402"},
		{403, true, "403"},
		{404, true, "404"},
		{429, true, "429"},
		{502, true, "502"},
		{503, true, "503"},
		{504, true, "504"},
	}
	for _, tc := range cases {
		if c := ClassifyUpstreamError("", tc.status, "", 0); c.ShouldFallback != tc.want {
			t.Errorf("status %s: ShouldFallback = %v, want %v", tc.display, c.ShouldFallback, tc.want)
		}
	}
	// A 400 with no matching wording must still decline.
	if c := ClassifyUpstreamError("", 400, "", 0); c.ShouldFallback {
		t.Error("bare 400 must not be classified as fallback-worthy")
	}
}
