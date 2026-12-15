#!/usr/bin/env bash
# Final acceptance on the make-build binary (embedded dashboard): drives the real
# HTTP surface the operator uses, not just the internals.
set -uo pipefail

REPO=/home/ubuntu/lintasan-go
STAGE=/tmp/rotaccept
PORT=20202
BIN=$REPO/dist-bin/lintasan

say() { printf '\n=== %s\n' "$*"; }

rm -rf "$STAGE"; mkdir -p "$STAGE/data"
cp "$REPO/data/lintasan.db" "$STAGE/data/lintasan.db"

say "binary under test"
"$BIN" --version
/usr/bin/ls -la "$BIN" | /usr/bin/awk '{print "  size:", $5}'

cd "$STAGE" || exit 1
LINTASAN_DATA_DIR="$STAGE/data" PORT="$PORT" nohup "$BIN" start > "$STAGE/b1.log" 2>&1 &
SRV=$!
for i in $(seq 1 60); do curl -sf "http://127.0.0.1:$PORT/health" >/dev/null && break; sleep 0.5; done
kill $SRV 2>/dev/null; wait $SRV 2>/dev/null; sleep 1

/usr/bin/sqlite3 "$STAGE/data/lintasan.db" <<'SQL'
UPDATE connections SET subscription_ends_at='2027-01-05T00:00:00Z', priority=5 WHERE id='6fdf8c4f-6f28-4f11-a1e1-5f1bddd198ab';
UPDATE connections SET subscription_ends_at='2026-12-17T00:00:00Z', priority=1 WHERE id='4f45ff62-2f59-4af8-a4ec-a5216e6c4b21';
UPDATE connections SET subscription_ends_at='2026-12-22T00:00:00Z', priority=2 WHERE id='669b1c0e-21cf-48e7-b622-4fc8e2eb1d47';
UPDATE connections SET subscription_ends_at='2026-12-28T00:00:00Z', priority=3 WHERE id='a329eaef-8e3c-4d6f-9265-b039b756e213';
UPDATE connections SET subscription_ends_at='2026-12-20T00:00:00Z', priority=4 WHERE id='ea48250a-30cc-4b37-b2e6-03bc3bd6e9c9';
SQL

LINTASAN_DATA_DIR="$STAGE/data" PORT="$PORT" nohup "$BIN" start > "$STAGE/server.log" 2>&1 &
SRV=$!
for i in $(seq 1 60); do curl -sf "http://127.0.0.1:$PORT/health" >/dev/null && break; sleep 0.5; done
MK=$(/usr/bin/sqlite3 "$STAGE/data/lintasan.db" "SELECT value FROM settings WHERE key='master_key';")

say "A. dashboard assets are served (embedded build)"
curl -s -o /dev/null -w '  / -> %{http_code}\n' "http://127.0.0.1:$PORT/"
curl -s "http://127.0.0.1:$PORT/" | /usr/bin/grep -o "conn-credit-hits\|_app/immutable" | /usr/bin/head -2

say "B. /api/connections exposes rotation evidence"
curl -s "http://127.0.0.1:$PORT/api/connections" -H "Authorization: Bearer $MK" \
  | /usr/bin/tr ',' '\n' | /usr/bin/grep -E "subscription_ends_at|credit_limit_hits" | /usr/bin/head -6

say "C. rotation order over real HTTP (spent account expires last)"
for i in 1 2 3; do
  curl -s -o /dev/null -D /tmp/a.h "http://127.0.0.1:$PORT/v1/chat/completions" \
    -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
    -d "{\"model\":\"deepseek/deepseek-v4.1-flash\",\"messages\":[{\"role\":\"user\",\"content\":\"acc $i\"}],\"max_tokens\":16}"
  printf '  %s %s\n' "$(/usr/bin/grep -o 'HTTP/1.1 [0-9]*' /tmp/a.h)" \
    "$(/usr/bin/grep -i 'x-lintasan-provider:' /tmp/a.h | /usr/bin/tr -d '\r')"
done

say "D. 12 consecutive requests: all 200, no 503 tail"
ok=0; bad=0
for i in $(seq 1 12); do
  c=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/v1/chat/completions" \
    -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
    -d "{\"model\":\"deepseek/deepseek-v4.1-flash\",\"messages\":[{\"role\":\"user\",\"content\":\"seq $i\"}],\"max_tokens\":16}")
  if [ "$c" = "200" ]; then ok=$((ok+1)); else bad=$((bad+1)); fi
done
echo "  200=$ok non-200=$bad"

say "E. rotation OFF still serves (availability independent of preference)"
curl -s -X PUT "http://127.0.0.1:$PORT/api/settings" -H "Content-Type: application/json" \
  -H "Authorization: Bearer $MK" -d '{"subscription_rotation_enabled":"false"}' >/dev/null
ok=0; bad=0
for i in $(seq 1 6); do
  c=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/v1/chat/completions" \
    -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
    -d "{\"model\":\"deepseek/deepseek-v4.1-flash\",\"messages\":[{\"role\":\"user\",\"content\":\"off $i\"}],\"max_tokens\":16}")
  if [ "$c" = "200" ]; then ok=$((ok+1)); else bad=$((bad+1)); fi
done
echo "  200=$ok non-200=$bad"
curl -s -X PUT "http://127.0.0.1:$PORT/api/settings" -H "Content-Type: application/json" \
  -H "Authorization: Bearer $MK" -d '{"subscription_rotation_enabled":"true"}' >/dev/null

say "F. per-request upstream cost (must be 1: no double billing)"
b=$(/usr/bin/sqlite3 "$STAGE/data/lintasan.db" "SELECT count(*) FROM request_logs;"); echo "  baseline=$b"
curl -s -o /dev/null "http://127.0.0.1:$PORT/v1/chat/completions" \
  -H "Content-Type: application/json" -H "Authorization: Bearer $MK" \
  -d '{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"cost"}],"max_tokens":16}'
a=$(/usr/bin/sqlite3 "$STAGE/data/lintasan.db" "SELECT count(*) FROM request_logs;")
echo "  request_logs delta = $((a-b))"

say "G. server errors"
/usr/bin/grep -i -E "panic|fatal" "$STAGE/server.log" | /usr/bin/head -3 || echo "  (none)"

kill $SRV 2>/dev/null; wait $SRV 2>/dev/null
