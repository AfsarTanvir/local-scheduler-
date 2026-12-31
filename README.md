# local-scheduler

A small, self-hosted job scheduler with an HTTP API.
Tell it **when** (a cron schedule or a one-time date) and **what** (call a URL or run a command), and it does it.

- Works with **any language**: everything goes through a plain HTTP + JSON API.
- **One binary, no dependencies**: the database (SQLite) is built in; no server to install.
- Runs on **Linux, macOS and Windows**, with or without Docker.

> Status: early (roadmap Step 2 done, plus the optional API key from Step 7). Jobs and run history are saved in SQLite. See [ROADMAP.md](ROADMAP.md).

## How it works

```text
 your app / curl / Postman
          │  POST /jobs  {"schedule": "0 2 * * *", "http": {"url": ...}}
          ▼
 ┌──────────────────┐     ┌─────────────┐
 │   HTTP API       │────▶│    Store    │  SQLite: jobs + run history
 └──────────────────┘     └──────┬──────┘
                                 │ every second: "which jobs are due?"
                          ┌──────┴──────┐
                          │  Scheduler  │
                          └──────┬──────┘
                                 │ runs each due job in a goroutine
                          ┌──────┴──────┐
                          │   Runner    │──▶ HTTP request  or  shell command
                          └─────────────┘
```

1. You create a job with a `schedule` (repeats) or a `runAt` (runs once).
2. The scheduler computes `nextRunAt`.
3. Every second it starts jobs whose `nextRunAt` has passed, and moves `nextRunAt` forward.
4. Each run is recorded in the history; the latest result is also shown as `lastRun` on the job.

## Quick start

**With Docker**

```bash
docker build -t local-scheduler .
docker run -p 8080:8080 -v scheduler-data:/app/data local-scheduler
```

The volume keeps jobs and history when the container is removed. With Docker Compose:

```yaml
services:
  scheduler:
    build: .
    ports:
      - "8080:8080"
    volumes:
      - scheduler-data:/app/data
    # environment:
    #   API_KEY: "change-me"
    #   ALLOW_SHELL_JOBS: "true"

volumes:
  scheduler-data:
```

**With Go** (1.26 or newer)

```bash
go run ./cmd/local-scheduler     # database file: data/scheduler.db
```

Check it is up:

```bash
curl localhost:8080/health
# {"status":"ok"}
```

## Examples

**Call a URL every day at 02:00 (Dhaka time)**

```bash
curl -X POST localhost:8080/jobs -d '{
  "name": "backup-database",
  "schedule": "0 2 * * *",
  "timezone": "Asia/Dhaka",
  "type": "http",
  "http": {
    "url": "http://my-app:5000/backup",
    "method": "POST",
    "headers": {"Authorization": "Bearer my-token"},
    "body": "{\"db\": \"main\"}"
  }
}'
```

**Call a URL once, at a given time**

```bash
curl -X POST localhost:8080/jobs -d '{
  "name": "send-reminder",
  "runAt": "2026-10-04T09:00:00Z",
  "type": "http",
  "http": {"url": "http://my-app:5000/remind", "method": "POST"}
}'
```

**Run a command every 5 minutes** (start the server with `ALLOW_SHELL_JOBS=true`)

```bash
curl -X POST localhost:8080/jobs -d '{
  "name": "cleanup",
  "schedule": "*/5 * * * *",
  "type": "shell",
  "shell": {"command": "echo cleaning up"}
}'
```

**See the result**

```bash
curl localhost:8080/jobs/<id>          # the job, with its latest run
curl localhost:8080/jobs/<id>/runs     # run history, newest first
```

```json
{
  "id": "e3d8909bd7dce324",
  "name": "send-reminder",
  "enabled": true,
  "running": false,
  "lastRun": {
    "startedAt": "2026-10-04T09:00:00Z",
    "finishedAt": "2026-10-04T09:00:00Z",
    "status": "success",
    "output": "200 OK\nreminder sent"
  }
}
```

**From Python** (any language works the same way)

```python
import requests

job = requests.post("http://localhost:8080/jobs", json={
    "name": "ping",
    "schedule": "@every 10m",
    "type": "http",
    "http": {"url": "https://example.com/health"},
}).json()
print(job["id"], job["nextRunAt"])
```

> **Docker tip:** inside the container, `localhost` is the container itself.
> To call an app on your machine, use `http://host.docker.internal:<port>`
> (on Linux add `--add-host=host.docker.internal:host-gateway` to `docker run`).

## API

| Method | Path | What it does |
|---|---|---|
| `GET` | `/health` | Service is up |
| `GET` | `/openapi.yaml` | Full API description (OpenAPI 3) |
| `POST` | `/jobs` | Create a job |
| `GET` | `/jobs?limit=&after=` | List jobs, oldest first. With `limit`, one page; the `X-Next-After` header names the `after` for the next |
| `GET` | `/jobs/{id}` | Get a job and its last run |
| `GET` | `/jobs/{id}/runs?limit=20` | Run history, newest first (100 kept per job) |
| `PATCH` | `/jobs/{id}` | Change some fields; the rest stays (see below) |
| `GET` | `/schedule-preview?schedule=&timezone=` | The next 5 run times of a cron schedule, without saving anything |
| `DELETE` | `/jobs/{id}` | Delete a job |
| `POST` | `/jobs/{id}/run` | Run now (in the background) |
| `POST` | `/jobs/{id}/pause` | Pause |
| `POST` | `/jobs/{id}/resume` | Resume |
| `GET` | `/codes/{code}` | Get the job with this code |
| `PUT` | `/codes/{code}` | Create or replace the job with this code (201 created, 200 replaced) |
| `DELETE` | `/codes/{code}` | Delete the job with this code |
| `POST` | `/schedules` | Create or replace a one-time HTTP callback by name (EventBridge-style) |
| `DELETE` | `/schedules/{name}` | Delete a schedule |
| `GET` | `/me` | Which application the key belongs to (and the logged-in user) |
| `POST` | `/login`, `/logout` | Dashboard session (cookie) |
| `GET`, `POST` | `/users` | List / add dashboard users (owner) |
| `POST` | `/users/{id}/disable`, `/users/{id}/password` | Disable a user (owner); change a password (owner, or your own) |
| `POST` | `/users/{id}/role` | Make a user `owner` or `viewer` (owner). The last active owner cannot step down or be disabled |
| `GET` | `/stats?groupBy=app\|job\|hour&from=&to=&app=&job=&sort=&limit=` | Usage: runs, failures, retries, total, average and max time. Kept after runs are deleted. `sort=totalMs\|failures\|runs\|retries\|maxMs\|avgMs` puts the biggest first: `groupBy=job&sort=failures&limit=10` is the 10 jobs that failed most |
| `GET` | `/status?app=&next=` | Now: runs in progress, runs waiting to retry, job and paused counts, the next jobs due |
| `POST` | `/assistant` | Ask the AI assistant (read-only) about usage and state: `{"messages":[{"role":"user","text":"Which job failed most this week?"}]}`. Off unless `AI_PROVIDER` or `AI_KEYS_SECRET` is set; see below |
| `GET` `PUT` `DELETE` | `/me/ai-key` | A dashboard user's own AI key: see which one is saved, save `{"provider":"gemini","model":"...","key":"..."}`, delete it. The key itself is never returned |
| `POST` | `/me/ai-key/test` | Send the provider one short request with the saved key |
| `DELETE` | `/runs?app=&job=&status=success\|failed&before=` | Clear finished runs from the history (`all=true` for all). Unknown or empty parameters are refused. Runs in progress and usage counts are kept. Returns `{"deleted": n}` |
| `GET` | `/runs?status=failed&from=&to=&app=&limit=&before=` | Runs across jobs, newest first. Next page: `before=<last id>` |
| `GET` | `/audit?from=&to=&app=&limit=&before=` | Changes made through the API (every non-GET request, refused ones too), newest first |
| `POST` | `/applications` | Create an application (admin) |
| `GET` | `/applications` | List applications (admin) |
| `DELETE` | `/applications/{app}` | Delete an application and all its jobs (admin) |
| `POST` | `/applications/{app}/keys` | Create a key; shown only in this response (admin) |
| `GET` | `/applications/{app}/keys` | List keys: prefix, label, last used, revoked (admin) |
| `DELETE` | `/applications/{app}/keys/{id}` | Revoke a key (admin) |
| `GET` | `/me/signing-secret` | The signing secret of the key's own application |
| `GET` | `/applications/{app}/signing-secret` | An application's signing secret (admin) |
| `POST` | `/applications/{app}/signing-secret` | Rotate it; the old one keeps signing for 24 hours (admin) |

**API key.** If the server is started with `API_KEY`, every `/jobs` route needs it:

```bash
API_KEY=change-me go run ./cmd/local-scheduler
curl localhost:8080/jobs -H "Authorization: Bearer change-me"
```

Without the header the answer is `401` with code `unauthorized`. `/health` and
`/openapi.yaml` stay public so health checks keep working. Without `API_KEY` the
API is open. Note that the server listens on all network interfaces (`:8080`), not
only `localhost`, so "only my machine can reach it" depends on your firewall, or in
Docker on publishing the port as `-p 127.0.0.1:8080:8080`. See [Security](#security).

Errors always have the same shape:

```json
{"error": {"code": "invalid_job", "message": "either schedule or runAt is required"}}
```

The full description is in [internal/api/openapi.yaml](internal/api/openapi.yaml). Open it in
[editor.swagger.io](https://editor.swagger.io) or import it into Postman.

### Job fields

| Field | Required | Description |
|---|---|---|
| `name` | yes | Any name |
| `schedule` | one of these two | Cron: `minute hour day month weekday`, e.g. `0 2 * * *`. Also `@hourly`, `@daily`, `@every 10m` |
| `runAt` | one of these two | One-time run, RFC 3339, e.g. `2026-10-04T09:00:00Z` |
| `timezone` | no | Timezone for `schedule`, e.g. `Asia/Dhaka`. Default `UTC` |
| `type` | yes | `http` or `shell` |
| `http` | for `http` | `url`, `method` (default `GET`), `headers`, `body`. Any 2xx response is a success once its whole body has arrived; if the timeout or a lost connection cuts it off, the run fails |
| `shell` | for `shell` | `command`. Runs with `sh -c` (Linux/macOS) or `cmd /C` (Windows). Exit code 0 is a success |
| `timeoutSeconds` | no | Max duration of one run. Default 30, max 3600 |
| `history` | no | Which runs are kept in the run history: `all` (default), `failures` or `none`. For jobs that run every second. The last run, fail streak and usage are kept anyway |
| `storeOutput` | no | Default `true`. `false`: the response body / command output is not saved |
| `retries` | no | How many more times a failed run is tried, 0 to 10. Default 3. Waits 10 s, then 1 min, then 5 min each. A 4xx answer is not retried, except 408, 425 and 429 |
| `code` | no | Your own unique name for the job, e.g. `invoice:42`: letters, digits and `. _ - :`, up to 128. Lets you find, replace or delete it via `/codes/{code}` without storing the id. A code in use gives `409 code_taken` |

### Changing a job

`PATCH /jobs/{id}` takes only the fields to change, named as in the table above:

```bash
curl -X PATCH localhost:8080/jobs/<id> -d '{"retries": 5, "schedule": "0 3 * * *"}'
```

- `http` or `shell` replaces the whole target, so leave out a header to remove it.
- `schedule` makes the job repeating and clears `runAt`; `runAt` makes it one-time and clears `schedule`.
- The id, code, application, run history and pause state stay. The next run only moves when
  `schedule`, `runAt` or `timezone` changes, so renaming a finished one-time job does not run it again.
- A run in progress finishes with the old settings.

### Rules

- **Shortest interval:** the scheduler checks for due jobs once a second, so `@every 1s` is
  the fastest a job can repeat. A run that takes longer than the interval makes the next run be skipped (see below).
  Only the newest 100 runs are kept, so a job that runs every second keeps under 2 minutes of history.
- **No overlap:** if a job is still running when its next run is due, that run is skipped.
  A one-time job has only that run, so it waits for the running one (e.g. a "run now") to finish instead.
- **Missed runs** (paused, machine asleep) turn into one catch-up run, then the normal schedule continues.
- **Shutdown** (`Ctrl+C` / `docker stop`): no new runs start; running jobs get 30 seconds to finish.
  A second `Ctrl+C`, at least a second later, cancels them at once: those runs are saved as failed, or tried again after the next start.
  Docker itself kills a container after 10 seconds, so use `docker stop -t 40` (or `stop_grace_period: 40s` in
  Compose) if jobs can run longer than that.
- **Crash** (`kill -9`, power loss): on the next start, runs that were in progress are marked `failed`
  ("interrupted") and are not repeated. Their jobs continue with the next scheduled run.

- **Timeouts and shell jobs:** when a shell job times out, its whole process group is killed, including
  programs it started in the background (Linux and macOS; on Windows only the shell is killed).
- **One instance per database:** a second scheduler on the same database file refuses to start
  (it holds `<DB_PATH>.lock`). Two would run every job twice.

Why these rules: [docs/decisions/](docs/decisions/).

## Dashboard

Open `http://localhost:8080/` (it redirects to `/ui/`). It shows usage and failures per application,
jobs (new job, run now, pause, resume, delete), runs across jobs, applications with their keys and signing
secrets, the audit log and users.

**New job** (owners only) creates an HTTP job in any application. It shows the next 5 run times for
the cron schedule and timezone before you save, and refuses a body that looks like JSON but does not
parse. Jobs are usually created by your apps through the API; the form is for one-off and test jobs.
Like everywhere else, send ids in the body and let the app look the data up.

- Without `API_KEY` it opens without a login, like the API. With `API_KEY` set it always needs a login, `LOCAL_DEV` or not.
- Otherwise log in. Start the server once with `ADMIN_EMAIL` and `ADMIN_PASSWORD` (12+ characters) to
  create the first owner; that user adds others in the dashboard. Owners can change everything,
  viewers only look (and cannot see signing secrets). An owner changes someone's role on the Users
  page; it applies at once. There is always at least one active owner: the last one cannot step down
  or be disabled.
- Passwords are stored as PBKDF2-SHA256 hashes (600,000 iterations); sessions last 12 hours in an
  `HttpOnly`, `SameSite=Strict` cookie. Logins are limited to 10 a minute per address. Behind a proxy
  that does TLS, set `SECURE_COOKIES=true`.

## Applications and keys

Several apps can share one scheduler without seeing each other's jobs:

```bash
# admin (API_KEY): create an application and a key for it
curl -X POST localhost:8080/applications -H "Authorization: Bearer $API_KEY" -d '{"name":"billing"}'
curl -X POST localhost:8080/applications/billing/keys -H "Authorization: Bearer $API_KEY" -d '{"label":"prod"}'
# -> {"id":1,"prefix":"lsk_3f9a...","key":"lsk_3f9a..._...", ...}   save "key": it is never shown again
```

- An application key sees and changes only its application's jobs. Another application's job answers `404`.
  Codes and schedule names are unique per application, so two apps can both use `invoice:42`.
- The admin key sees everything (`GET /jobs?app=billing` for one app). Jobs it creates go to the
  built-in `default` application, or to `"app": "billing"` in the body.
- Only a SHA-256 hash of each key is stored. Revoke a leaked key with `DELETE /applications/{app}/keys/{id}`.

### Retries

A failed run is saved as `retrying` with `retryAt`, and tried again under the **same run id**
(`attempts` counts the tries). Meanwhile the job is busy: a repeating job skips its schedule,
and "run now" answers `409`. A pending retry survives a restart; a try cut off by shutdown is retried too.
Because a call can be retried, make receivers ignore a run id they have already handled.

### Signed callbacks

Every HTTP job is sent with these headers, set after the job's own headers so a job cannot fake them:

| Header | Value |
|---|---|
| `X-Scheduler-Job` | Job id |
| `X-Scheduler-Code` | The job's code, if it has one |
| `X-Scheduler-Run` | Run id. Never reused: remember the ids you handled and ignore repeats |
| `X-Scheduler-Timestamp` | Unix seconds when the request was signed |
| `X-Scheduler-Signature` | `v1=<hex>`: HMAC-SHA256 with the application's signing secret over `<timestamp>.<run id>.<raw body>` |

Each application has its own secret (`GET /me/signing-secret`). To check a call in the receiver:

```js
// Node.js
const crypto = require('crypto')
function fromScheduler(headers, rawBody, secret) {
  const ts = headers['x-scheduler-timestamp'], run = headers['x-scheduler-run']
  if (Math.abs(Date.now() / 1000 - Number(ts)) > 300) return false // older than 5 minutes: replay
  const want = 'v1=' + crypto.createHmac('sha256', secret).update(`${ts}.${run}.${rawBody}`).digest('hex')
  return (headers['x-scheduler-signature'] || '').split(',').some(s =>
    s.length === want.length && crypto.timingSafeEqual(Buffer.from(s), Buffer.from(want)))
}
```

```python
# Python
import hashlib, hmac, time
def from_scheduler(headers, raw_body: bytes, secret: str) -> bool:
    ts, run = headers["X-Scheduler-Timestamp"], headers["X-Scheduler-Run"]
    if abs(time.time() - int(ts)) > 300:
        return False
    want = "v1=" + hmac.new(secret.encode(), f"{ts}.{run}.".encode() + raw_body, hashlib.sha256).hexdigest()
    return any(hmac.compare_digest(s.strip(), want) for s in headers.get("X-Scheduler-Signature", "").split(","))
```

Use the raw body as received, before any JSON parsing. Test value: secret `secret`, timestamp `1700000000`,
run `5`, body `{"a":1}` gives `65681b23b2228d869a2288891cf8b4fd700e014283d2c4141ac585d035deb421`.

After `POST /applications/{app}/signing-secret` the call carries two signatures (new, old) for 24 hours,
so you can update the receiver's secret without missing calls. Secrets are stored in plain text in the
database: anyone with the database file can sign calls.

### Local development (`LOCAL_DEV=true`)

Some apps call a local scheduler without any key, for example apps whose local setup replaces AWS
EventBridge one-time schedules with `POST /schedules`. With `API_KEY` set and `LOCAL_DEV=true`:

- a request **without** `Authorization`, from this machine only, may use `POST /schedules` and `DELETE /schedules/{name}`,
  in the `default` application. Everything else (jobs, applications, keys, users, reports and the
  dashboard) still needs a key or a login;
- a request **with** a key must still send a valid one.

So keyless local apps and apps that use keys can share one scheduler. Never set `LOCAL_DEV` on a
server others can reach: anyone could then create and delete schedules that call any address.

## Security

The scheduler does what anyone who can reach its API tells it to. Keep that in mind:

- **Set `API_KEY`** whenever anything other than your own machine can reach the port, and
  `LISTEN_ADDR=127.0.0.1:8080` when only this machine should reach it. Without a key, changes that a
  browser sends without the header `X-Requested-By` are refused (403 `csrf`), so other websites cannot
  make them; programs such as curl are not affected. This does not stop a site that points its own name
  at your machine (DNS rebinding): only `API_KEY` does, and with `LOCAL_DEV=true` the `/schedules`
  routes stay open to it.
- **Where HTTP jobs may call:** link-local addresses, which include cloud metadata (`169.254.169.254`),
  are always refused. Private networks and localhost are allowed by default, because local apps live
  there; set `BLOCK_PRIVATE_TARGETS=true` and/or `ALLOWED_TARGET_HOSTS` on shared servers. The check is
  made on the address actually connected to, after DNS and on every redirect. HTTP jobs do not use
  `HTTP_PROXY`: a proxy would hide the real address from this check.
- **Rate limit:** `RATE_LIMIT_PER_MINUTE` (default 600) per key, per dashboard user, and per address for
  requests without a valid key or login, so guessing keys is slow. `/health` and `/openapi.yaml` are not limited.
- **Every change is in the audit log** (`GET /audit`).
- **Job headers and bodies are stored as plain text** in the database and returned by `GET /jobs`.
  Anyone with API access, or with a copy of the database file, can read tokens you put there.
- **Shell jobs** (`ALLOW_SHELL_JOBS=true`) let anyone with API access run any command as the scheduler's user.
  Jobs get the server's environment without `API_KEY`, `ADMIN_PASSWORD`, `AI_API_KEY` and
  `AI_KEYS_SECRET`; a job that calls this API needs a key in a variable of another name. On Linux they
  cannot read those from the server's process either, unless it runs as root outside a container. This is not a sandbox: jobs can still read and
  change every file the scheduler's user can, such as the database or an `.env` file.
  Turning the setting off also stops the shell jobs already saved: their runs fail with an error that says so.

## AI assistant

The dashboard can answer questions such as "which application used the most time this week?",
"which 5 jobs failed most?" or "what is running now?". It is off unless you turn it on:

```sh
# each dashboard user saves their own key on the Assistant page
openssl rand -hex 32          # once: keep the result with your other secrets
AI_KEYS_SECRET=<that result> ./local-scheduler      # the same one at every start

# or one key for the server
AI_PROVIDER=gemini AI_API_KEY=<key from Google AI Studio> AI_MODEL=<model id> ./local-scheduler
AI_PROVIDER=claude AI_API_KEY=<key from the Claude Console> AI_MODEL=<model id> ./local-scheduler
AI_PROVIDER=openai AI_API_KEY=<key from the OpenAI platform> AI_MODEL=<model id> ./local-scheduler
```

Gemini, Claude and ChatGPT (`openai`) are supported. Each user picks the provider of their own key; it need not be the server's.

- **Whose key is used.** A user's own key answers only that user's questions; owners and viewers can
  both save one. The server's key (`AI_API_KEY`) answers for the admin key and keyless local use. Users
  without a key of their own, and application keys, may use it only with `AI_SHARE_KEY=true`. If a
  user's own key fails, the server's is not used instead.
- **How users' keys are kept.** Encrypted in the database (AES-256-GCM) with a key made from
  `AI_KEYS_SECRET`. After saving, only the last 4 characters are shown, to that user alone. Disabling a
  user deletes theirs, and so does someone else setting their password, who could otherwise log in
  and use it. Keep the secret outside the database and its backups: whoever has both can read
  the keys, and so can whoever controls the running server. Someone who still knows a user's password, such as
  the owner who created the user, can log in and use it too: change the password before saving a key. If the secret is lost or changed, users
  have to enter their keys again. It cannot be combined with `ALLOW_SHELL_JOBS=true`, as shell jobs
  could read the secret. If shell jobs were ever on, first stop any program they left running (or restart
  the machine or container), and choose a new secret, not one they could have read.
  Use HTTPS, or a key can be read on the network while it is sent.

- **What leaves the server.** The model only sees the question and what its tools return: names
  of applications and jobs, schedules, times and counts, and for changes you ask for also ids of jobs and the ids
  and labels of keys. It never sees target URLs, headers,
  request bodies, run output, error text or emails. Google may use what is sent on its **free tier**
  to improve its products; with Claude and OpenAI every question costs the key's owner a little; use a paid key if even job names are confidential.
- **Changes need your click.** The tools see only what the person asking may see (an
  application key: its own application). For a change (pause, resume, run or delete a job; clear
  history; create or delete an application; create or revoke a key; create a user, change a role,
  disable a user) the assistant only *proposes*: the server finds the target, writes the
  description itself and the page shows it with a **Confirm** button. Confirm makes the normal API
  call with your own login, so every usual check applies, and the audit log shows the actor as
  `ai:<you>` (only for that proposal's own request, once, within 15 minutes). Passwords are typed on the page and new keys shown there; neither reaches the model,
  and the model is never given a list of users' emails. Viewers may ask, not change.
- **Quotas.** One question takes two or more requests. Free tiers are small (Gemini: as few as
  5 requests a minute and 20 a day for some models). `AI_REQUESTS_PER_MINUTE` (default 5) keeps each
  key under the per-minute limit. One question per 5 requests a minute is answered at a
  time with one key (one at the default); a question asked meanwhile is refused at once, before it uses any
  quota. Each person may ask 3 a minute. When the provider's limit is reached the assistant says so; for the server's
  own key, the provider's details are only in the server log.
- Model ids change often, so `AI_MODEL` has no default.

## Configuration

| Environment variable | Default | Description |
|---|---|---|
| `PORT` | `8080` | HTTP port |
| `LISTEN_ADDR` | `:<PORT>` | Address to listen on. `127.0.0.1:8080`: only this machine can connect |
| `RATE_LIMIT_PER_MINUTE` | `600` | Requests a minute per key and per dashboard user (or per address without either). `0` turns it off |
| `BLOCK_PRIVATE_TARGETS` | `false` | `true`: HTTP jobs may not call localhost or private networks (10/8, 172.16/12, 192.168/16, fc00::/7) |
| `ALLOWED_TARGET_HOSTS` | (any) | Comma-separated hosts HTTP jobs may call: `api.example.com`, or `.example.com` for it and its subdomains |
| `DB_PATH` | `data/scheduler.db` (`/app/data/scheduler.db` in Docker) | SQLite database file. Created if missing |
| `API_KEY` | (none) | The admin key. When set, every route but `/health` and `/openapi.yaml` needs a key. Set it whenever other machines can reach the port |
| `RUNS_KEEP_DAYS` | `30` | Finished runs older than this are deleted, daily. Each job also keeps at most its 100 newest |
| `STATS_KEEP_DAYS` | `400` | Hourly usage rows older than this are deleted, daily |
| `ADMIN_EMAIL`, `ADMIN_PASSWORD` | (none) | Creates this dashboard owner at startup if no user has the email. Unset the password afterwards |
| `SECURE_COOKIES` | `false` | `true`: the session cookie is only sent over HTTPS (set it behind a TLS proxy) |
| `LOCAL_DEV` | `false` | `true`: with `API_KEY` set, requests without a key may still create and delete named schedules (`/schedules`), nothing else. Only on your own machine |
| `AI_PROVIDER` | (none) | `gemini`, `claude` or `openai` turns the dashboard's assistant on. Off when empty |
| `AI_API_KEY` | (none) | The provider's key (for Gemini from Google AI Studio, for Claude from the Claude Console, for `openai` from the OpenAI platform). Never logged |
| `AI_MODEL` | (none) | The model id, from the provider's model list. Required with `AI_PROVIDER`, as model names change often |
| `AI_SHARE_KEY` | `false` | `true`: dashboard users without a key of their own, and application keys, may use the server's `AI_API_KEY` |
| `AI_KEYS_SECRET` | (none) | Lets dashboard users save their own AI key, encrypted with this secret. At least 32 random characters (`openssl rand -hex 32`). Changing it makes saved keys unreadable. Not allowed together with `ALLOW_SHELL_JOBS=true` |
| `AI_REQUESTS_PER_MINUTE` | `5` | Requests to the provider a minute with one key (one question takes 2 or more). Over it, a question waits its turn. Gemini's free tier allows 5 for some models; `0` means no limit, and 1 is refused (a question could not finish) |
| `AI_BASE_URL` | (provider's own) | Another address for the provider's API, e.g. a proxy, or a fake one in tests: for Gemini and OpenAI with the version (`https://.../v1beta`, `https://.../v1`), for Claude without it (`/v1/messages` is added). Users' own keys for the same provider go there too (`AI_PROVIDER`; Gemini if that is not set); other providers' keys never do. Must be https, except to this machine, as the key goes with every request |
| `ALLOW_SHELL_JOBS` | `false` | Set to `true` to allow shell jobs. They run commands on this machine, so only enable this when the API is not reachable by others |

## Project structure

```text
cmd/local-scheduler/   main.go: reads config, wires everything, handles shutdown
internal/job/          what a job is: model, validation, next-run calculation
internal/store/        SQLite storage: jobs, run history, migrations, crash recovery
internal/keybox/       encrypts the AI keys users save
internal/scheduler/    the loop that starts due jobs
internal/runner/       executes one run: HTTP request or shell command
internal/api/          HTTP handlers, keys, users, audit, and the OpenAPI spec
internal/ui/           serves the built dashboard (dist/ is compiled into the binary)
web/                   dashboard source: React + Vite
docs/decisions/        why things are built the way they are
```

## Development

```bash
go test ./...          # run all tests
go vet ./...           # static checks
gofmt -l .             # list badly formatted files (should print nothing)
./scripts/e2e/run.sh   # end-to-end test against the real binary (~90 s, needs curl and python3)
./scripts/e2e/upgrade.sh  # an older version (default: main, or any git ref) writes a database, the current code opens it (~15 s)
./scripts/e2e/ui.sh    # dashboard in headless Chrome: login, New job form, role change (~20 s, needs node 22+ and Chrome)
```

The dashboard's built files are in `internal/ui/dist` and are part of the repository, so
`go build` needs no Node.js. After changing `web/`, rebuild them:

```bash
cd web && npm install && npm run build   # writes ../internal/ui/dist
npm run dev                              # live reload on :5173, API calls go to a scheduler on :8080
```

The end-to-end test starts the real server with a fake API next to it and checks
the behavior from the outside: scheduling, failures and timeouts, pause/resume,
restarts, graceful shutdown, recovery after `kill -9`, and memory use.

## License

Apache License 2.0. See [LICENSE](LICENSE).
