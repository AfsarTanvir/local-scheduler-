// Drives headless Chrome against a running scheduler and checks the dashboard:
// login page, the New job form (preview, bad cron, broken JSON, what is saved,
// one-time jobs), the role menu on the Users page, the Overview and the Assistant. Started by ui.sh.
// Usage: node ui_check.mjs <debugPort> <base> <screenshotDir>
import { writeFileSync } from 'node:fs'

const [port, BASE, SHOTS] = process.argv.slice(2)
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
let pass = 0, fail = 0
const check = (name, ok, detail = '') => { ok ? pass++ : fail++; console.log(`${ok ? 'PASS' : 'FAIL'}  ${name}${ok ? '' : '   -> ' + detail}`) }

const targets = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json()
const ws = new WebSocket(targets.find((t) => t.type === 'page').webSocketDebuggerUrl)
await new Promise((r) => ws.addEventListener('open', r))
let seq = 0
const waiting = new Map()
ws.addEventListener('message', (e) => {
  const m = JSON.parse(e.data)
  if (m.id && waiting.has(m.id)) { waiting.get(m.id)(m); waiting.delete(m.id) }
})
const cdp = (method, params = {}) => new Promise((r) => { const id = ++seq; waiting.set(id, r); ws.send(JSON.stringify({ id, method, params })) })
const js = async (expr) => {
  const m = await cdp('Runtime.evaluate', { expression: expr, awaitPromise: true, returnByValue: true })
  if (m.result?.exceptionDetails) throw new Error(m.result.exceptionDetails.exception?.description ?? 'js error')
  return m.result?.result?.value
}
const until = async (expr, ms = 5000) => { for (let t = 0; t < ms; t += 100) { if (await js(expr)) return true; await sleep(100) } return false }
const shot = async (name) => {
  const m = await cdp('Page.captureScreenshot', { format: 'png' })
  writeFileSync(`${SHOTS}/${name}.png`, Buffer.from(m.result.data, 'base64'))
}
// Sets a React-controlled field: the native setter, then the event React listens to.
// A select may still be loading its options (the application list does), and
// picking one that is not there yet would silently pick nothing.
const fill = async (id, value) => {
  const option = `(() => { const el = document.getElementById(${JSON.stringify(id)}); return el?.tagName !== 'SELECT' || [...el.options].some((o) => o.value === ${JSON.stringify(value)}) })()`
  if (!(await until(option))) throw new Error(`${id} has no option ${value}`)
  return js(`(() => {
  const el = document.getElementById(${JSON.stringify(id)})
  if (!el) throw new Error('no field ' + ${JSON.stringify(id)})
  const proto = el.tagName === 'SELECT' ? HTMLSelectElement : el.tagName === 'TEXTAREA' ? HTMLTextAreaElement : HTMLInputElement
  Object.getOwnPropertyDescriptor(proto.prototype, 'value').set.call(el, ${JSON.stringify(value)})
  el.dispatchEvent(new Event(el.tagName === 'SELECT' ? 'change' : 'input', { bubbles: true }))
  return true
})()`)
}
const clickText = (text) => js(`(() => {
  const b = [...document.querySelectorAll('button')].find((b) => b.textContent.trim() === ${JSON.stringify(text)})
  if (!b) return false
  b.click(); return true
})()`)

await cdp('Page.enable')
await cdp('Runtime.enable')
await cdp('Emulation.setDeviceMetricsOverride', { width: 1280, height: 1000, deviceScaleFactor: 1, mobile: false })
await cdp('Page.navigate', { url: BASE + '/ui/' })
await sleep(800)
check('login page shown without a session', await until(`!!document.querySelector('input[type=password]')`))
await js(`fetch('/login', { method: 'POST', headers: { 'X-Requested-By': 'ui-check' }, body: JSON.stringify({ email: 'owner@ui.test', password: 'ui check password 1' }) }).then((r) => r.status)`)
await js(`window.confirm = () => true; location.hash = '#/jobs'; location.reload(); true`)
await sleep(1200)
await js(`window.confirm = () => true; true`)

check('Jobs page has a New job button', await until(`[...document.querySelectorAll('button')].some((b) => b.textContent.trim() === 'New job')`))
await clickText('New job')
check('form opens', await until(`!!document.getElementById('nj-name')`))
await fill('nj-app', 'billing')
await fill('nj-name', 'UI check: weekday reminder')
await fill('nj-code', 'ui-weekday')
await fill('nj-schedule', '0 9 * * 1-5')
await fill('nj-tz', 'Asia/Dhaka')
await fill('nj-url', 'http://127.0.0.1:15999/hooks/scheduled')
await fill('nj-body', '{"reminderId": 7}')
await fill('nj-retries', '2')
check('preview shows 5 run times', await until(`document.querySelectorAll('.newjob .preview li').length === 5`))
const firstRun = await js(`document.querySelector('.newjob .preview li')?.textContent`)
check('preview shows a time', !!firstRun, firstRun)
await shot('newjob-form')

await fill('nj-schedule', 'not a cron')
check('bad cron shows an error', await until(`!!document.querySelector('.newjob .preview .error')`))
check('Create is disabled while the cron is bad', await js(`[...document.querySelectorAll('.newjob button')].find((b) => b.textContent.includes('Create'))?.disabled === true`))
await fill('nj-schedule', '0 9 * * 1-5')
await until(`document.querySelectorAll('.newjob .preview li').length === 5`)

await fill('nj-body', '{"broken": ')
await clickText('Create job')
check('broken JSON body is refused before sending', await until(`document.querySelector('.newjob .error')?.textContent.includes('JSON')`))
await fill('nj-body', '{"reminderId": 7}')
await clickText('Create job')
check('form closes after create', await until(`!document.getElementById('nj-name')`))
check('new job is in the table', await until(`document.body.innerText.includes('UI check: weekday reminder')`))
const saved = await js(`fetch('/jobs?app=billing').then((r) => r.json()).then((l) => l.find((j) => j.code === 'ui-weekday'))`)
check('saved as sent: app, schedule, timezone, method, body, retries',
  saved && saved.app === 'billing' && saved.schedule === '0 9 * * 1-5' && saved.timezone === 'Asia/Dhaka' &&
  saved.http.method === 'POST' && saved.http.body === '{"reminderId": 7}' && saved.retries === 2, JSON.stringify(saved))
await shot('jobs-after-create')

// One-time job.
await clickText('New job')
await until(`!!document.getElementById('nj-mode')`)
await fill('nj-mode', 'once')
await until(`!!document.getElementById('nj-runat')`)
const local = await js(`(() => { const d = new Date(Date.now() + 3600e3); d.setSeconds(0, 0); const p = (n) => String(n).padStart(2, '0'); return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' + p(d.getHours()) + ':' + p(d.getMinutes()) })()`)
await fill('nj-name', 'UI check: once')
await fill('nj-runat', local)
await fill('nj-url', 'http://127.0.0.1:15999/once')
await clickText('Create job')
check('one-time job created', await until(`document.body.innerText.includes('UI check: once')`))
const once = await js(`fetch('/jobs').then((r) => r.json()).then((l) => l.find((j) => j.name === 'UI check: once'))`)
check('one-time job has runAt and no schedule', once && once.runAt && !once.schedule, JSON.stringify(once))

// Role select on the Users page.
await js(`location.hash = '#/users'; true`)
check('Users page has a role select for the viewer', await until(`!!document.querySelector('select[aria-label="Role of viewer@ui.test"]')`))
await js(`(() => { const el = document.querySelector('select[aria-label="Role of viewer@ui.test"]'); Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value').set.call(el, 'owner'); el.dispatchEvent(new Event('change', { bubbles: true })); return true })()`)
check('role change confirmed in the page', await until(`document.body.innerText.includes('viewer@ui.test is now an owner')`))
const users = await js(`fetch('/users').then((r) => r.json())`)
check('viewer@ui.test is owner on the server', users.find((u) => u.email === 'viewer@ui.test')?.role === 'owner', JSON.stringify(users))
await shot('users-after-role')

// Overview: now-tiles, next jobs, range and top-jobs selects.
await js(`location.hash = '#/'; true`)
check('Overview has a Running now tile', await until(`document.body.innerText.includes('Running now')`))
check('Next to run lists the new job', await until(`[...document.querySelectorAll('h2')].find((h) => h.textContent === 'Next to run')?.parentElement.innerText.includes('UI check: weekday reminder')`))
await js(`(() => { const el = document.querySelector('select[aria-label="Range"]'); Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value').set.call(el, '7d'); el.dispatchEvent(new Event('change', { bubbles: true })); return true })()`)
check('range select relabels the tiles', await until(`document.body.innerText.includes('Runs, last 7 days')`))
// While another range loads, the numbers on the page keep the name of theirs;
// a failed load leaves the range select and Refresh in place.
const pickRange = (v) => js(`(() => { const el = document.querySelector('select[aria-label="Range"]'); Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value').set.call(el, '${v}'); el.dispatchEvent(new Event('change', { bubbles: true })); return true })()`)
await js(`(() => { window.realFetch = window.fetch; const gate = new Promise((r) => { window.openGate = r }); window.fetch = (...a) => gate.then(() => realFetch(...a)); return true })()`)
await pickRange('30d')
check('a loading Overview is marked busy', await until(`document.querySelector('.report')?.getAttribute('aria-busy') === 'true'`))
check('numbers keep their range name while loading', await js(`document.body.innerText.includes('Runs, last 7 days') && !document.body.innerText.includes('Runs, last 30 days')`))
await js(`openGate(); true`)
check('the new range is named once loaded', await until(`document.body.innerText.includes('Runs, last 30 days') && document.querySelector('.report').getAttribute('aria-busy') === 'false'`))
await js(`window.fetch = () => Promise.reject(new Error('network down')); true`)
await pickRange('24h')
check('a failed load shows the error, range and Refresh', await until(`!!document.querySelector('.error') && !!document.querySelector('select[aria-label="Range"]') && [...document.querySelectorAll('button')].some((b) => b.textContent === 'Refresh')`))
await js(`window.fetch = window.realFetch; true`)
await clickText('Refresh')
check('Refresh recovers from a failed load', await until(`!document.querySelector('.error') && document.body.innerText.includes('Runs, last 24 h')`))
check('Top jobs table has a sort select', await js(`!!document.querySelector('select[aria-label="Top jobs by"]')`))
await shot('overview')

// Assistant page, against the fake provider: question, tool call, answer.
check('Assistant menu shown when AI is on', await js(`[...document.querySelectorAll('nav a')].some((a) => a.textContent === 'Assistant')`))
await js(`location.hash = '#/assistant'; true`)
// The server's key is not shared, so the user needs their own first.
check('AI key form shown, no chat yet', await until(`!!document.getElementById('ak-key') && !document.querySelector('.chat')`))
const saveKey = async (key) => { await fill('ak-model', 'fake-model'); await fill('ak-key', key); await clickText('Save key') }
await saveKey('refused-uicheckkey-0123456789')
check('saved key shows only its end', await until(`document.querySelector('.aikey')?.innerText.includes('…6789') && !document.getElementById('ak-key')`))
await clickText('Test key')
check('a refused key is reported', await until(`document.querySelector('.aikey .error')?.innerText.includes('refused your key')`))
await clickText('Change')
await until(`!!document.getElementById('ak-key')`)
await saveKey('good-uicheckkey-0123456789-WXYZ')
check('key replaced', await until(`document.querySelector('.aikey')?.innerText.includes('…WXYZ')`))
await clickText('Test key')
check('a good key passes the test', await until(`document.querySelector('.aikey')?.innerText.includes('The key works')`), await js(`document.querySelector('.aikey')?.innerText`))
await shot('ai-key')
check('Assistant page shows example questions', await until(`document.querySelectorAll('.chat .examples button').length === 4`))
await js(`(() => { const el = document.querySelector('textarea[aria-label="Question"]'); Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(el, 'what jobs are there?'); el.dispatchEvent(new Event('input', { bubbles: true })); return true })()`)
await js(`[...document.querySelectorAll('.ask button')].find((b) => b.textContent === 'Ask').click(); true`)
check('question shown', await until(`document.querySelector('.chat .turn.user')?.innerText.includes('what jobs are there?')`))
check('answer uses the tool result', await until(`document.querySelector('.chat .turn.assistant')?.innerText.includes('UI check: weekday reminder')`, 10000),
  await js(`document.querySelector('main').innerText.slice(0, 300)`))
check('answer says which tool it used', await js(`document.querySelector('.chat .turn.assistant')?.innerText.includes('looked at: list_jobs')`))
await shot('assistant')

// A proposed change: nothing happens until Confirm; the audit log marks it.
await js(`(() => { const el = document.querySelector('textarea[aria-label="Question"]'); Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(el, 'please pause the weekday reminder'); el.dispatchEvent(new Event('input', { bubbles: true })); return true })()`)
await js(`[...document.querySelectorAll('.ask button')].find((b) => b.textContent === 'Ask').click(); true`)
check('proposal shown with Confirm', await until(`[...document.querySelectorAll('.chat .action')].some((a) => a.innerText.includes('Pause job "UI check: weekday reminder"') && a.querySelector('button')?.textContent === 'Confirm')`, 10000))
const before = await js(`fetch('/jobs').then((r) => r.json())`)
check('not paused before Confirm', before.find((j) => j.name === 'UI check: weekday reminder')?.enabled === true)
await js(`[...document.querySelectorAll('.chat .action button')].find((b) => b.textContent === 'Confirm').click(); true`)
check('Confirm reports done', await until(`document.querySelector('.chat .action')?.innerText.includes('Done')`))
const after = await js(`fetch('/jobs').then((r) => r.json())`)
check('paused after Confirm', after.find((j) => j.name === 'UI check: weekday reminder')?.enabled === false)
const audit = await js(`fetch('/audit').then((r) => r.json())`)
check('audit log says it came via the assistant', audit.some((e) => e.actor === 'ai:user:owner@ui.test' && e.action === 'POST /jobs/{id}/pause'), JSON.stringify(audit.slice(0, 2)))
await shot('assistant-action')

// Another provider: the old model id is not kept. Nothing is sent to Claude.
await clickText('Change')
await until(`!!document.getElementById('ak-key')`)
check('all providers are offered', await js(`[...document.getElementById('ak-provider').options].map((o) => o.value).join()`) === 'gemini,claude,openai')
await fill('ak-key', 'typed-for-gemini-0123456789')
await fill('ak-provider', 'claude')
check('another provider clears the model and the typed key', await until(`document.getElementById('ak-model').value === '' && document.getElementById('ak-key').value === ''`))
await saveKey('claude-uicheckkey-0123456789-CLDE')
check('a Claude key can be saved', await until(`/Claude key …CLDE/.test(document.querySelector('.aikey')?.innerText)`), await js(`document.querySelector('.aikey')?.innerText`))
// Deleting the key takes the question box away; the conversation, with what was confirmed, stays.
await clickText('Delete')
check('no question box after deleting the key', await until(`!!document.getElementById('ak-key') && !document.querySelector('form.ask')`))
check('a confirmed change stays confirmed', await js(`document.querySelector('.chat .action')?.innerText.includes('Done')`))

console.log(`\nRESULT: ${pass} passed, ${fail} failed`)
ws.close()
process.exit(fail ? 1 : 0)
