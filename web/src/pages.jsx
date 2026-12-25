import { Fragment, useCallback, useEffect, useRef, useState } from 'react'
import { del, fmtMs, fmtTime, get, post, query, toISO } from './api.js'
import { HourlyRuns } from './chart.jsx'

// useLoad runs fn now and again when deps change; reload() runs it again.
// Only the latest load may set the state: an older, slower one would
// otherwise show data for settings that are no longer selected.
function useLoad(fn, deps) {
  const [state, setState] = useState({ data: null, error: null, loading: true })
  const latest = useRef(0)
  // eslint-disable-next-line react-hooks/exhaustive-deps
  const load = useCallback(() => {
    const n = ++latest.current
    setState((s) => ({ ...s, loading: true }))
    fn().then(
      (data) => n === latest.current && setState({ data, error: null, loading: false }),
      (error) => n === latest.current && setState({ data: null, error, loading: false }),
    )
  }, deps)
  useEffect(() => {
    load()
    return () => { latest.current++ } // answers after unmount or a deps change are dropped
  }, [load])
  return { ...state, reload: load }
}

function Problem({ error }) {
  return error ? <div className="error">{error.message}</div> : null
}

function Status({ s }) {
  const icon = { success: '✓', failed: '✕', retrying: '↻', running: '…' }[s] ?? ''
  return <span className={'status ' + s}>{icon} {s}</span>
}

function useApps() {
  const { data } = useLoad(() => get('/applications').catch(() => []), [])
  return data ?? []
}

// Filters sit in one row above the content.
function AppFilter({ value, onChange }) {
  const apps = useApps()
  return (
    <label>
      Application
      <select value={value} onChange={(e) => onChange(e.target.value)}>
        <option value="">All</option>
        {apps.map((a) => <option key={a.name}>{a.name}</option>)}
      </select>
    </label>
  )
}

function RangeFilter({ from, to, onFrom, onTo }) {
  return (
    <>
      <label>From<input type="datetime-local" value={from} onChange={(e) => onFrom(e.target.value)} /></label>
      <label>To<input type="datetime-local" value={to} onChange={(e) => onTo(e.target.value)} /></label>
    </>
  )
}

// ---------- Login

export function Login({ onLogin }) {
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [error, setError] = useState(null)
  const submit = (e) => {
    e.preventDefault()
    setError(null)
    post('/login', { email, password }).then(onLogin, setError)
  }
  return (
    <form className="login" onSubmit={submit}>
      <h1>local-scheduler</h1>
      <label>Email<input type="email" value={email} onChange={(e) => setEmail(e.target.value)} autoFocus required /></label>
      <label>Password<input type="password" value={password} onChange={(e) => setPassword(e.target.value)} required /></label>
      <Problem error={error} />
      <button type="submit">Log in</button>
    </form>
  )
}

// ---------- Overview

const ranges = { '24h': ['last 24 h', 24], '7d': ['last 7 days', 24 * 7], '30d': ['last 30 days', 24 * 30] }
const topSorts = { totalMs: 'Most time', failures: 'Most failures', runs: 'Most runs', maxMs: 'Slowest run' }

export function Overview() {
  const [range, setRange] = useState('24h')
  const [sort, setSort] = useState('totalMs')
  // The window is worked out on each load, so Refresh moves it to now.
  const stats = useLoad(() => {
    const since = new Date(Date.now() - 23 * 3600e3) // 24 hours, the current one last
    since.setMinutes(0, 0, 0)
    const iso = (d) => d.toISOString().replace(/\.\d{3}Z$/, 'Z')
    const from = iso(since)
    const rangeFrom = iso(new Date(since.getTime() - (ranges[range][1] - 24) * 3600e3))
    return Promise.all([
      since, ranges[range][0],
      get('/stats' + query({ groupBy: 'hour', from })), get('/stats' + query({ from: rangeFrom })), get('/jobs'),
      get('/status'), get('/stats' + query({ groupBy: 'job', from: rangeFrom, sort, limit: 10 })),
    ])
  }, [range, sort])
  return (
    <>
      <h1>Overview</h1>
      <div className="filters">
        <label>Range <select aria-label="Range" value={range} onChange={(e) => setRange(e.target.value)}>
          {Object.entries(ranges).map(([k, [l]]) => <option key={k} value={k}>{l}</option>)}
        </select></label>
        <button onClick={stats.reload}>Refresh</button>
      </div>
      <Problem error={stats.error} />
      {stats.loading && !stats.data && <div className="muted">Loading…</div>}
      {stats.data && (
        <div className="report" aria-busy={stats.loading}>
          <OverviewReport data={stats.data} sort={sort} onSort={setSort} />
        </div>
      )}
    </>
  )
}

// OverviewReport shows one load of the Overview. The range's name comes with
// the data: while another range loads, the old numbers keep their old name.
function OverviewReport({ data, sort, onSort }) {
  const [since, label, hourly, perApp, jobs, now, top] = data

  const hours = []
  for (let i = 0; i < 24; i++) {
    const hour = new Date(since.getTime() + i * 3600e3)
    const rows = hourly.filter((r) => new Date(r.hour).getTime() === hour.getTime())
    const runs = rows.reduce((n, r) => n + r.runs, 0)
    const failed = rows.reduce((n, r) => n + r.failures, 0)
    hours.push({ hour, ok: runs - failed, failed })
  }
  const runs = perApp.reduce((n, r) => n + r.runs, 0)
  const failures = perApp.reduce((n, r) => n + r.failures, 0)
  const broken = jobs.filter((j) => j.failStreak >= 3)
  const busiest = [...perApp].sort((a, b) => b.totalMs - a.totalMs)

  return (
    <>
      <div className="tiles">
        <Tile label="Jobs" value={now.jobs} sub={`${now.paused} paused`} />
        <Tile label="Running now" value={now.runningCount} sub={`${now.retryingCount} waiting to retry`} />
        <Tile label={'Runs, ' + label} value={runs} />
        <Tile label={'Failed runs, ' + label} value={failures} sub={runs ? `${((failures / runs) * 100).toFixed(1)}%` : ''} />
        <Tile label="Failing jobs" value={broken.length} sub="3+ failures in a row" />
      </div>
      <section className="card">
        <h2>Runs per hour, last 24 h</h2>
        <HourlyRuns hours={hours} />
      </section>
      <div className="two">
        <section className="card">
          <h2>Usage by application, {label}</h2>
          <table>
            <thead><tr><th>Application</th><th className="num">Runs</th><th className="num">Failed</th><th className="num">Retries</th><th className="num">Total time</th><th className="num">Avg time</th></tr></thead>
            <tbody>
              {busiest.map((r) => (
                <tr key={r.app}>
                  <td>{r.app}</td><td className="num">{r.runs}</td><td className="num">{r.failures}</td>
                  <td className="num">{r.retries}</td><td className="num">{fmtMs(r.totalMs)}</td><td className="num">{fmtMs(r.avgMs)}</td>
                </tr>
              ))}
              {perApp.length === 0 && <tr><td colSpan="6" className="muted">No runs yet</td></tr>}
            </tbody>
          </table>
        </section>
        <section className="card">
          <h2>Top jobs, {label} <select aria-label="Top jobs by" value={sort} onChange={(e) => onSort(e.target.value)}>
            {Object.entries(topSorts).map(([k, l]) => <option key={k} value={k}>{l}</option>)}
          </select></h2>
          <table>
            <thead><tr><th>Job</th><th>Application</th><th className="num">Runs</th><th className="num">Failed</th><th className="num">Total time</th><th className="num">Slowest</th></tr></thead>
            <tbody>
              {top.map((r) => (
                <tr key={r.jobId}>
                  <td>{r.jobName ? <a href={'#/jobs/' + r.jobId}>{r.jobName}</a> : <span className="muted">deleted job</span>}</td>
                  <td>{r.app}</td><td className="num">{r.runs}</td><td className="num">{r.failures}</td>
                  <td className="num">{fmtMs(r.totalMs)}</td><td className="num">{fmtMs(r.maxMs)}</td>
                </tr>
              ))}
              {top.length === 0 && <tr><td colSpan="6" className="muted">No runs yet</td></tr>}
            </tbody>
          </table>
        </section>
      </div>
      <div className="two">
        <section className="card">
          <h2>Running and retrying now</h2>
          <table>
            <thead><tr><th>Job</th><th>Application</th><th>Started</th><th>State</th></tr></thead>
            <tbody>
              {[...now.running, ...now.retrying].map((r) => (
                <tr key={r.runId}>
                  <td><a href={'#/jobs/' + r.jobId}>{r.jobName}</a></td><td>{r.app}</td><td>{fmtTime(r.startedAt)}</td>
                  <td>{r.retryAt ? `retry ${r.attempts + 1} at ${fmtTime(r.retryAt)}` : 'running'}</td>
                </tr>
              ))}
              {now.runningCount + now.retryingCount > now.running.length + now.retrying.length && (
                <tr><td colSpan="4" className="muted">and {now.runningCount + now.retryingCount - now.running.length - now.retrying.length} more</td></tr>
              )}
              {now.runningCount + now.retryingCount === 0 && <tr><td colSpan="4" className="muted">Nothing running</td></tr>}
            </tbody>
          </table>
        </section>
        <section className="card">
          <h2>Next to run</h2>
          <table>
            <thead><tr><th>Job</th><th>Application</th><th>When</th></tr></thead>
            <tbody>
              {now.next.map((n) => (
                <tr key={n.jobId}><td><a href={'#/jobs/' + n.jobId}>{n.jobName}</a></td><td>{n.app}</td><td>{fmtTime(n.nextRunAt)}</td></tr>
              ))}
              {now.next.length === 0 && <tr><td colSpan="3" className="muted">Nothing scheduled</td></tr>}
            </tbody>
          </table>
        </section>
      </div>
      <section className="card">
        <h2>Failing jobs</h2>
        <table>
          <thead><tr><th>Job</th><th>Application</th><th className="num">In a row</th></tr></thead>
          <tbody>
            {broken.map((j) => (
              <tr key={j.id}><td><a href={'#/jobs/' + j.id}>{j.name}</a></td><td>{j.app}</td><td className="num">{j.failStreak}</td></tr>
            ))}
            {broken.length === 0 && <tr><td colSpan="3" className="muted">None</td></tr>}
          </tbody>
        </table>
      </section>
    </>
  )
}

function Tile({ label, value, sub }) {
  return (
    <div className="tile">
      <div className="muted">{label}</div>
      <div className="big">{value}</div>
      <div className="muted small">{sub}</div>
    </div>
  )
}

// ---------- Jobs

function when(j) {
  return j.schedule ? `${j.schedule}${j.timezone && j.timezone !== 'UTC' ? ' (' + j.timezone + ')' : ''}` : 'once at ' + fmtTime(j.runAt)
}

// NewJob is the "New job" form. The server checks everything again; the
// preview shows when a schedule will run, from the server's own cron rules.
const blankJob = {
  app: 'default', name: '', code: '', mode: 'repeat', schedule: '*/15 * * * *',
  timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC', runAt: '',
  method: 'POST', url: '', headers: '', body: '', retries: 3, timeoutSeconds: 30, history: 'all',
}

function NewJob({ onCreated, onCancel }) {
  const apps = useApps()
  const [f, setF] = useState(blankJob)
  const [preview, setPreview] = useState({ next: [], error: null })
  const [error, setError] = useState(null)
  const [saving, setSaving] = useState(false)
  const set = (k) => (e) => setF({ ...f, [k]: e.target.value })

  useEffect(() => {
    if (f.mode !== 'repeat') return
    const t = setTimeout(() => {
      get('/schedule-preview' + query({ schedule: f.schedule, timezone: f.timezone })).then(
        (d) => setPreview({ next: d.next, error: null }),
        (e) => setPreview({ next: [], error: e.message }),
      )
    }, 300)
    return () => clearTimeout(t)
  }, [f.mode, f.schedule, f.timezone])

  const submit = (e) => {
    e.preventDefault()
    setError(null)
    let headers
    if (f.headers.trim()) {
      try { headers = JSON.parse(f.headers) } catch { return setError(new Error('Headers must be a JSON object, e.g. {"X-Token": "..."}')) }
    }
    if (f.body.trim() && /^[[{]/.test(f.body.trim())) {
      try { JSON.parse(f.body) } catch { return setError(new Error('The body looks like JSON but does not parse')) }
    }
    const spec = {
      app: f.app, name: f.name, type: 'http',
      http: { method: f.method, url: f.url, ...(headers ? { headers } : {}), ...(f.body ? { body: f.body } : {}) },
      retries: Number(f.retries), timeoutSeconds: Number(f.timeoutSeconds), history: f.history,
      ...(f.code ? { code: f.code } : {}),
      ...(f.mode === 'repeat' ? { schedule: f.schedule, timezone: f.timezone } : { runAt: toISO(f.runAt) }),
    }
    setSaving(true)
    post('/jobs', spec).then((j) => { setF(blankJob); onCreated(j) }, setError).finally(() => setSaving(false))
  }

  return (
    <form className="card newjob" onSubmit={submit}>
      <h2>New job</h2>
      <p className="muted">Send ids in the body, not the data itself: the app looks the data up when the call arrives.</p>
      <div className="grid">
        <label>Application
          <select id="nj-app" value={f.app} onChange={set('app')}>
            {(apps.length ? apps : [{ name: 'default' }]).map((a) => <option key={a.name}>{a.name}</option>)}
          </select>
        </label>
        <label>Name<input id="nj-name" value={f.name} onChange={set('name')} required placeholder="Send invoice reminders" /></label>
        <label>Code (optional)<input id="nj-code" value={f.code} onChange={set('code')} placeholder="invoice-reminders" /></label>
        <label>When
          <select id="nj-mode" value={f.mode} onChange={set('mode')}><option value="repeat">Repeat (cron)</option><option value="once">Once</option></select>
        </label>
        {f.mode === 'repeat' ? (
          <>
            <label>Schedule (cron)<input id="nj-schedule" className="mono" value={f.schedule} onChange={set('schedule')} required /></label>
            <label>Timezone<input id="nj-tz" value={f.timezone} onChange={set('timezone')} placeholder="Asia/Dhaka" /></label>
          </>
        ) : (
          <label>Run at<input id="nj-runat" type="datetime-local" value={f.runAt} onChange={set('runAt')} required /></label>
        )}
        <label>Method
          <select id="nj-method" value={f.method} onChange={set('method')}>{['POST', 'GET', 'PUT', 'PATCH', 'DELETE'].map((m) => <option key={m}>{m}</option>)}</select>
        </label>
        <label className="wide">URL<input id="nj-url" type="url" value={f.url} onChange={set('url')} required placeholder="https://app.example.com/hooks/scheduled" /></label>
        <label className="wide">Headers (JSON, optional)<input id="nj-headers" className="mono" value={f.headers} onChange={set('headers')} placeholder='{"X-Token": "..."}' /></label>
        <label className="wide">Body (optional)<textarea id="nj-body" className="mono" rows="3" value={f.body} onChange={set('body')} placeholder='{"invoiceId": 42}' /></label>
        <label>Retries (0–10)<input id="nj-retries" type="number" min="0" max="10" value={f.retries} onChange={set('retries')} /></label>
        <label>Timeout (s)<input id="nj-timeout" type="number" min="1" max="3600" value={f.timeoutSeconds} onChange={set('timeoutSeconds')} /></label>
        <label>Keep runs
          <select id="nj-history" value={f.history} onChange={set('history')}><option value="all">all</option><option value="failures">failures only</option><option value="none">none</option></select>
        </label>
      </div>
      <div className="preview">
        <b>Next runs</b>
        {f.mode === 'once'
          ? <span>{f.runAt ? fmtTime(toISO(f.runAt)) : '—'}</span>
          : preview.error ? <span className="error">{preview.error}</span> : <ol>{preview.next.map((t) => <li key={t}>{fmtTime(t)}</li>)}</ol>}
      </div>
      <Problem error={error} />
      <div className="rowactions">
        <button type="submit" disabled={saving || (f.mode === 'repeat' && !!preview.error)}>{saving ? 'Saving…' : 'Create job'}</button>
        <button type="button" onClick={onCancel}>Cancel</button>
      </div>
    </form>
  )
}

export function Jobs({ canEdit }) {
  const [app, setApp] = useState('')
  const [search, setSearch] = useState('')
  const jobs = useLoad(() => get('/jobs' + query({ app })), [app])
  const [error, setError] = useState(null)
  const act = (fn) => fn().then(jobs.reload, setError)
  const [creating, setCreating] = useState(false)
  const list = (jobs.data ?? []).filter((j) => !search || (j.name + ' ' + (j.code ?? '')).toLowerCase().includes(search.toLowerCase()))

  return (
    <>
      <h1>Jobs</h1>
      <div className="filters">
        <AppFilter value={app} onChange={setApp} />
        <label>Search<input value={search} onChange={(e) => setSearch(e.target.value)} placeholder="name or code" /></label>
        {canEdit && !creating && <button type="button" onClick={() => setCreating(true)}>New job</button>}
      </div>
      {canEdit && creating && <NewJob onCreated={() => { setCreating(false); jobs.reload() }} onCancel={() => setCreating(false)} />}
      <Problem error={jobs.error || error} />
      <table className="card">
        <thead><tr><th>Name</th><th>Application</th><th>Code</th><th>When</th><th>Next run</th><th>Last run</th>{canEdit && <th />}</tr></thead>
        <tbody>
          {list.map((j) => (
            <tr key={j.id} className={j.enabled ? '' : 'paused'}>
              <td><a href={'#/jobs/' + j.id}>{j.name}</a>{!j.enabled && <span className="tag">paused</span>}</td>
              <td>{j.app}</td>
              <td className="mono">{j.code}</td>
              <td className="mono">{when(j)}</td>
              <td>{fmtTime(j.nextRunAt)}</td>
              <td>{j.lastRun ? <Status s={j.lastRun.status} /> : <span className="muted">never</span>}</td>
              {canEdit && (
                <td className="rowactions">
                  <button onClick={() => act(() => post(`/jobs/${j.id}/run`))} disabled={j.running}>Run now</button>
                  {j.enabled
                    ? <button onClick={() => act(() => post(`/jobs/${j.id}/pause`))}>Pause</button>
                    : <button onClick={() => act(() => post(`/jobs/${j.id}/resume`))}>Resume</button>}
                  <button className="danger" onClick={() => confirm(`Delete "${j.name}" and its history?`) && act(() => del(`/jobs/${j.id}`))}>Delete</button>
                </td>
              )}
            </tr>
          ))}
          {!jobs.loading && list.length === 0 && <tr><td colSpan="7" className="muted">No jobs</td></tr>}
        </tbody>
      </table>
    </>
  )
}

export function JobDetail({ id, canEdit }) {
  const job = useLoad(() => Promise.all([get('/jobs/' + id), get(`/jobs/${id}/runs?limit=100`)]), [id])
  const [error, setError] = useState(null)
  const act = (fn) => fn().then(job.reload, setError)
  if (job.error) return <Problem error={job.error} />
  if (!job.data) return <div className="muted">Loading…</div>
  const [j, runs] = job.data
  const target = j.type === 'http' ? `${j.http.method} ${j.http.url}` : j.shell.command

  return (
    <>
      <a href="#/jobs" className="muted">← Jobs</a>
      <h1>{j.name}</h1>
      <Problem error={error} />
      <section className="card facts">
        <div><span className="muted">Application</span>{j.app}</div>
        <div><span className="muted">Code</span><span className="mono">{j.code || '—'}</span></div>
        <div><span className="muted">When</span><span className="mono">{when(j)}</span></div>
        <div><span className="muted">Next run</span>{fmtTime(j.nextRunAt)}</div>
        <div><span className="muted">Calls</span><span className="mono wrap">{target}</span></div>
        <div><span className="muted">Retries · history · output</span>{j.retries} · {j.history} · {j.storeOutput ? 'kept' : 'not kept'}</div>
        <div><span className="muted">Failures in a row</span>{j.failStreak}</div>
        <div><span className="muted">State</span>{j.enabled ? 'enabled' : 'paused'}{j.running ? ', running' : ''}</div>
      </section>
      {canEdit && (
        <div className="actions">
          <button onClick={() => act(() => post(`/jobs/${id}/run`))} disabled={j.running}>Run now</button>
          {j.enabled ? <button onClick={() => act(() => post(`/jobs/${id}/pause`))}>Pause</button> : <button onClick={() => act(() => post(`/jobs/${id}/resume`))}>Resume</button>}
          <button onClick={job.reload}>Refresh</button>
        </div>
      )}
      <h2>Run history</h2>
      <RunTable runs={runs} />
    </>
  )
}

function RunTable({ runs, withJob }) {
  const [open, setOpen] = useState(null)
  return (
    <table className="card">
      <thead><tr><th>Run</th>{withJob && <th>Job</th>}{withJob && <th>Application</th>}<th>Started</th><th>Status</th><th className="num">Tries</th><th className="num">HTTP</th><th className="num">Time</th><th>Error</th></tr></thead>
      <tbody>
        {runs.map((r) => (
          <Fragment key={r.id}>
            <tr onClick={() => setOpen(open === r.id ? null : r.id)} className="clickable">
              <td className="mono">{r.id}</td>
              {withJob && <td><a href={'#/jobs/' + r.jobId}>{r.jobName}</a></td>}
              {withJob && <td>{r.app}</td>}
              <td>{fmtTime(r.startedAt)}</td>
              <td><Status s={r.status} />{r.retryAt && <span className="muted small"> next {fmtTime(r.retryAt)}</span>}</td>
              <td className="num">{r.attempts}</td>
              <td className="num">{r.httpStatus || '—'}</td>
              <td className="num">{fmtMs(r.durationMs)}</td>
              <td className="wrap">{r.error}</td>
            </tr>
            {open === r.id && r.output && (
              <tr><td colSpan="9"><pre>{r.output}</pre></td></tr>
            )}
          </Fragment>
        ))}
        {runs.length === 0 && <tr><td colSpan="9" className="muted">No runs kept</td></tr>}
      </tbody>
    </table>
  )
}

// ---------- Failures (runs across jobs)

export function Failures() {
  const [app, setApp] = useState('')
  const [status, setStatus] = useState('failed')
  const [from, setFrom] = useState('')
  const [to, setTo] = useState('')
  const [pages, setPages] = useState([undefined]) // "before" id of each page
  const before = pages[pages.length - 1]
  const runs = useLoad(() => get('/runs' + query({ app, status, from: toISO(from), to: toISO(to), before, limit: 50 })), [app, status, from, to, before])
  const reset = (set) => (v) => { set(v); setPages([undefined]) }
  const list = runs.data ?? []
  return (
    <>
      <h1>Runs</h1>
      <div className="filters">
        <AppFilter value={app} onChange={reset(setApp)} />
        <label>Status
          <select value={status} onChange={(e) => reset(setStatus)(e.target.value)}>
            <option value="">Any</option><option>failed</option><option>retrying</option><option>success</option><option>running</option>
          </select>
        </label>
        <RangeFilter from={from} to={to} onFrom={reset(setFrom)} onTo={reset(setTo)} />
      </div>
      <Problem error={runs.error} />
      <RunTable runs={list} withJob />
      <Pager pages={pages} setPages={setPages} list={list} size={50} />
    </>
  )
}

function Pager({ pages, setPages, list, size }) {
  return (
    <div className="actions">
      <button disabled={pages.length < 2} onClick={() => setPages(pages.slice(0, -1))}>Newer</button>
      <button disabled={list.length < size} onClick={() => setPages([...pages, list[list.length - 1].id])}>Older</button>
    </div>
  )
}

// ---------- Applications, keys and signing secrets

export function Apps({ canEdit }) {
  const apps = useLoad(() => get('/applications'), [])
  const [name, setName] = useState('')
  const [error, setError] = useState(null)
  const [selected, setSelected] = useState(null)
  const create = (e) => {
    e.preventDefault()
    post('/applications', { name }).then(() => { setName(''); apps.reload() }, setError)
  }
  return (
    <>
      <h1>Applications</h1>
      <Problem error={apps.error || error} />
      {canEdit && (
        <form className="filters" onSubmit={create}>
          <label>New application<input value={name} onChange={(e) => setName(e.target.value)} placeholder="billing" required /></label>
          <button type="submit">Create</button>
        </form>
      )}
      <div className="two">
        <table className="card">
          <thead><tr><th>Name</th><th>Created</th></tr></thead>
          <tbody>
            {(apps.data ?? []).map((a) => (
              <tr key={a.name} className={'clickable ' + (selected === a.name ? 'selected' : '')} onClick={() => setSelected(a.name)}>
                <td>{a.name}</td><td>{fmtTime(a.createdAt)}</td>
              </tr>
            ))}
          </tbody>
        </table>
        {selected ? <AppDetail key={selected} name={selected} canEdit={canEdit} onDeleted={() => { setSelected(null); apps.reload() }} /> : <div className="card muted">Select an application to see its keys.</div>}
      </div>
    </>
  )
}

function AppDetail({ name, canEdit, onDeleted }) {
  const keys = useLoad(() => get(`/applications/${name}/keys`), [name])
  const [label, setLabel] = useState('')
  const [newKey, setNewKey] = useState(null)
  const [secret, setSecret] = useState(null)
  const [error, setError] = useState(null)
  const createKey = (e) => {
    e.preventDefault()
    post(`/applications/${name}/keys`, { label }).then((k) => { setNewKey(k.key); setLabel(''); keys.reload() }, setError)
  }
  return (
    <section className="card">
      <h2>{name}</h2>
      <Problem error={keys.error || error} />
      {newKey && (
        <div className="notice">
          Copy this key now: it is not shown again.
          <pre>{newKey}</pre>
          <button onClick={() => setNewKey(null)}>Done</button>
        </div>
      )}
      <table>
        <thead><tr><th>Key</th><th>Label</th><th>Last used</th><th /></tr></thead>
        <tbody>
          {(keys.data ?? []).map((k) => (
            <tr key={k.id} className={k.revokedAt ? 'paused' : ''}>
              <td className="mono">{k.prefix}…</td>
              <td>{k.label}</td>
              <td>{k.revokedAt ? 'revoked ' + fmtTime(k.revokedAt) : fmtTime(k.lastUsedAt)}</td>
              <td>{canEdit && !k.revokedAt && <button className="danger" onClick={() => confirm('Revoke this key? Apps using it stop working at once.') && del(`/applications/${name}/keys/${k.id}`).then(keys.reload, setError)}>Revoke</button>}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {canEdit && (
        <>
          <form className="filters" onSubmit={createKey}>
            <label>New key label<input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="production server" /></label>
            <button type="submit">Create key</button>
          </form>
          <h2>Signing secret</h2>
          {secret ? (
            <>
              <pre>{secret.secret}</pre>
              {secret.previousSecret && <p className="muted small">Previous secret, still signing for up to 24 h: <span className="mono">{secret.previousSecret}</span></p>}
            </>
          ) : <p className="muted small">Receivers use it to check that calls come from the scheduler.</p>}
          <div className="actions">
            <button onClick={() => get(`/applications/${name}/signing-secret`).then(setSecret, setError)}>Show</button>
            <button onClick={() => confirm('Make a new signing secret? The old one keeps working for 24 hours.') && post(`/applications/${name}/signing-secret`).then(setSecret, setError)}>Rotate</button>
            {name !== 'default' && <button className="danger" onClick={() => confirm(`Delete "${name}" with ALL its jobs, runs and keys?`) && del(`/applications/${name}`).then(onDeleted, setError)}>Delete application</button>}
          </div>
        </>
      )}
    </section>
  )
}

// ---------- Audit log

export function Audit() {
  const [app, setApp] = useState('')
  const [from, setFrom] = useState('')
  const [to, setTo] = useState('')
  const [pages, setPages] = useState([undefined])
  const before = pages[pages.length - 1]
  const log = useLoad(() => get('/audit' + query({ app, from: toISO(from), to: toISO(to), before, limit: 50 })), [app, from, to, before])
  const reset = (set) => (v) => { set(v); setPages([undefined]) }
  const list = log.data ?? []
  return (
    <>
      <h1>Audit log</h1>
      <div className="filters">
        <AppFilter value={app} onChange={reset(setApp)} />
        <RangeFilter from={from} to={to} onFrom={reset(setFrom)} onTo={reset(setTo)} />
      </div>
      <Problem error={log.error} />
      <table className="card">
        <thead><tr><th>When</th><th>Who</th><th>Application</th><th>Action</th><th>Target</th><th className="num">Result</th></tr></thead>
        <tbody>
          {list.map((e) => (
            <tr key={e.id}>
              <td>{fmtTime(e.at)}</td><td className="mono">{e.actor}</td><td>{e.app}</td>
              <td className="mono">{e.action}</td><td className="mono wrap">{e.target}</td>
              <td className={'num ' + (e.status >= 400 ? 'bad' : '')}>{e.status}</td>
            </tr>
          ))}
          {!log.loading && list.length === 0 && <tr><td colSpan="6" className="muted">Nothing</td></tr>}
        </tbody>
      </table>
      <Pager pages={pages} setPages={setPages} list={list} size={50} />
    </>
  )
}

// ---------- Users

export function Users({ me, canEdit }) {
  const users = useLoad(() => get('/users'), [])
  const [form, setForm] = useState({ email: '', password: '', role: 'viewer' })
  const [pw, setPw] = useState('')
  const [error, setError] = useState(null)
  const [done, setDone] = useState('')
  const create = (e) => {
    e.preventDefault()
    setError(null)
    post('/users', form).then(() => { setForm({ email: '', password: '', role: 'viewer' }); users.reload() }, setError)
  }
  const setRole = (u, role) => {
    const self = u.id === me.user?.id
    const warn = role === 'owner'
      ? `Make ${u.email} an owner? Owners can change everything, including keys, signing secrets and users.`
      : self ? 'Make yourself a viewer? You will no longer be able to change anything.' : `Make ${u.email} a viewer?`
    if (!confirm(warn)) return
    setError(null)
    post(`/users/${u.id}/role`, { role }).then(() => { setDone(`${u.email} is now ${role === 'owner' ? 'an owner' : 'a viewer'}.`); users.reload() }, setError)
  }
  const changeOwn = (e) => {
    e.preventDefault()
    post(`/users/${me.user.id}/password`, { password: pw }).then(() => { setDone('Password changed. Log in again.'); setPw('') }, setError)
  }
  return (
    <>
      <h1>Users</h1>
      <Problem error={users.error || error} />
      {done && <div className="notice">{done}</div>}
      <table className="card">
        <thead><tr><th>Email</th><th>Role</th><th>Created</th><th>State</th>{canEdit && <th />}</tr></thead>
        <tbody>
          {(users.data ?? []).map((u) => (
            <tr key={u.id} className={u.disabledAt ? 'paused' : ''}>
              <td>{u.email}</td>
              <td>
                {canEdit && !u.disabledAt ? (
                  <select aria-label={`Role of ${u.email}`} value={u.role} onChange={(e) => setRole(u, e.target.value)}>
                    <option>viewer</option><option>owner</option>
                  </select>
                ) : u.role}
              </td>
              <td>{fmtTime(u.createdAt)}</td>
              <td>{u.disabledAt ? 'disabled' : 'active'}</td>
              {canEdit && <td>{!u.disabledAt && u.id !== me.user?.id && <button className="danger" onClick={() => confirm(`Disable ${u.email}?`) && post(`/users/${u.id}/disable`).then(users.reload, setError)}>Disable</button>}</td>}
            </tr>
          ))}
        </tbody>
      </table>
      {canEdit && (
        <form className="filters" onSubmit={create}>
          <label>Email<input type="email" value={form.email} onChange={(e) => setForm({ ...form, email: e.target.value })} required /></label>
          <label>Password (12+)<input type="password" minLength={12} value={form.password} onChange={(e) => setForm({ ...form, password: e.target.value })} required /></label>
          <label>Role
            <select value={form.role} onChange={(e) => setForm({ ...form, role: e.target.value })}><option>viewer</option><option>owner</option></select>
          </label>
          <button type="submit">Add user</button>
        </form>
      )}
      {me.user && (
        <form className="filters" onSubmit={changeOwn}>
          <label>My new password<input type="password" minLength={12} value={pw} onChange={(e) => setPw(e.target.value)} required /></label>
          <button type="submit">Change</button>
        </form>
      )}
    </>
  )
}

