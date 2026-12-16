package server

import (
	"testing"
	"time"
)

// CommandCode's allowance refusals state exactly when the window resets. Parking
// until that moment is better than a guessed window: the account returns when it
// can actually serve again, with no probe in between.

func TestPlanResetAt_ParsesProviderTimestamp(t *testing.T) {
	body := `{"success":false,"error":{"code":"RATE_LIMITED","status":429,"message":"You've reached your weekly usage limit for your plan. Your limit resets at 2026-12-18T05:42:03.288Z. Please wait for the window to reset or upgrade your plan to continue."}}`
	got := planResetAt(body)
	if got.IsZero() {
		t.Fatal("planResetAt found no reset time in a real CommandCode refusal body")
	}
	want := time.Date(2026, 12, 18, 5, 42, 3, 288000000, time.UTC)
	if !got.UTC().Equal(want) {
		t.Errorf("reset = %s, want %s", got.UTC(), want)
	}
}

// A body with no reset time must return zero, so the caller falls back to its
// configured window instead of parking for an arbitrary unit duration.
func TestPlanResetAt_NoTimestamp(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"You have insufficient credits to make this request."}}`,
		`{"error":{"message":"rate limit exceeded"}}`,
		``,
	} {
		if got := planResetAt(body); !got.IsZero() {
			t.Errorf("planResetAt returned %s for a body with no reset time: %s", got, body)
		}
	}
}

// The park window is never shorter than the configured default, and never longer
// than the cap, even when the provider asks for a month.
func TestAccountStopPark_Bounds(t *testing.T) {
	p := buildHandler(t, false)

	if err := p.db.SetSetting(creditParkSettingKey, "60"); err != nil {
		t.Fatalf("set park minutes: %v", err)
	}
	if d := p.accountParkDuration(); d != time.Hour {
		t.Errorf("configured park = %s, want 1h", d)
	}

	// A reset three days out extends the park past the configured hour.
	soon := time.Now().UTC().Add(72 * time.Hour).Format(time.RFC3339)
	d := p.accountStopPark(`{"error":{"message":"Your limit resets at ` + soon + `."}}`)
	if d < 71*time.Hour {
		t.Errorf("park = %s, want ~72h (the provider's own reset time)", d)
	}

	// A reset a month out is capped.
	far := time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339)
	if d := p.accountStopPark(`{"error":{"message":"Your limit resets at ` + far + `."}}`); d > maxCreditPark {
		t.Errorf("park = %s, exceeds cap %s", d, maxCreditPark)
	}

	// A reset in the past does not shorten the park below the default.
	past := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	if d := p.accountStopPark(`{"error":{"message":"Your limit resets at ` + past + `."}}`); d != time.Hour {
		t.Errorf("park = %s, want the configured 1h when the stated reset is already past", d)
	}
}
