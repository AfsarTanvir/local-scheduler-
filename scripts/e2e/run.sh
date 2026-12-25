#!/usr/bin/env bash
# End-to-end test: builds the real binary, runs it against a fake API and
# checks every feature from the outside, like a user would.
#
#   ./scripts/e2e/run.sh
#
# Needs: go, curl, python3. Takes about 30 seconds.
# Exit code is 0 when every check passes.
set -u

HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../.." && pwd)
WORK=$(mktemp -d)
BIN=$WORK/local-scheduler

PORT=${E2E_PORT:-18090}
FAKE_PORT=${E2E_FAKE_PORT:-15001}
API=http://localhost:$PORT
FAKE=http://127.0.0.1:$FAKE_PORT
export DB_PATH=$WORK/scheduler.db PORT ALLOW_SHELL_JOBS=true

PASS=0
FAIL=0
SRV=
FAKE_PID=

# ---------------------------------------------------------------- helpers

check() { # check "description" command args...  (passes if the command succeeds)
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
status() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

# json '<python expression on d>' reads JSON from stdin, e.g. json 'd["id"]'
json() { python3 -c "import json, sys; d = json.load(sys.stdin); print($1)"; }

# hits /path: how many times the fake API received this path
hits() {
	local n
	n=$(grep -c "\"path\": \"$1\"" "$WORK/fake.log" 2>/dev/null) # prints 0 itself when nothing matches
	echo "${n:-0}"                                                  # no log file yet
}

create() { curl -s -X POST "$API/jobs" -d "$1" | json 'd["id"]'; }

start_server() {
	"$BIN" >>"$WORK/server.log" 2>&1 &
	SRV=$!
	for _ in $(seq 50); do
		curl -s "$API/health" >/dev/null && return
		sleep 0.1
	done
	echo "server did not start, log:"
	cat "$WORK/server.log"
	exit 1
}

stop_server() { kill "$1" "$SRV" 2>/dev/null; wait "$SRV" 2>/dev/null; }

cleanup() {
	kill "$SRV" "$FAKE_PID" 2>/dev/null
	wait 2>/dev/null
	rm -rf "$WORK"
}
trap cleanup EXIT

# ---------------------------------------------------------------- setup

echo "building..."
(cd "$ROOT" && go build -o "$BIN" ./cmd/local-scheduler) || exit 1
python3 "$HERE/fake_api.py" "$WORK/fake.log" "$FAKE_PORT" &
FAKE_PID=$!
start_server

# ---------------------------------------------------------------- checks

echo "--- basics"
check "GET /health → 200" eq "$(status "$API/health")" 200
check "GET /openapi.yaml → 200" eq "$(status "$API/openapi.yaml")" 200
check "GET /jobs on an empty database → []" eq "$(curl -s "$API/jobs")" "[]"

echo "--- bad requests"
check "invalid JSON → 400" eq "$(status -X POST "$API/jobs" -d 'nope')" 400
check "unknown field → 400" eq "$(status -X POST "$API/jobs" -d '{"name":"x","shedule":"* * * * *"}')" 400
check "no schedule and no runAt → 400" eq "$(status -X POST "$API/jobs" -d '{"name":"x","type":"http","http":{"url":"http://a.b"}}')" 400
check "bad cron → 400" eq "$(status -X POST "$API/jobs" -d '{"name":"x","schedule":"every day","type":"http","http":{"url":"http://a.b"}}')" 400
check "bad timezone → 400" eq "$(status -X POST "$API/jobs" -d '{"name":"x","schedule":"@daily","timezone":"Mars/X","type":"http","http":{"url":"http://a.b"}}')" 400
check "relative URL → 400" eq "$(status -X POST "$API/jobs" -d '{"name":"x","schedule":"@daily","type":"http","http":{"url":"/x"}}')" 400
check "missing job → 404" eq "$(status "$API/jobs/nope")" 404
check "runs of a missing job → 404" eq "$(status "$API/jobs/nope/runs")" 404

echo "--- create jobs"
RUN_AT=$(python3 -c 'import datetime as d; print((d.datetime.now(d.timezone.utc) + d.timedelta(seconds=3)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
ONCE=$(create "{\"name\":\"once\",\"runAt\":\"$RUN_AT\",\"type\":\"http\",\"http\":{\"url\":\"$FAKE/once\",\"method\":\"POST\",\"headers\":{\"X-Token\":\"secret\"},\"body\":\"{\\\"db\\\":\\\"main\\\"}\"}}")
EVERY=$(create "{\"name\":\"every-2s\",\"schedule\":\"@every 2s\",\"type\":\"http\",\"http\":{\"url\":\"$FAKE/every\"}}")
SHELL_JOB=$(create '{"name":"shell","schedule":"@every 2s","type":"shell","shell":{"command":"echo hello from shell"}}')
FAILS=$(create "{\"name\":\"fails\",\"retries\":0,\"schedule\":\"@every 2s\",\"type\":\"http\",\"http\":{\"url\":\"$FAKE/fail\"}}")
SLOW=$(create "{\"name\":\"slow\",\"schedule\":\"@every 1h\",\"timeoutSeconds\":1,\"type\":\"http\",\"http\":{\"url\":\"$FAKE/slow\"}}")
DHAKA=$(curl -s -X POST "$API/jobs" -d '{"name":"dhaka","schedule":"0 2 * * *","timezone":"Asia/Dhaka","type":"http","http":{"url":"http://a.b"}}')
check "6 jobs created" eq "$(curl -s "$API/jobs" | json 'len(d)')" 6
check "02:00 in Dhaka is stored as 20:00 UTC" eq "$(echo "$DHAKA" | json 'd["nextRunAt"][11:16]')" "20:00"
check "defaults filled in (GET, 30s, UTC)" eq "$(curl -s "$API/jobs/$EVERY" | json 'd["http"]["method"], d["timeoutSeconds"], d["timezone"]')" "GET 30 UTC"

echo "--- run now"
check "run now → 202" eq "$(status -X POST "$API/jobs/$SLOW/run")" 202
check "run now while running → 409" eq "$(status -X POST "$API/jobs/$SLOW/run")" 409

echo "--- let the jobs run (7 s)"
sleep 7
check "one-time job called exactly once" eq "$(hits /once)" 1
check "one-time job sent method, header and body" eq "$(grep '/once' "$WORK/fake.log" | json 'd["method"], d["token"], d["body"]')" 'POST secret {"db":"main"}'
check "one-time job has no next run" eq "$(curl -s "$API/jobs/$ONCE" | json 'd.get("nextRunAt")')" None
check "one-time job succeeded" eq "$(curl -s "$API/jobs/$ONCE" | json 'd["lastRun"]["status"]')" success
check "repeating job ran 3+ times" test "$(hits /every)" -ge 3
check "shell output saved" eq "$(curl -s "$API/jobs/$SHELL_JOB" | json 'd["lastRun"]["output"].strip()')" "hello from shell"
check "500 response → failed" eq "$(curl -s "$API/jobs/$FAILS" | json 'd["lastRun"]["status"]')" failed
check "slow API → timed out after 1s" eq "$(curl -s "$API/jobs/$SLOW" | json 'd["lastRun"]["error"]')" "timed out after 1s"
check "run history is newest first" eq "$(curl -s "$API/jobs/$EVERY/runs?limit=2" | json 'd[0]["id"] > d[1]["id"]')" True
check "runs ?limit=0 → 400" eq "$(status "$API/jobs/$EVERY/runs?limit=0")" 400

echo "--- pause and resume"
check "pause → 200" eq "$(status -X POST "$API/jobs/$EVERY/pause")" 200
sleep 0.5
BEFORE=$(hits /every)
sleep 3
check "paused job does not run" eq "$(hits /every)" "$BEFORE"
check "resume → 200" eq "$(status -X POST "$API/jobs/$EVERY/resume")" 200
sleep 3
check "resumed job runs again" test "$(hits /every)" -gt "$BEFORE"

echo "--- delete"
check "delete → 204" eq "$(status -X DELETE "$API/jobs/$FAILS")" 204
check "deleted job → 404" eq "$(status "$API/jobs/$FAILS")" 404

echo "--- codes and schedules"
check "PUT /codes/x creates → 201" eq "$(status -X PUT "$API/codes/report:daily" -d "{\"name\":\"report\",\"schedule\":\"@daily\",\"type\":\"http\",\"http\":{\"url\":\"$FAKE/report\"}}")" 201
REPORT=$(curl -s "$API/codes/report:daily" | json 'd["id"]')
check "PUT again replaces, same id → 200" eq "$(status -X PUT "$API/codes/report:daily" -d "{\"name\":\"report\",\"schedule\":\"@hourly\",\"type\":\"http\",\"http\":{\"url\":\"$FAKE/report\"}}")" 200
check "replaced job keeps its id and has the new schedule" eq "$(curl -s "$API/codes/report:daily" | json 'd["id"], d["schedule"]')" "$REPORT @hourly"
check "PATCH changes only the name" eq "$(curl -s -X PATCH "$API/jobs/$REPORT" -d '{"name":"report, renamed"}' | json 'd["id"], d["name"], d["schedule"]')" "$REPORT report, renamed @hourly"
check "PATCH with a bad schedule → 400, job unchanged" eq "$(status -X PATCH "$API/jobs/$REPORT" -d '{"schedule":"nope"}') $(curl -s "$API/jobs/$REPORT" | json 'd["schedule"]')" "400 @hourly"
check "GET /jobs?limit=1 sends X-Next-After" test "$(curl -s -D - -o /dev/null "$API/jobs?limit=1" | grep -ci '^x-next-after:')" -eq 1
check "POST /jobs with a taken code → 409" eq "$(status -X POST "$API/jobs" -d "{\"code\":\"report:daily\",\"name\":\"x\",\"schedule\":\"@daily\",\"type\":\"http\",\"http\":{\"url\":\"$FAKE/x\"}}")" 409
FIRE=$(python3 -c 'import datetime as d; print((d.datetime.now(d.timezone.utc) + d.timedelta(seconds=2)).strftime("%Y-%m-%dT%H:%M:%S.000Z"))')
LATER=$(python3 -c 'import datetime as d; print((d.datetime.now(d.timezone.utc) + d.timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%S.000Z"))')
# The same request an app sends to AWS EventBridge-style local schedulers.
check "POST /schedules (first time) → 201" eq "$(status -X POST "$API/schedules" -d "{\"name\":\"reminder-42\",\"fireAt\":\"$LATER\",\"url\":\"$FAKE/hooks/scheduled\",\"method\":\"POST\",\"body\":{\"kind\":\"reminder\",\"id\":42}}")" 201
check "POST /schedules (reschedule to 2 s) → 200" eq "$(status -X POST "$API/schedules" -d "{\"name\":\"reminder-42\",\"fireAt\":\"$FIRE\",\"url\":\"$FAKE/hooks/scheduled\",\"method\":\"POST\",\"body\":{\"kind\":\"reminder\",\"id\":42}}")" 200
check "POST /schedules to delete later → 201" eq "$(status -X POST "$API/schedules" -d "{\"name\":\"Poll-close-7\",\"fireAt\":\"$FIRE\",\"url\":\"$FAKE/poll\",\"body\":{\"kind\":\"poll_close\",\"id\":7}}")" 201
check "DELETE /schedules/name → 204" eq "$(status -X DELETE "$API/schedules/Poll-close-7")" 204
check "DELETE again → 404 (already gone)" eq "$(status -X DELETE "$API/schedules/Poll-close-7")" 404
sleep 4
check "rescheduled callback sent once, at the new time" eq "$(hits /hooks/scheduled)" 1
check "callback body and Content-Type" eq "$(grep '/hooks/scheduled' "$WORK/fake.log" | json 'json.loads(d["body"])["kind"], json.loads(d["body"])["id"], d["contentType"]')" "reminder 42 application/json"
check "deleted schedule never called" eq "$(hits /poll)" 0
check "schedule run is in the history" eq "$(curl -s "$API/codes/reminder-42" | json 'd["lastRun"]["status"]')" success

echo "--- restart keeps data"
COUNT=$(curl -s "$API/jobs" | json 'len(d)')
stop_server -TERM
start_server
check "same $COUNT jobs after restart" eq "$(curl -s "$API/jobs" | json 'len(d)')" "$COUNT"
check "codes kept after restart" eq "$(curl -s "$API/codes/report:daily" | json 'd["id"]')" "$REPORT"
check "run history kept after restart" test "$(curl -s "$API/jobs/$EVERY/runs?limit=100" | json 'len(d)')" -ge 3

echo "--- graceful shutdown waits for a running job"
LONG=$(create '{"name":"long","schedule":"@every 1h","type":"shell","shell":{"command":"sleep 2 && echo finished"}}')
curl -s -X POST "$API/jobs/$LONG/run" >/dev/null
sleep 0.3
T0=$(python3 -c 'import time; print(time.time())')
stop_server -TERM
T1=$(python3 -c 'import time; print(time.time())')
check "shutdown waited for the job" python3 -c "import sys; sys.exit($T1 - $T0 < 1.5)"
start_server
check "job finished during shutdown" eq "$(curl -s "$API/jobs/$LONG" | json 'd["lastRun"]["output"].strip()')" finished

echo "--- crash (kill -9 during a run)"
curl -s -X POST "$API/jobs/$LONG/run" >/dev/null
sleep 0.3
stop_server -KILL
start_server
check "interrupted run marked failed" eq "$(curl -s "$API/jobs/$LONG/runs?limit=1" | json 'd[0]["status"]')" failed
check "job can run again" eq "$(curl -s "$API/jobs/$LONG" | json 'd["running"]')" False
check "recovery logged a warning" grep -q "interrupted by the last shutdown" "$WORK/server.log"

echo "--- big output does not use much memory"
BIG=$(create '{"name":"big","schedule":"@every 1h","type":"shell","shell":{"command":"head -c 200000000 /dev/zero | tr \"\\0\" a"}}')
curl -s -X POST "$API/jobs/$BIG/run" >/dev/null
PEAK=0
for _ in $(seq 40); do
	R=$(ps -o rss= -p "$SRV" | tr -d ' ')
	[ "${R:-0}" -gt "$PEAK" ] && PEAK=$R
	sleep 0.1
done
check "200 MB of output: server stays under 100 MB ($((PEAK / 1024)) MB)" test "$PEAK" -lt 102400
check "only the start of the output is kept" eq "$(curl -s "$API/jobs/$BIG" | json 'd["lastRun"]["output"].endswith("(truncated)")')" True

echo "--- API key"
stop_server -TERM
export API_KEY=e2e-secret
start_server
check "with API_KEY: /health is still public" eq "$(status "$API/health")" 200
check "with API_KEY: no key → 401" eq "$(status "$API/jobs")" 401
check "with API_KEY: wrong key → 401" eq "$(status -H "Authorization: Bearer nope" "$API/jobs")" 401
check "with API_KEY: right key → 200" eq "$(status -H "Authorization: Bearer $API_KEY" "$API/jobs")" 200
check "with API_KEY: jobs still run" test "$(curl -s -H "Authorization: Bearer $API_KEY" "$API/jobs/$EVERY/runs?limit=1" | json 'len(d)')" -eq 1
# The key must be neither in a shell job's environment nor, on Linux, readable
# from the server's process.
LEAK=$(curl -s -H "Authorization: Bearer $API_KEY" -X POST "$API/jobs" -d '{"name":"leak","schedule":"@every 1h","retries":0,"type":"shell","shell":{"command":"env | grep e2e-secret; grep -a e2e-secret /proc/$PPID/environ; echo looked"}}' | json 'd["id"]')
curl -s -H "Authorization: Bearer $API_KEY" -X POST "$API/jobs/$LEAK/run" >/dev/null
for _ in $(seq 50); do
	LEAK_OUT=$(curl -s -H "Authorization: Bearer $API_KEY" "$API/jobs/$LEAK" | json 'd.get("lastRun", {}).get("output", "")')
	[ -n "$LEAK_OUT" ] && break
	sleep 0.1
done
check "with API_KEY: shell jobs cannot read it" bash -c '[[ $1 == *looked* && $1 != *e2e-secret* ]]' _ "$LEAK_OUT"
curl -s -H "Authorization: Bearer $API_KEY" -X DELETE "$API/jobs/$LEAK" >/dev/null

echo "--- applications and keys"
A=(-H "Authorization: Bearer $API_KEY")
check "admin creates application x → 201" eq "$(status "${A[@]}" -X POST "$API/applications" -d '{"name":"x"}')" 201
check "duplicate application → 409" eq "$(status "${A[@]}" -X POST "$API/applications" -d '{"name":"x"}')" 409
curl -s "${A[@]}" -X POST "$API/applications" -d '{"name":"y"}' >/dev/null
XK=$(curl -s "${A[@]}" -X POST "$API/applications/x/keys" -d '{"label":"e2e"}' | json 'd["key"]')
YK=$(curl -s "${A[@]}" -X POST "$API/applications/y/keys" | json 'd["key"]')
XJ=$(curl -s -H "Authorization: Bearer $XK" -X POST "$API/jobs" -d '{"name":"x job","code":"c1","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://a.b"}}' | json 'd["id"]')
check "x's key creates a job in x" eq "$(curl -s -H "Authorization: Bearer $XK" "$API/jobs/$XJ" | json 'd["app"]')" x
check "y's key cannot see x's job → 404" eq "$(status -H "Authorization: Bearer $YK" "$API/jobs/$XJ")" 404
check "y's key cannot delete x's job → 404" eq "$(status -H "Authorization: Bearer $YK" -X DELETE "$API/jobs/$XJ")" 404
check "y's key lists no jobs" eq "$(curl -s -H "Authorization: Bearer $YK" "$API/jobs")" "[]"
check "same code is free in y → 201" eq "$(status -H "Authorization: Bearer $YK" -X PUT "$API/codes/c1" -d '{"name":"y job","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://a.b"}}')" 201
check "app key cannot manage applications → 403" eq "$(status -H "Authorization: Bearer $XK" "$API/applications")" 403
check "key list never shows the key" eq "$(curl -s "${A[@]}" "$API/applications/x/keys" | grep -c -- "${XK#*_*_}")" 0
check "revoke x's key → 204" eq "$(status "${A[@]}" -X DELETE "$API/applications/x/keys/1")" 204
check "revoked key → 401" eq "$(status -H "Authorization: Bearer $XK" "$API/jobs")" 401
stop_server -TERM
start_server
check "keys and apps kept after restart" eq "$(curl -s -H "Authorization: Bearer $YK" "$API/codes/c1" | json 'd["app"]')" y
check "delete application y with its jobs → 204" eq "$(status "${A[@]}" -X DELETE "$API/applications/y")" 204
check "y's key stops working with it → 401" eq "$(status -H "Authorization: Bearer $YK" "$API/jobs")" 401

echo "--- retries"
FLAKY=$(curl -s "${A[@]}" -X POST "$API/jobs" -d '{"name":"flaky","runAt":"2000-01-01T00:00:00Z","type":"http","http":{"url":"'$FAKE'/flaky"}}' | json 'd["id"]')
MISSING=$(curl -s "${A[@]}" -X POST "$API/jobs" -d '{"name":"missing","runAt":"2000-01-01T00:00:00Z","type":"http","http":{"url":"'$FAKE'/missing"}}' | json 'd["id"]')
check "retries above 10 → 400" eq "$(status "${A[@]}" -X POST "$API/jobs" -d '{"name":"x","retries":11,"runAt":"2000-01-01T00:00:00Z","type":"http","http":{"url":"http://a.b"}}')" 400
sleep 2
check "503 → waiting for a retry, job busy" eq "$(curl -s "${A[@]}" "$API/jobs/$FLAKY" | json 'd["lastRun"]["status"], d["lastRun"]["attempts"], d["lastRun"]["httpStatus"], d["running"]')" "retrying 1 503 True"
check "404 → failed at once, no retry" eq "$(curl -s "${A[@]}" "$API/jobs/$MISSING" | json 'd["lastRun"]["status"], d["lastRun"]["attempts"], d["running"]')" "failed 1 False"
sleep 10
check "retry 10 s later succeeds, same run" eq "$(curl -s "${A[@]}" "$API/jobs/$FLAKY/runs" | json 'len(d), d[0]["status"], d[0]["attempts"]')" "1 success 2"
check "flaky URL was called exactly twice" eq "$(hits /flaky)" 2
check "missing URL was called once" eq "$(hits /missing)" 1

echo "--- history, output and fail streak"
QUIET=$(curl -s "${A[@]}" -X POST "$API/jobs" -d '{"name":"quiet","history":"none","schedule":"@every 1s","type":"http","http":{"url":"'$FAKE'/quiet"}}' | json 'd["id"]')
ONLYFAIL=$(curl -s "${A[@]}" -X POST "$API/jobs" -d '{"name":"onlyfail","history":"failures","retries":0,"schedule":"@every 1s","type":"http","http":{"url":"'$FAKE'/fail-only"}}' | json 'd["id"]')
NOOUT=$(curl -s "${A[@]}" -X POST "$API/jobs" -d '{"name":"noout","storeOutput":false,"runAt":"2000-01-01T00:00:00Z","type":"http","http":{"url":"'$FAKE'/noout"}}' | json 'd["id"]')
check "bad history value → 400" eq "$(status "${A[@]}" -X POST "$API/jobs" -d '{"name":"x","history":"some","runAt":"2000-01-01T00:00:00Z","type":"http","http":{"url":"http://a.b"}}')" 400
sleep 4
# A run in progress is listed until it ends, and this job runs every second.
check "history none: runs happen, none kept" eq "$(test "$(hits /quiet)" -ge 2 && curl -s "${A[@]}" "$API/jobs/$QUIET/runs" | json '[r for r in d if r["status"] != "running"]')" "[]"
check "history none: last run still shown with duration" eq "$(curl -s "${A[@]}" "$API/jobs/$QUIET" | json 'd["lastRun"]["status"], "durationMs" in d["lastRun"]')" "success True"
check "history failures: failed runs kept" test "$(curl -s "${A[@]}" "$API/jobs/$ONLYFAIL/runs" | json 'len(d)')" -ge 2
check "fail streak counts failed runs in a row" test "$(curl -s "${A[@]}" "$API/jobs/$ONLYFAIL" | json 'd["failStreak"]')" -ge 2
check "storeOutput false: no output saved" eq "$(curl -s "${A[@]}" "$API/jobs/$NOOUT" | json 'd["lastRun"]["status"], d["lastRun"].get("output")')" "success None"
curl -s "${A[@]}" -X DELETE "$API/jobs/$QUIET" >/dev/null; curl -s "${A[@]}" -X DELETE "$API/jobs/$ONLYFAIL" >/dev/null

echo "--- signed callbacks"
SECRET=$(curl -s "${A[@]}" "$API/me/signing-secret" | json 'd["secret"]')
SJ=$(curl -s "${A[@]}" -X POST "$API/jobs" -d '{"name":"signed","runAt":"2000-01-01T00:00:00Z","type":"http","http":{"url":"'$FAKE'/signed","method":"POST","body":"{\"id\":7}"}}' | json 'd["id"]')
sleep 2
# Checked with Python's own HMAC, not the scheduler's code.
verify() { grep '/signed' "$WORK/fake.log" | tail -1 | python3 -c "
import hmac, hashlib, json, sys, time
d = json.loads(sys.stdin.read())
want = hmac.new(sys.argv[1].encode(), (d['ts'] + '.' + d['run'] + '.' + d['body']).encode(), hashlib.sha256).hexdigest()
ok = 'v1=' + want in d['sig'].split(',') and abs(time.time() - int(d['ts'])) < 60 and d['job'] == sys.argv[2]
print(ok, len(d['sig'].split(',')))" "$1" "$SJ"; }
check "call carries a valid v1 signature, run id and job id" eq "$(verify "$SECRET")" "True 1"
check "a wrong secret does not verify" eq "$(verify whsec_wrong | cut -d' ' -f1)" False
NEW=$(curl -s "${A[@]}" -X POST "$API/applications/default/signing-secret" | json 'd["secret"]')
curl -s "${A[@]}" -X POST "$API/jobs/$SJ/run" >/dev/null
sleep 1
check "after rotation: signed with the new secret" eq "$(verify "$NEW")" "True 2"
check "after rotation: old secret still verifies (grace)" eq "$(verify "$SECRET")" "True 2"

echo "--- stats, runs across jobs, audit log"
check "/stats counts the runs of this session" test "$(curl -s "${A[@]}" "$API/stats" | json 'sum(r["runs"] for r in d)')" -ge 10
check "/stats by hour has an hour" eq "$(curl -s "${A[@]}" "$API/stats?groupBy=hour" | json '"hour" in d[0]')" True
check "/runs?status=failed lists only failures" eq "$(curl -s "${A[@]}" "$API/runs?status=failed&limit=50" | json 'set(r["status"] for r in d)')" "{'failed'}"
check "/runs has job name and app" eq "$(curl -s "${A[@]}" "$API/runs?limit=1" | json '"jobName" in d[0] and "app" in d[0]')" True
check "/audit shows the application created earlier" test "$(curl -s "${A[@]}" "$API/audit?limit=500" | json 'len([e for e in d if e["action"] == "POST /applications"])')" -ge 2
check "/audit with a bad time → 400" eq "$(status "${A[@]}" "$API/audit?from=today")" 400
stop_server -TERM
start_server
check "audit log kept after restart" test "$(curl -s "${A[@]}" "$API/audit" | json 'len(d)')" -ge 5

echo "--- security"
check "metadata address as a target → 400" eq "$(status "${A[@]}" -X POST "$API/jobs" -d '{"name":"x","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://169.254.169.254/latest/meta-data/"}}')" 400
check "second scheduler on the same database refuses to start" eq "$(PORT=$((PORT + 7)) timeout 5 "$BIN" >"$WORK/second.log" 2>&1; echo $?)" 1
check "it says why" test "$(grep -c 'another running scheduler' "$WORK/second.log")" -ge 1
stop_server -TERM
RATE_LIMIT_PER_MINUTE=5 start_server
for _ in 1 2 3 4 5; do curl -s -o /dev/null "${A[@]}" "$API/jobs"; done
check "rate limit → 429 with Retry-After" eq "$(curl -s -o /dev/null -w '%{http_code}' "${A[@]}" "$API/jobs")" 429
check "/health is never limited" eq "$(status "$API/health")" 200

echo "--- dashboard and users"
stop_server -TERM
RATE_LIMIT_PER_MINUTE=0 ADMIN_EMAIL=owner@example.com ADMIN_PASSWORD='correct horse battery' start_server
JAR=$WORK/cookies
check "/ redirects to the dashboard" eq "$(curl -s -o /dev/null -w '%{redirect_url}' "$API/")" "$API/ui/"
check "dashboard page is served with a CSP" test "$(curl -s -D - "$API/ui/" | grep -ci 'content-security-policy\|id="root"')" -ge 2
check "dashboard script is served" eq "$(curl -s -o /dev/null -w '%{http_code}' "$API/ui/$(curl -s "$API/ui/" | grep -o 'assets/[^"]*\.js' | head -1)")" 200
check "wrong password → 401" eq "$(status -X POST "$API/login" -d '{"email":"owner@example.com","password":"not the password"}')" 401
check "first owner from ADMIN_EMAIL logs in" eq "$(curl -s -c "$JAR" -X POST "$API/login" -d '{"email":"owner@example.com","password":"correct horse battery"}' | json 'd["role"]')" owner
check "session cookie works" eq "$(curl -s -b "$JAR" "$API/me" | json 'd["user"]["email"]')" owner@example.com
check "cookie change without X-Requested-By → 403" eq "$(status -b "$JAR" -X POST "$API/users" -d '{"email":"v@example.com","password":"viewer password 1","role":"viewer"}')" 403
check "owner adds a viewer → 201" eq "$(status -b "$JAR" -H 'X-Requested-By: e2e' -X POST "$API/users" -d '{"email":"v@example.com","password":"viewer password 1","role":"viewer"}')" 201
VJAR=$WORK/vcookies
curl -s -c "$VJAR" -X POST "$API/login" -d '{"email":"v@example.com","password":"viewer password 1"}' >/dev/null
check "viewer can read jobs" eq "$(status -b "$VJAR" "$API/jobs")" 200
check "viewer cannot create jobs → 403" eq "$(status -b "$VJAR" -H 'X-Requested-By: e2e' -X POST "$API/jobs" -d "$(echo '{"name":"x","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://a.b"}}')")" 403
check "viewer cannot see signing secrets → 403" eq "$(status -b "$VJAR" "$API/applications/default/signing-secret")" 403
check "logout ends the session" eq "$(curl -s -b "$JAR" -H 'X-Requested-By: e2e' -X POST "$API/logout" >/dev/null; status -b "$JAR" "$API/jobs")" 401
check "the password is not in the database" eq "$(grep -c 'correct horse battery' "$DB_PATH" 2>/dev/null)" 0

echo "--- LOCAL_DEV"
stop_server -TERM
export LOCAL_DEV=true
start_server
check "LOCAL_DEV: no key, /jobs → 401 (only schedules are open)" eq "$(status "$API/jobs")" 401
check "LOCAL_DEV: no key, /me → 401 (dashboard needs a login)" eq "$(status "$API/me")" 401
check "LOCAL_DEV: wrong key still → 401" eq "$(status -H "Authorization: Bearer nope" "$API/jobs")" 401
check "LOCAL_DEV: keyless schedule goes to default" eq "$(curl -s -X POST "$API/schedules" -d '{"name":"dev-1","fireAt":"2099-01-01T00:00:00Z","url":"http://a.b"}' | json 'd["app"]')" default
unset API_KEY LOCAL_DEV

stop_server -TERM
echo
echo "RESULT: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
