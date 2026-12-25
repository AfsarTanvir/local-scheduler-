#!/usr/bin/env bash
# Browser test of the dashboard: builds the server from this checkout, starts
# it with a fresh database, headless Chrome and a fake AI provider, and
# runs ui_check.mjs.
#
#   ./scripts/e2e/ui.sh
#
# Needs: go, node 22+ (for its built-in WebSocket), curl and Chrome or
# Chromium (set CHROME to its path if it is not found). Not part of
# `go test`, because it needs a browser. Set UI_SHOTS=<folder> to keep
# screenshots of the form and pages.
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../.." && pwd)
WORK=$(mktemp -d)
PORT=${E2E_PORT:-18300}
DEBUG_PORT=${E2E_DEBUG_PORT:-19333}
AI_PORT=${E2E_AI_PORT:-18301}
SHOTS=${UI_SHOTS:-$WORK/shots}
mkdir -p "$SHOTS"

CHROME=${CHROME:-}
if [ -z "$CHROME" ]; then
	for c in google-chrome google-chrome-stable chromium chromium-browser; do
		command -v "$c" >/dev/null && CHROME=$c && break
	done
fi
if [ -z "$CHROME" ]; then
	echo "SKIP  no Chrome or Chromium found; set CHROME=/path/to/chrome"
	exit 0
fi

(cd "$ROOT" && go build -o "$WORK/scheduler" ./cmd/local-scheduler) || exit 1
# The assistant talks to a fake Gemini, so no key or quota is needed.
node "$HERE/fake_gemini.mjs" "$AI_PORT" >"$WORK/ai.log" 2>&1 &
AP=$!
AI_REQUESTS_PER_MINUTE=0 AI_KEYS_SECRET=ui-check-secret-0123456789-0123456789 AI_PROVIDER=gemini AI_API_KEY=fake AI_MODEL=fake AI_BASE_URL=http://127.0.0.1:$AI_PORT \
API_KEY=ui-admin ADMIN_EMAIL=owner@ui.test ADMIN_PASSWORD='ui check password 1' \
	LISTEN_ADDR=127.0.0.1:$PORT DB_PATH=$WORK/scheduler.db "$WORK/scheduler" >"$WORK/server.log" 2>&1 &
SP=$!
"$CHROME" --headless=new --disable-gpu --no-first-run --no-default-browser-check \
	--user-data-dir="$WORK/chrome" --remote-debugging-port="$DEBUG_PORT" \
	--remote-allow-origins="http://127.0.0.1:$DEBUG_PORT" about:blank >"$WORK/chrome.log" 2>&1 &
CP=$!
cleanup() {
	kill "$SP" "$CP" "$AP" 2>/dev/null
	wait 2>/dev/null
	# Chrome's helper processes can write to its profile for a moment after
	# it is stopped; delete until the folder stays gone.
	for _ in $(seq 20); do
		rm -rf "$WORK" 2>/dev/null
		sleep 0.2
		[ -e "$WORK" ] || break
	done
}
trap cleanup EXIT

for _ in $(seq 100); do
	curl -s "localhost:$PORT/health" >/dev/null && curl -s "localhost:$DEBUG_PORT/json/version" >/dev/null && break
	sleep 0.1
done
A=(-H "Authorization: Bearer ui-admin")
curl -s "${A[@]}" -o /dev/null -X POST "localhost:$PORT/applications" -d '{"name":"billing"}'
curl -s "${A[@]}" -o /dev/null -X POST "localhost:$PORT/users" -d '{"email":"viewer@ui.test","password":"viewer password 12","role":"viewer"}'

node "$HERE/ui_check.mjs" "$DEBUG_PORT" "http://127.0.0.1:$PORT" "$SHOTS"
STATUS=$?
if grep -q ' ERROR ' "$WORK/server.log"; then
	echo "FAIL  errors in the server log:"
	grep ' ERROR ' "$WORK/server.log"
	STATUS=1
fi
# The keys the test saved must not be readable in the log or the database.
if grep -aq 'uicheckkey' "$WORK"/server.log "$WORK"/scheduler.db*; then
	echo "FAIL  a user's AI key is in the log or, unencrypted, in the database"
	STATUS=1
fi
exit $STATUS
