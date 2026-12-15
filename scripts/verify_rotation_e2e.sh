#!/usr/bin/env bash
# End-to-end verification: expiry rotation + spent-account failover + no double
# billing. Runs a real binary against a copy of the prod DB on its own port.
# Prod service is never touched.
set -uo pipefail

REPO=/home/ubuntu/lintasan-go
STAGE=/tmp/rotstage
PORT=20201
BIN=$STAGE/lintasan

say() { printf '\n=== %s\n' "$*"; }

rm -rf "$STAGE"; mkdir -p "$STAGE/data"

say "build from working tree"
cd "$REPO" || exit 1
go build -o "$BIN" ./cmd/lintasan || { echo "BUILD FAILED"; exit 1; }

say "copy prod DB (source read-only)"
cp "$REPO/data/lintasan.db" "$STAGE/data/lintasan.db"

say "first boot: migration must add the rotation columns"
cd "$STAGE" || exit 1
LINTASAN_DATA_DIR="$STAGE/data" PORT="$PORT" nohup "$BIN" start > "$STAGE/boot1.log" 2>&1 &
SRV=$!
for i in $(seq 1 60); do curl -sf "http://127.0.0.1:$PORT/health" >/dev/null && break; sleep 0.5; done
/usr/bin/sqlite3 "$STAGE/data/lintasan.db" \
  "SELECT name FROM pragma_table_info('connections') WHERE name LIKE 'subscription%';"
kill $SRV 2>/dev/null; wait $SRV 2>/dev/null; sleep 1

say "seed period ends: spent account expires LAST, healthy ones sooner"
# alexganteng (spent, priority 5) => 2027-01-05 (last)
# San_haji   (healthy)         => 2026-12-17 (first)
/usr/bin/sqlite3 "$STAGE/data/lintasan.db" <<'SQL'
UPDATE connections SET subscription_ends_at='2027-01-05T00:00:00Z', priority=5 WHERE id='6fdf8c4f-6f28-4f11-a1e1-5f1bddd198ab';
UPDATE connections SET subscription_ends_at='2026-12-17T00:00:00Z', priority=1 WHERE id='4f45ff62-2f59-4af8-a4ec-a5216e6c4b21';
UPDATE connections SET subscription_ends_at='2026-12-22T00:00:00Z', priority=2 WHERE id='669b1c0e-21cf-48e7-b622-4fc8e2eb1d47';
UPDATE connections SET subscription_ends_at='2026-12-28T00:00:00Z', priority=3 WHERE id='a329eaef-8e3c-4d6f-9265-b039b756e213';
UPDATE connections SET subscription_ends_at='2026-12-20T00:00:00Z', priority=4 WHERE id='ea48250a-30cc-4b37-b2e6-03bc3bd6e9c9';
SQL
/usr/bin/sqlite3 "$STAGE/data/lintasan.db" \
  "SELECT '  '||substr(id,1,8)||' prio='||priority||' ends='||COALESCE(subscription_ends_at,'NULL') FROM connections WHERE format='commandcode' ORDER BY subscription_ends_at;"

say "restart staging"
LINTASAN_DATA_DIR="$STAGE/data" PORT="$PORT" nohup "$BIN" start > "$STAGE/server.log" 2>&1 &
SRV=$!
for i in $(seq 1 60); do curl -sf "http://127.0.0.1:$PORT/health" >/dev/null && break; sleep 0.5; done
curl -s "http://127.0.0.1:$PORT/health" | /usr/bin/head -c 160; echo

MK=$(/usr/bin/sqlite3 "$STAGE/data/lintasan.db" "SELECT value FROM settings WHERE key='master_key';")

say "TEST 1 — rotation order: which account serves the request?"
for i in 1 2 3; do
  curl -s -o /dev/null -D - "http://127.0.0.1:$PORT/v1/chat/completions" \
    -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
    -d "{\"model\":\"deepseek/deepseek-v4.1-flash\",\"messages\":[{\"role\":\"user\",\"content\":\"rot $i\"}],\"max_tokens\":16}" \
    | /usr/bin/grep -i -E "^HTTP/|x-lintasan-provider:|x-lintasan-hedge" | /usr/bin/tr -d '\r'
done

say "TEST 2 — requests that hit a spent account must still return 200"
for i in $(seq 1 8); do
  code=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/v1/chat/completions" \
    -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
    -d "{\"model\":\"deepseek/deepseek-v4.1-flash\",\"messages\":[{\"role\":\"user\",\"content\":\"probe $i\"}],\"max_tokens\":16}")
  printf '%s ' "$code"
done
echo

say "TEST 3 — upstream call count per request (must be 1, not 2: no double billing)"
before=$(/usr/bin/sqlite3 "$STAGE/data/lintasan.db" "SELECT count(*) FROM request_logs;")
curl -s -o /dev/null "http://127.0.0.1:$PORT/v1/chat/completions" \
  -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
  -d "{\"model\":\"deepseek/deepseek-v4.1-flash\",\"messages\":[{\"role\":\"user\",\"content\":\"count me\"}],\"max_tokens\":16}"
after=$(/usr/bin/sqlite3 "$STAGE/data/lintasan.db" "SELECT count(*) FROM request_logs;")
echo "request_logs rows: $before -> $after (delta=$((after-before)))"

say "TEST 4 — dashboard toggle off must restore priority order"
curl -s -X PUT "http://127.0.0.1:$PORT/api/settings" \
  -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
  -d '{"subscription_rotation_enabled":"false"}' >/dev/null
for i in 1 2; do
  curl -s -o /dev/null -D - "http://127.0.0.1:$PORT/v1/chat/completions" \
    -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
    -d "{\"model\":\"deepseek/deepseek-v4.1-flash\",\"messages\":[{\"role\":\"user\",\"content\":\"off $i\"}],\"max_tokens\":16}" \
    | /usr/bin/grep -i -E "^HTTP/|x-lintasan-provider:" | /usr/bin/tr -d '\r'
done
curl -s -X PUT "http://127.0.0.1:$PORT/api/settings" \
  -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
  -d '{"subscription_rotation_enabled":"true"}' >/dev/null

say "server log (errors only)"
/usr/bin/grep -i -E "error|panic|fail" "$STAGE/server.log" | /usr/bin/grep -v -i "error_code" | /usr/bin/head -5 || echo "  (none)"

kill $SRV 2>/dev/null; wait $SRV 2>/dev/null
echo
echo "STAGING DIR: $STAGE"
