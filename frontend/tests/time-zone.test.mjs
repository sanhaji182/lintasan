import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

import {
  DASHBOARD_TIME_ZONE,
  formatJakartaDate,
  formatJakartaTimestamp,
  isSameJakartaDay,
  parseUtcTimestamp,
  utcCutoff,
} from '../src/lib/time.ts';

// Regression suite for the "logs are 7 hours off" bug.
//
// Original defect: request_logs.created_at was written in wall-clock WIB via
// datetime('now','localtime'), while the logs page appended 'Z' and rendered
// with the browser's offset — every row showed +7h.
//
// Contract now enforced here:
//   1. Backend stores UTC.
//   2. Frontend renders Asia/Jakarta, independent of the host TZ.
//   3. Range cutoffs are UTC, matching the stored column.

const logsPage = await readFile(
  new URL('../src/routes/dashboard/logs/+page.svelte', import.meta.url),
  'utf8'
);

test('dashboard zone is pinned to Asia/Jakarta', () => {
  assert.equal(DASHBOARD_TIME_ZONE, 'Asia/Jakarta');
});

test('a bare SQLite UTC timestamp is parsed as UTC, not local time', () => {
  // 2026-12-10 04:28:11 UTC == 2026-12-10T04:28:11Z
  const date = parseUtcTimestamp('2026-12-10 04:28:11');
  assert.ok(date, 'expected a parsed date');
  assert.equal(date.toISOString(), '2026-12-10T04:28:11.000Z');
});

test('05:00 UTC renders as 12:00 Jakarta', () => {
  // The bug shifted 11:xx WIB to 18:xx. This asserts the real conversion.
  assert.equal(formatJakartaTimestamp('2026-12-10 05:00:00'), '10 Dec, 12:00:00');
});

test('a UTC timestamp late in the day rolls to the next Jakarta date', () => {
  // 2026-12-10 18:30 UTC == 2026-12-11 01:30 WIB
  assert.equal(formatJakartaTimestamp('2026-12-10 18:30:00'), '11 Dec, 01:30:00');
  assert.equal(formatJakartaDate('2026-12-10 18:30:00'), '11 Dec 2026');
});

test('midnight Jakarta boundary is classified as the new day', () => {
  // 17:00 UTC == 00:00 WIB next day
  assert.equal(isSameJakartaDay('2026-12-10 17:00:00', '2026-12-10 23:59:59'), true);
  assert.equal(isSameJakartaDay('2026-12-10 16:59:59', '2026-12-10 17:00:00'), false);
});

test('already-zoned timestamps are respected, not double-shifted', () => {
  assert.equal(formatJakartaTimestamp('2026-12-10T05:00:00Z'), '10 Dec, 12:00:00');
  assert.equal(formatJakartaTimestamp('2026-12-10T12:00:00+07:00'), '10 Dec, 12:00:00');
});

test('unparseable values fall back to the raw string instead of "Invalid Date"', () => {
  assert.equal(formatJakartaTimestamp('not-a-date'), 'not-a-date');
  assert.equal(formatJakartaTimestamp(''), '—');
  assert.equal(formatJakartaTimestamp(null), '—');
});

test('range cutoff is a UTC wall-clock string in storage format', () => {
  // 2026-12-10T05:00:00Z minus 24h, expressed as SQLite text.
  const now = Date.parse('2026-12-10T05:00:00Z');
  assert.equal(utcCutoff(86400000, now), '2026-12-09 05:00:00');
  // No 'T' and no 'Z': it is compared lexicographically against created_at.
  assert.match(utcCutoff(3600000, now), /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/);
});

test('logs page no longer fabricates a Z suffix', () => {
  // Guards the exact expression that caused the +7h rendering.
  assert.ok(
    !/replace\(\s*['"]\s['"]\s*,\s*['"]T['"]\s*\)\s*\+\s*['"]Z['"]/.test(logsPage),
    'logs page must not append Z to a bare timestamp any more'
  );
  assert.ok(
    logsPage.includes("from '$lib/time'"),
    'logs page must use the shared time helpers'
  );
});

test('logs page cutoff and renderer both go through the shared helpers', () => {
  assert.ok(logsPage.includes('utcCutoff('), 'range filter must use utcCutoff()');
  assert.ok(logsPage.includes('formatJakartaTimestamp('), 'renderer must use formatJakartaTimestamp()');
});
