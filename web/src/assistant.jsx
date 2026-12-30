import { useEffect, useRef, useState } from 'react'
import { api, post } from './api.js'
import { AIKey } from './aikey.jsx'

// Assistant: questions about usage and state, answered from the server's
// read-only tools. The conversation lives in this page only; each question
// sends the history so far (text only) to the server.
const examples = [
  'Which application used the most time in the last 7 days?',
  'Which 5 jobs failed most this week?',
  'What is running right now, and what runs next?',
  'How many runs failed yesterday, per hour?',
]

export function Assistant({ ownKeys }) {
  const [ready, setReady] = useState(!ownKeys) // with users' own keys: is there one to use?
  const [turns, setTurns] = useState([]) // { role: 'user' | 'assistant', text, tools? }
  const [text, setText] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState(null)
  const end = useRef(null)
  const conversation = useRef(0) // replies to an older conversation are dropped
  useEffect(() => { end.current?.scrollIntoView({ block: 'end' }) }, [turns, busy]) // braces: return nothing, not scrollIntoView's result

  const send = (q) => {
    q = q.trim()
    if (!q || busy) return
    const all = [...turns, { role: 'user', text: q }]
    setTurns(all) // the page keeps everything; the server gets the last 20, starting with a question
    let history = all.slice(-20)
    if (history[0].role === 'assistant') history = history.slice(1)
    setText('')
    setError(null)
    setBusy(true)
    const id = conversation.current
    const timezone = Intl.DateTimeFormat().resolvedOptions().timeZone
    post('/assistant', { messages: history.map(({ role, text }) => ({ role, text })), timezone })
      .then((r) => id === conversation.current && setTurns((t) => [...t, { role: 'assistant', text: r.answer, tools: r.tools, actions: r.actions }]))
      .catch((e) => {
        if (id !== conversation.current) return
        setError(e)
        setTurns((t) => t.slice(0, -1)) // let them send the question again
        setText(q)
      })
      .finally(() => setBusy(false))
  }

  return (
    <>
      <h1>Assistant</h1>
      <p className="muted small">
        Answers come from this scheduler's numbers. Only names, schedules, times, counts, ids and the labels of keys are sent to
        the AI provider: never URLs, request bodies, run output or the keys themselves. It can propose changes, but nothing changes until you press Confirm.
      </p>
      {ownKeys && <AIKey onReady={setReady} />}
      {/* Without a key the conversation stays: it can hold a new key, shown only once, and what was already confirmed. */}
      {(ready || turns.length > 0) && <section className="card chat">
        {turns.length === 0 && (
          <div className="examples">
            {examples.map((q) => <button key={q} onClick={() => send(q)}>{q}</button>)}
          </div>
        )}
        {turns.map((t, i) => (
          <div key={i} className={'turn ' + t.role}>
            <div className="bubble">{t.text}</div>
            {t.tools?.length > 0 && <div className="muted small">looked at: {[...new Set(t.tools)].join(', ')}</div>}
            {t.actions?.map((a, j) => <Action key={j} a={a} />)}
          </div>
        ))}
        {busy && <div className="turn assistant"><div className="bubble muted">Thinking…</div></div>}
        <div ref={end} />
      </section>}
      {error && <div className="error">{error.message}</div>}
      {ready && <form className="ask" onSubmit={(e) => { e.preventDefault(); send(text) }}>
        <textarea aria-label="Question" value={text} maxLength={2000} rows={2} placeholder="Ask about usage, failures, what is running…"
          onChange={(e) => setText(e.target.value)}
          onKeyDown={(e) => { if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); send(text) } }} />
        <button type="submit" disabled={busy || !text.trim()}>Ask</button>
        {turns.length > 0 && (
          <button type="button" disabled={busy} onClick={() => { conversation.current++; setTurns([]); setError(null) }}>New conversation</button>
        )}
      </form>}
    </>
  )
}

// Action is a change the assistant proposed. Nothing happens until Confirm,
// which makes the API call with this login; the audit log marks it as
// coming via the assistant.
function Action({ a }) {
  const [state, setState] = useState('ready') // ready, busy, done, dismissed
  const [result, setResult] = useState(null)
  const [error, setError] = useState(null)
  const [password, setPassword] = useState('')
  if (state === 'dismissed') return <div className="action muted small">Dismissed: {a.summary}</div>
  const confirm = () => {
    if (a.danger && !window.confirm(a.summary + '?\n\nThis cannot be undone.')) return
    setState('busy')
    setError(null)
    const body = a.needsPassword ? { ...a.body, password } : a.body
    api(a.method, a.path, body, { 'X-Assistant-Proposal': a.token }).then(
      (r) => { setResult(r); setState('done') },
      (e) => { setError(e); setState('ready') },
    )
  }
  return (
    <div className={'action' + (a.danger ? ' danger' : '')}>
      <div>{a.summary}</div>
      {state === 'done' ? (
        <div className="small">
          ✓ Done.{result?.deleted !== undefined && ` ${result.deleted} runs deleted.`}
          {result?.key && <> Key (shown once, copy it now): <code>{result.key}</code></>}
        </div>
      ) : (
        <div className="row">
          {a.needsPassword && (
            <input type="password" aria-label="Password for the new user" placeholder="Password for the new user (12+ characters)"
              value={password} onChange={(e) => setPassword(e.target.value)} />
          )}
          <button onClick={confirm} disabled={state === 'busy' || (a.needsPassword && !password)}>Confirm</button>
          <button className="link" onClick={() => setState('dismissed')} disabled={state === 'busy'}>Dismiss</button>
        </div>
      )}
      {error && <div className="error small">{error.message}</div>}
    </div>
  )
}
