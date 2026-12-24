// Calls the scheduler's own API with the session cookie. Changes carry
// X-Requested-By, which the server requires for cookie-authenticated changes.
export class ApiError extends Error {
  constructor(status, code, message) {
    super(message)
    this.status = status
    this.code = code
  }
}

export async function api(method, path, body, extraHeaders = {}) {
  const res = await fetch(path, {
    method,
    credentials: 'same-origin',
    headers: {
      ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}),
      ...(method !== 'GET' ? { 'X-Requested-By': 'dashboard' } : {}),
      ...extraHeaders,
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  })
  if (res.status === 204) return null
  const data = await res.json().catch(() => null)
  if (!res.ok) {
    throw new ApiError(res.status, data?.error?.code ?? 'error', data?.error?.message ?? res.statusText)
  }
  return data
}

export const get = (path) => api('GET', path)
export const post = (path, body) => api('POST', path, body)
export const del = (path) => api('DELETE', path)

// query builds "?a=1&b=2" from the values that are set.
export function query(params) {
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(params)) if (v !== '' && v != null) q.set(k, v)
  const s = q.toString()
  return s ? '?' + s : ''
}

export function fmtTime(t) {
  if (!t) return '—'
  return new Date(t).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'medium' })
}

export function fmtMs(ms) {
  if (ms == null) return '—'
  return ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(1)} s`
}

// toISO turns a <input type="datetime-local"> value into RFC 3339 (UTC).
export const toISO = (local) => (local ? new Date(local).toISOString().replace(/\.\d{3}Z$/, 'Z') : '')
