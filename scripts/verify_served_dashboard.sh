#!/usr/bin/env bash
# Prove the SERVED dashboard carries the new UI. Route chunks are lazy-loaded and
# their content hashes change every build, so chunk paths are discovered from the
# embedded dist dir rather than hardcoded.
set -uo pipefail
REPO=/home/ubuntu/lintasan-go; STAGE=/tmp/rotaccept; PORT=20202; BIN=$REPO/dist-bin/lintasan
DIST=$REPO/internal/web/dist
cd "$STAGE" || exit 1

# discover the chunk(s) that actually contain each marker into the embedded dist
find_chunk() {
  /usr/bin/grep -rl "$1" "$DIST/_app/immutable/nodes" 2>/dev/null \
    | /usr/bin/sed "s#$DIST##" | /usr/bin/sort | /usr/bin/tail -1
}
CH_TOGGLE=$(find_chunk "Spend expiry soonest first")
CH_CONN=$(find_chunk "conn-credit-hits")
CSS_CONN=$(/usr/bin/grep -rl "conn-credit-hits" "$DIST/_app/immutable/assets" 2>/dev/null \
    | /usr/bin/sed "s#$DIST##" | /usr/bin/sort | /usr/bin/tail -1)

LINTASAN_DATA_DIR="$STAGE/data" PORT="$PORT" nohup "$BIN" start > "$STAGE/serve.log" 2>&1 &
SRV=$!
for i in $(seq 1 60); do curl -sf "http://127.0.0.1:$PORT/health" >/dev/null && break; sleep 0.5; done
MK=$(/usr/bin/sqlite3 "$STAGE/data/lintasan.db" "SELECT value FROM settings WHERE key='master_key';")

echo "--- discovered chunks"
echo "  toggle chunk: $CH_TOGGLE"
echo "  conn chunk:   $CH_CONN"
echo "  conn css:     $CSS_CONN"

fetch() {  # url outfile label
  code=$(curl -s -o "$2" -w '%{http_code}' "http://127.0.0.1:$PORT$1")
  echo "  http=$code bytes=$(/usr/bin/wc -c < "$2")  ($1)"
}

echo "--- settings route chunk over HTTP"
fetch "$CH_TOGGLE" /tmp/s_toggle.js
/usr/bin/grep -c "Spend expiry soonest first" /tmp/s_toggle.js | /usr/bin/sed 's/^/  toggle text occurrences: /'
/usr/bin/grep -c "subscription_rotation_enabled" /tmp/s_toggle.js | /usr/bin/sed 's/^/  setting key occurrences: /'

echo "--- connections route chunk over HTTP"
fetch "$CH_CONN" /tmp/s_conn.js
/usr/bin/grep -c "conn-credit-hits" /tmp/s_conn.js | /usr/bin/sed 's/^/  badge class occurrences: /'
/usr/bin/grep -c "subscription_ends_at" /tmp/s_conn.js | /usr/bin/sed 's/^/  expiry field occurrences: /'

echo "--- CSS over HTTP"
fetch "$CSS_CONN" /tmp/s_conn.css
/usr/bin/grep -c "conn-credit-hits" /tmp/s_conn.css | /usr/bin/sed 's/^/  badge rule occurrences: /'

echo "--- API evidence"
curl -s "http://127.0.0.1:$PORT/api/connections" -H "Authorization: Bearer $MK" -o /tmp/conns.json \
  -w '  http=%{http_code} bytes=%{size_download}\n'
/usr/bin/grep -o "subscription_ends_at" /tmp/conns.json | /usr/bin/wc -l | /usr/bin/sed 's/^/  subscription_ends_at fields: /'

kill $SRV 2>/dev/null; wait $SRV 2>/dev/null
