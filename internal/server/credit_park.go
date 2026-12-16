package server

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// creditParkSettingKey is the dashboard knob for how long a spent account is
// parked. Minutes, default 360 (six hours).
//
// The value is a PARK, not a disable: the account stays is_active=1 and comes
// back on its own when the window lapses (breaker half-opens, one probe, then
// closed on success). An operator who tops an account up in the meantime can
// shorten the window, or simply wait it out — no restart is involved.
const creditParkSettingKey = "credit_park_minutes"

// defaultCreditPark is used when the setting is absent or unparsable. Six hours
// is long enough to stop the churn for a working day while still re-probing a
// topped-up account without human action.
const defaultCreditPark = 6 * time.Hour

// maxCreditPark bounds the setting so a typo cannot park an account for years.
const maxCreditPark = 7 * 24 * time.Hour

// planResetPattern matches the reset timestamp providers put in a quota refusal
// body: "You've reached your weekly usage limit for your plan. Your limit
// resets at 2026-12-18T05:42:03.288Z." Measured on CommandCode 2026-12-15.
var planResetPattern = regexp.MustCompile(`resets?\s+at\s+(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))`)

// planResetAt extracts the provider's own "resets at" timestamp from a refusal
// body. Zero means the body carries no reset time (most refusals do not).
//
// When a provider tells us exactly when the allowance comes back, parking until
// then is strictly better than a guessed window: the account returns at the
// moment it can actually serve again, with no probe in between.
func planResetAt(body string) time.Time {
	m := planResetPattern.FindStringSubmatch(body)
	if len(m) != 2 {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if ts, err := time.Parse(layout, m[1]); err == nil {
			return ts
		}
	}
	return time.Time{}
}

// accountParkDuration returns how long a deterministic account stop parks the
// connection. Read live per refusal so a dashboard change applies immediately.
func (p *ProxyHandler) accountParkDuration() time.Duration {
	raw := strings.TrimSpace(p.getSetting(creditParkSettingKey, ""))
	if raw == "" {
		return defaultCreditPark
	}
	mins, err := strconv.Atoi(raw)
	if err != nil || mins <= 0 {
		return defaultCreditPark
	}
	d := time.Duration(mins) * time.Minute
	if d > maxCreditPark {
		return maxCreditPark
	}
	return d
}

// accountStopPark picks the park window for one refusal: the configured default,
// extended to the provider's own reset time when the body states one (never
// shorter than the default, capped at maxCreditPark).
func (p *ProxyHandler) accountStopPark(body string) time.Duration {
	d := p.accountParkDuration()
	if reset := planResetAt(body); !reset.IsZero() {
		if until := time.Until(reset) + 2*time.Minute; until > d {
			d = until
		}
	}
	if d > maxCreditPark {
		d = maxCreditPark
	}
	return d
}
