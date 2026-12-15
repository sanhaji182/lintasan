#!/usr/bin/env bash
# Prove the SERVED dashboard carries the new UI. Route chunks are lazy-loaded, so
# they are fetched by exact path from the embedded dir's manifest rather than
# scraped from the root HTML.
set -uo pipefail
REPO=/home/ubuntu/lintasan-go; STAGE=/tmp/rotaccept; PORT=20202; BIN=$REPO/dist-bin/lintasan
cd "$STAGE" || exit 1
LINTASAN_DATA_DIR="$STAGE/data" PORT="$PORT" nohup "$BIN" start > "$STAGE/serve.log" 2>&1 &
SRV=$!
for i in $(seq 1 60); do curl -sf "http://127.0.0.1:$PORT/health" >/dev/null && break; sleep 0.5; done
MK=$(/usr/bin/sqlite3 "$STAGE/data/lintasan.db" "SELECT value FROM settings WHERE key='master_key';")

echo "--- settings route chunk (31) over HTTP"
code=$(curl -s -o /tmp/s31.js -w '%{http_code}' "http://127.0.0.1:$PORT/_app/immutable/nodes/31.xuc7dB-B.js")
echo "  http=$code bytes=$(/usr/bin/wc -c < /tmp/s31.js)"
/usr/bin/grep -c "Spend expiry soonest first" /tmp/s31.js | /usr/bin/sed 's/^/  toggle text occurrences: /'
/usr/bin/grep -c "subscription_rotation_enabled" /tmp/s31.js | /usr/bin/sed 's/^/  setting key occurrences: /'

echo "--- connections route chunk (9) over HTTP"
code=$(curl -s -o /tmp/s9.js -w '%{http_code}' "http://127.0.0.1:$PORT/_app/immutable/nodes/9.C1Wd27cc.js")
echo "  http=$code bytes=$(/usr/bin/wc -c < /tmp/s9.js)"
/usr/bin/grep -c "conn-credit-hits" /tmp/s9.js | /usr/bin/sed 's/^/  badge class occurrences: /'
/usr/bin/grep -c "subscription_ends_at" /tmp/s9.js | /usr/bin/sed 's/^/  expiry field occurrences: /'

echo "--- CSS over HTTP"
code=$(curl -s -o /tmp/s9.css -w '%{http_code}' "http://127.0.0.1:$PORT/_app/immutable/assets/9.BlSzvSMw.css")
echo "  http=$code"
/usr/bin/grep -c "conn-credit-hits" /tmp/s9.css | /usr/bin/sed 's/^/  badge rule occurrences: /'

echo "--- API evidence"
curl -s "http://127.0.0.1:$PORT/api/connections" -H "Authorization: Bearer $MK" -o /tmp/conns.json -w '  http=%{http_code} bytes=%{size_download}\n'
/usr/bin/grep -o "subscription_ends_at" /tmp/conns.json | /usr/bin/wc -l | /usr/bin/sed 's/^/  subscription_ends_at fields: /'

kill $SRV 2>/dev/null; wait $SRV 2>/dev/null
