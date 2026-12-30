import { useEffect, useRef, useState } from 'react'
import { api, del, get, post } from './api.js'

// What each provider needs from the user.
const providers = {
  gemini: { name: 'Gemini', where: 'Google AI Studio', url: 'https://aistudio.google.com/apikey', model: 'model id from the provider\'s list' },
  claude: { name: 'Claude', where: 'the Claude Console', url: 'https://platform.claude.com/keys/api-keys', model: 'e.g. claude-opus-5-6' },
  openai: { name: 'ChatGPT (OpenAI)', where: 'the OpenAI platform', url: 'https://platform.openai.com/settings/organization/api-keys', model: 'e.g. gpt-6-luna' },
}
const label = (p) => providers[p]?.name ?? p

// AIKey shows whose AI key answers the user's questions, and lets them
// save, test, change or delete their own. onReady tells the page whether
// questions can be answered now.
export function AIKey({ onReady }) {
  const [state, setState] = useState(null) // the server's answer: { key, serverKey, providers }
  const [editing, setEditing] = useState(false)
  const [error, setError] = useState(null)
  const [test, setTest] = useState('') // '', 'busy', 'ok'
  const version = useRef(0) // of the key: a test result for an older one is dropped

  const show = (s) => {
    version.current++
    setTest('')
    setEditing(false)
    setState(s)
    onReady(s.key ? s.key.readable : s.serverKey)
  }
  useEffect(() => { get('/me/ai-key').then(show, setError) }, []) // eslint-disable-line react-hooks/exhaustive-deps

  if (!state) return error ? <div className="error">{error.message}</div> : null
  const { key, serverKey } = state

  const runTest = () => {
    setTest('busy')
    setError(null)
    const v = version.current
    const done = (t, e) => { if (v === version.current) { setTest(t); setError(e) } }
    post('/me/ai-key/test').then(() => done('ok', null), (e) => done('', e))
  }
  const remove = () => {
    if (!window.confirm('Delete your AI key from this server?')) return
    setError(null)
    del('/me/ai-key').then(() => get('/me/ai-key')).then(show, setError)
  }

  return (
    <section className="card aikey">
      {key && (
        <div className="row">
          <span>Your {label(key.provider)} key <code>…{key.last4}</code>, model <code>{key.model}</code></span>
          {key.readable && <button onClick={runTest} disabled={test === 'busy'}>{test === 'busy' ? 'Testing…' : 'Test key'}</button>}
          {!editing && <button onClick={() => setEditing(true)}>Change</button>}
          <button className="link" onClick={remove}>Delete</button>
          {test === 'ok' && <span className="small">✓ The key works.</span>}
        </div>
      )}
      {key && !key.readable && <div className="error">This key can no longer be read, because the server's secret changed. Enter it again.</div>}
      {!key && serverKey && !editing && (
        <div className="row">
          <span>Questions use the server's AI key.</span>
          <button onClick={() => setEditing(true)}>Use my own key</button>
        </div>
      )}
      {(editing || (!key && !serverKey)) && (
        <KeyForm key={key?.updatedAt ?? 'new'} state={state} onCancel={editing ? () => setEditing(false) : null}
          onSaved={(s) => { setError(null); show(s) }} />
      )}
      {error && <div className="error small">{error.message}</div>}
    </section>
  )
}

function KeyForm({ state, onSaved, onCancel }) {
  const old = state.key
  const [f, setF] = useState({ provider: old?.provider ?? state.providers[0], model: old?.model ?? '', key: '' })
  const [error, setError] = useState(null)
  const [saving, setSaving] = useState(false)
  const set = (k) => (e) => setF({ ...f, [k]: e.target.value })
  // Another provider has other models, and must never get this one's key.
  const setProvider = (e) => setF({ ...f, provider: e.target.value, model: old?.provider === e.target.value ? old.model : '', key: '' })
  const p = providers[f.provider]
  const keep = old?.readable && old.provider === f.provider // the saved key can stay

  const save = (e) => {
    e.preventDefault()
    setSaving(true)
    setError(null)
    api('PUT', '/me/ai-key', f).then(onSaved, (e) => { setError(e); setSaving(false) })
  }
  return (
    <form onSubmit={save}>
      <p className="muted small">
        Your key answers only your questions, and you pay for its use. It is stored encrypted and never shown again.
        If someone else chose your password, change it first (Users page): they could log in as you and use the key.
        {p && <> Get one from <a href={p.url} target="_blank" rel="noreferrer">{p.where}</a>.</>}
      </p>
      {!window.isSecureContext && (
        <div className="error small">This page is not using HTTPS: others on the network could read the key while it is sent.</div>
      )}
      <div className="grid">
        <label>Provider
          <select id="ak-provider" value={f.provider} onChange={setProvider}>
            {state.providers.map((v) => <option key={v} value={v}>{label(v)}</option>)}
          </select>
        </label>
        <label>Model<input id="ak-model" value={f.model} onChange={set('model')} required placeholder={p?.model} /></label>
        <label>API key
          <input id="ak-key" type="password" autoComplete="off" value={f.key} onChange={set('key')} required={!keep}
            placeholder={keep ? 'leave empty to keep the saved key' : ''} />
        </label>
      </div>
      <div className="row">
        <button type="submit" disabled={saving}>{saving ? 'Saving…' : 'Save key'}</button>
        {onCancel && <button type="button" className="link" onClick={onCancel}>Cancel</button>}
      </div>
      {error && <div className="error small">{error.message}</div>}
    </form>
  )
}
