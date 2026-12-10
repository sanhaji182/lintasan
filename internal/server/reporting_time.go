package server

// Reporting-timezone helpers for timestamp aggregates.
//
// Storage contract: request_logs.created_at and friends are written in **UTC**
// (SQLite `datetime('now')` is UTC unless `'localtime'` is passed).
//
// Dashboard contract: every date the operator reads is a **Jakarta** calendar
// date — the frontend pins rendering to Asia/Jakarta in `$lib/time.ts` so two
// operators on different laptops see the same wall clock. Backend aggregates
// ("tokens today", daily buckets, 7-day volume) must agree with that, otherwise
// the numbers disagree with the table right next to them between 00:00–07:00
// WIB.
//
// `'localtime'` is deliberately NOT used: it silently follows whatever TZ the
// host happens to have, so a host reconfigured to UTC would shift every
// reported "day" by 7 hours with no code change and no test failure. Jakarta
// has observed UTC+7 with no DST since 1964, so a fixed offset is exact and
// stable.
//
// History: this whole family of bugs came from mixing wall-clock WIB writers
// with UTC-assuming readers. See lintasan-development
// references/timestamp-timezone-consistency.md before changing anything here.

// dashboardTZModifier shifts a stored UTC timestamp into the dashboard's
// reporting zone. Use it as the second argument of SQLite's date()/datetime().
const dashboardTZModifier = "+7 hours"

// sqlDateInDashboardTZ renders `date(<column>, '+7 hours')` for SQL built by
// string concatenation. Prefer this over hand-writing the modifier so a future
// zone change is a one-line edit.
func sqlDateInDashboardTZ(column string) string {
	return "date(" + column + ", '" + dashboardTZModifier + "')"
}

// sqlNowInDashboardTZ renders `date('now', '+7 hours')`.
func sqlNowInDashboardTZ() string {
	return "date('now', '" + dashboardTZModifier + "')"
}

// dashboardTZCutoffSQL returns the start of a Jakarta calendar boundary
// ("start of day" when modifier is empty, or e.g. "start of month") expressed
// back in UTC, ready to compare against a UTC timestamp column:
//
//	datetime(date('now','+7 hours','start of day'), '-7 hours')
//
// The trailing negative shift is the piece that is easy to forget: without it
// the cutoff is 7 hours too late and the first 7 hours of the Jakarta
// day/month silently drop out of the aggregate.
func dashboardTZCutoffSQL(period string) string {
	args := "'now', '" + dashboardTZModifier + "'"
	if period != "" {
		args += ", '" + period + "'"
	}
	return "datetime(date(" + args + "), '-7 hours')"
}
