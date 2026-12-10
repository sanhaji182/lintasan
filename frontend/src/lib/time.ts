// Timestamp presentation helpers.
//
// Storage contract: every `*_at` column that this module renders is written in
// **UTC** by the backend (`datetime('now')` in SQLite, `time.Now().UTC()` in Go).
// SQLite's `datetime('now')` returns UTC unless `'localtime'` is passed, so the
// stored text carries no zone suffix — e.g. "2026-12-10 04:28:11".
//
// The dashboard is an operations surface for a Jakarta-based team, so rendering
// is pinned to Asia/Jakarta instead of the browser's locale. Pinning matters:
// an operator on a laptop still set to UTC+0 must see the same wall clock as
// one in Jakarta, otherwise two people reading the same row disagree.
//
// Never build a Date from a bare "YYYY-MM-DD HH:MM:SS" string. JS parses that
// shape as LOCAL time, so a UTC value silently shifts by the host offset. Always
// go through normalizeUtcTimestamp() first.
//
// History: before this module existed, the logs page appended 'Z' to a
// wall-clock WIB string written with `datetime('now','localtime')`, which
// rendered every row 7 hours in the future. See
// lintasan-development/references/timestamp-timezone-consistency.md.

const DASHBOARD_TIME_ZONE = 'Asia/Jakarta';

/**
 * Parse a backend timestamp as UTC.
 *
 * Accepts "YYYY-MM-DD HH:MM:SS" (SQLite, UTC), "YYYY-MM-DDTHH:MM:SS" (UTC),
 * and already-zoned strings such as "2026-06-28T10:52:53Z" or
 * "...+07:00" (returned untouched).
 *
 * Returns null when the value cannot be parsed, so callers can fall back to
 * the raw string instead of rendering "Invalid Date".
 */
export function parseUtcTimestamp(value: string | null | undefined): Date | null {
  if (!value) return null;
  const raw = String(value).trim();
  if (!raw) return null;

  // Already carries an explicit zone (Z or ±HH:MM) — respect it.
  const hasZone = /(?:Z|[+-]\d{2}:?\d{2})$/.test(raw);
  const isoish = raw.includes('T') ? raw : raw.replace(' ', 'T');
  const normalized = hasZone ? isoish : `${isoish}Z`;

  const date = new Date(normalized);
  return Number.isNaN(date.getTime()) ? null : date;
}

/** Format a stored UTC timestamp in Jakarta time, e.g. "Dec 10, 11:28:11". */
export function formatJakartaTimestamp(
  value: string | null | undefined,
  opts: Intl.DateTimeFormatOptions = {},
  fallback = '—'
): string {
  const date = parseUtcTimestamp(value);
  if (!date) return value ? String(value) : fallback;
  return date.toLocaleString('en-GB', {
    timeZone: DASHBOARD_TIME_ZONE,
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
    ...opts,
  });
}

/** Format a stored UTC timestamp as a Jakarta date only, e.g. "Dec 10, 2026". */
export function formatJakartaDate(
  value: string | null | undefined,
  opts: Intl.DateTimeFormatOptions = {},
  fallback = '—'
): string {
  const date = parseUtcTimestamp(value);
  if (!date) return value ? String(value) : fallback;
  return date.toLocaleDateString('en-GB', {
    timeZone: DASHBOARD_TIME_ZONE,
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    ...opts,
  });
}

/**
 * Cutoff for a relative range filter ("Last 24 hours"), as a bare
 * "YYYY-MM-DD HH:MM:SS" UTC string matching the storage format so SQLite can
 * compare it lexicographically against created_at.
 *
 * Takes a duration in **milliseconds** (e.g. 86400000 for 24h). Using UTC here
 * is required: created_at is UTC, so a local-time cutoff would silently widen
 * or narrow the window by the host's offset.
 */
export function utcCutoff(msBack: number, now: number = Date.now()): string {
  return new Date(now - msBack).toISOString().slice(0, 19).replace('T', ' ');
}

/** True when two dates fall on the same Jakarta calendar day. */
export function isSameJakartaDay(a: string | null | undefined, b: string | null | undefined): boolean {
  const da = parseUtcTimestamp(a);
  const db = parseUtcTimestamp(b);
  if (!da || !db) return false;
  const fmt = (d: Date) =>
    new Intl.DateTimeFormat('en-CA', {
      timeZone: DASHBOARD_TIME_ZONE,
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
    }).format(d);
  return fmt(da) === fmt(db);
}

export { DASHBOARD_TIME_ZONE };
