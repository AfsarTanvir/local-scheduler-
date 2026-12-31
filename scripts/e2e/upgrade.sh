#!/usr/bin/env bash
# Upgrade test: an older version creates jobs and runs, then the current
# code opens the same database. Checks that nothing is lost and that the
# scheduler keeps working.
#
#   ./scripts/e2e/upgrade.sh          # old version = main
#   ./scripts/e2e/upgrade.sh v0.2.0   # or any git ref
#
# Needs: go, git, curl, python3. Takes about 15 seconds.
# Exit code is 0 when every check passes.
set -u

OLD_REF=${1:-main}
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../.." && pwd)
WORK=$(mktemp -d)
PORT=${E2E_PORT:-18190}
API=http://localhost:$PORT
export DB_PATH=$WORK/scheduler.db PORT

PASS=0
FAIL=0
SRV=

check() { # check "description" command args...
	local name=$1
	shift
	if "$@" >/dev/null 2>&1; then
		echo "PASS  $name"
		PASS=$((PASS + 1))
	else
		echo "FAIL  $name"
		FAIL=$((FAIL + 1))
	fi
}
eq() { [ "$1" = "$2" ]; }
json() { python3 -c "import json, sys; d = json.load(sys.stdin); print($1)"; }

start() { # start <binary>
	"$1" >>"$WORK/server.log" 2>&1 &
	SRV=$!
	for _ in $(seq 50); do
		curl -s "$API/health" >/dev/null && return
		sleep 0.1
	done
	echo "server did not start, log:"
	cat "$WORK/server.log"
	exit 1
}
stop() {
	kill "$SRV" 2>/dev/null
	wait "$SRV" 2>/dev/null
	SRV=
}
cleanup() {
	[ -n "$SRV" ] && stop
	rm -rf "$WORK"
}
trap cleanup EXIT

echo "--- build $OLD_REF and the current code"
mkdir "$WORK/old"
git -C "$ROOT" archive "$OLD_REF" | tar -x -C "$WORK/old" || exit 1
(cd "$WORK/old" && go build -o "$WORK/old-bin" ./cmd/local-scheduler) || exit 1
(cd "$ROOT" && go build -o "$WORK/new-bin" ./cmd/local-scheduler) || exit 1

echo "--- old version: create jobs and let one run"
start "$WORK/old-bin"
# Port 1 refuses connections, so every run fails fast without a fake API.
# retries 0, so a failed run does not wait 10 s for a retry; versions from
# before retries refuse that field, so try again without it.
TICK=$(curl -s -X POST "$API/jobs" -d '{"name":"tick","schedule":"@every 1s","type":"http","retries":0,"http":{"url":"http://127.0.0.1:1/x"}}' | json 'd.get("id", "")')
[ -z "$TICK" ] && TICK=$(curl -s -X POST "$API/jobs" -d '{"name":"tick","schedule":"@every 1s","type":"http","http":{"url":"http://127.0.0.1:1/x"}}' | json 'd["id"]')
ONCE=$(curl -s -X POST "$API/jobs" -d '{"name":"once","runAt":"2030-01-01T09:00:00.123Z","type":"http","http":{"url":"http://127.0.0.1:1/x"}}' | json 'd["id"]')
PAUSED=$(curl -s -X POST "$API/jobs" -d '{"name":"paused","schedule":"0 2 * * *","type":"http","http":{"url":"http://127.0.0.1:1/x"}}' | json 'd["id"]')
curl -s -X POST "$API/jobs/$PAUSED/pause" >/dev/null
sleep 3.5
stop
# Text ("2030-...") in old versions, Unix milliseconds in newer ones.
CREATED_ONCE=$(cd "$WORK" && python3 -c "
import sqlite3, datetime
v = sqlite3.connect('scheduler.db').execute(\"select created_at from jobs where id='$ONCE'\").fetchone()[0]
print(datetime.datetime.fromtimestamp(v / 1000, datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%S') if isinstance(v, int) else v)")
OLD_SCHEMA=$(cd "$WORK" && python3 -c "import sqlite3; print(sqlite3.connect('scheduler.db').execute('pragma user_version').fetchone()[0])")
OLD_COUNT=$(cd "$WORK" && python3 -c "
import sqlite3; print(sqlite3.connect('scheduler.db').execute(\"select count(*) from runs where job_id='$TICK'\").fetchone()[0])")
check "old version recorded runs" test "$OLD_COUNT" -ge 2

echo "--- current code: open the same database"
start "$WORK/new-bin"
check "all 3 jobs are still there" eq "$(curl -s "$API/jobs" | json 'len(d)')" 3
check "one-time job keeps its time to the millisecond" \
	eq "$(curl -s "$API/jobs/$ONCE" | json 'd["nextRunAt"]')" "2030-01-01T09:00:00.123Z"
check "created time is kept" \
	eq "$(curl -s "$API/jobs/$ONCE" | json 'd["createdAt"][:19]')" "${CREATED_ONCE:0:19}"
check "paused job is still paused" eq "$(curl -s "$API/jobs/$PAUSED" | json 'd["enabled"]')" False
check "old runs are kept" test "$(curl -s "$API/jobs/$TICK/runs?limit=100" | json 'len(d)')" -ge "$OLD_COUNT"
sleep 2.5
RUNS=$(curl -s "$API/jobs/$TICK/runs?limit=100")
check "the scheduler keeps running the job" test "$(echo "$RUNS" | json 'len(d)')" -gt "$OLD_COUNT"
check "new run ids continue after the old ones" \
	test "$(echo "$RUNS" | json 'd[0]["id"]')" -gt "$OLD_COUNT"
check "no errors in the log" bash -c "! grep -q 'level=ERROR\|ERROR' '$WORK/server.log'"
stop

echo "--- old version refuses the upgraded database"
NEW_SCHEMA=$(cd "$WORK" && python3 -c "import sqlite3; print(sqlite3.connect('scheduler.db').execute('pragma user_version').fetchone()[0])")
if [ "$NEW_SCHEMA" = "$OLD_SCHEMA" ]; then
	echo "SKIP  same schema ($OLD_SCHEMA) in $OLD_REF and the current code: nothing to refuse"
else
	"$WORK/old-bin" >"$WORK/refused.log" 2>&1 &
	P=$!
	# It should exit by itself; a busy machine can need more than a second.
	for _ in $(seq 100); do
		kill -0 "$P" 2>/dev/null || break
		sleep 0.1
	done
	check "old binary stops by itself" bash -c "! kill -0 $P"
	kill "$P" 2>/dev/null
	wait "$P" 2>/dev/null
	check "old binary gives a clear message" grep -q "newer than this program" "$WORK/refused.log"
fi

echo
echo "RESULT: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
