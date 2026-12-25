import { useCallback, useEffect, useState } from 'react'
import { get, post } from './api.js'
import { Overview, Jobs, JobDetail, Failures, Apps, Audit, Users, Login } from './pages.jsx'
import { Assistant } from './assistant.jsx'

// Pages live in the URL hash (#/jobs, #/jobs/<id>), so the server only
// has to serve index.html.
function useRoute() {
  const read = () => window.location.hash.replace(/^#\/?/, '').split('/')
  const [route, setRoute] = useState(read)
  useEffect(() => {
    const on = () => setRoute(read())
    window.addEventListener('hashchange', on)
    return () => window.removeEventListener('hashchange', on)
  }, [])
  return route
}

const NAV = [
  ['', 'Overview'],
  ['jobs', 'Jobs'],
  ['failures', 'Runs'],
  ['apps', 'Applications'],
  ['audit', 'Audit log'],
  ['users', 'Users'],
]

export default function App() {
  const [me, setMe] = useState(undefined) // undefined: loading, null: logged out
  const route = useRoute()

  const loadMe = useCallback(() => {
    get('/me').then(setMe, () => setMe(null))
  }, [])
  useEffect(loadMe, [loadMe])

  if (me === undefined) return <div className="center muted">Loading…</div>
  if (me === null) return <Login onLogin={loadMe} />

  // Keyless local dev shows as admin without a user; it can do everything.
  const canEdit = me.admin && me.user?.role !== 'viewer'
  const [page, id] = route
  let body
  switch (page) {
    case 'jobs':
      body = id ? <JobDetail id={id} canEdit={canEdit} /> : <Jobs canEdit={canEdit} />
      break
    case 'failures':
      body = <Failures />
      break
    case 'apps':
      body = <Apps canEdit={canEdit} />
      break
    case 'audit':
      body = <Audit />
      break
    case 'users':
      body = <Users me={me} canEdit={canEdit} />
      break
    case 'assistant':
      body = <Assistant ownKeys={me.aiKeys} />
      break
    default:
      body = <Overview />
  }

  return (
    <div className="layout">
      <nav className="side">
        <div className="brand">local-scheduler</div>
        {[...NAV, ...(me.assistant ? [['assistant', 'Assistant']] : [])].map(([path, label]) => (
          <a key={path} href={'#/' + path} className={page === path || (!page && !path) ? 'active' : ''}>
            {label}
          </a>
        ))}
        <div className="who">
          {me.user ? (
            <>
              <div>{me.user.email}</div>
              <div className="muted">{me.user.role}</div>
              <button className="link" onClick={() => post('/logout').then(() => setMe(null))}>
                Log out
              </button>
            </>
          ) : (
            <div className="muted">{me.admin ? 'admin (no login)' : `app ${me.app}`}</div>
          )}
        </div>
      </nav>
      <main>{body}</main>
    </div>
  )
}
