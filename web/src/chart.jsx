import { useState } from 'react'

// HourlyRuns: one stacked bar per hour, successful runs (series 1) under
// failed runs (series 2). Legend above, tooltip on hover, one y-axis.
// hours: [{ hour: Date, ok: number, failed: number }]
export function HourlyRuns({ hours }) {
  const [hover, setHover] = useState(null)
  const W = 720, H = 220, L = 44, R = 8, T = 10, B = 26
  const max = Math.max(1, ...hours.map((h) => h.ok + h.failed))
  const step = niceStep(max)
  const top = Math.ceil(max / step) * step
  const y = (v) => T + (H - T - B) * (1 - v / top)
  const band = (W - L - R) / hours.length
  const bw = Math.max(2, Math.min(24, band - 4))
  const ticks = []
  for (let v = 0; v <= top; v += step) ticks.push(v)

  return (
    <figure className="chart">
      <div className="legend">
        <span><i className="swatch s1" />Successful runs</span>
        <span><i className="swatch s2" />Failed runs</span>
      </div>
      <svg viewBox={`0 0 ${W} ${H}`} role="img" aria-label="Runs per hour, last 24 hours">
        {ticks.map((v) => (
          <g key={v}>
            <line x1={L} x2={W - R} y1={y(v)} y2={y(v)} className="grid" />
            <text x={L - 6} y={y(v) + 4} className="axis" textAnchor="end">{v}</text>
          </g>
        ))}
        {hours.map((h, i) => {
          const x = L + i * band + (band - bw) / 2
          const okTop = y(h.ok)
          const failTop = y(h.ok + h.failed)
          const gap = h.ok > 0 && h.failed > 0 ? 2 : 0 // surface gap between stacked fills
          return (
            <g key={i} onMouseEnter={() => setHover(i)} onMouseLeave={() => setHover(null)}>
              {/* hit target: the whole column, bigger than the mark */}
              <rect x={L + i * band} y={T} width={band} height={H - T - B} fill="transparent" />
              {h.ok > 0 && <Bar x={x} y={okTop} w={bw} h={y(0) - okTop} cls="s1" round={h.failed === 0} />}
              {h.failed > 0 && <Bar x={x} y={failTop} w={bw} h={okTop - failTop - gap} cls="s2" round />}
              {(hours.length - 1 - i) % 3 === 0 && ( /* every 3 hours, counted back from now */
                <text x={x + bw / 2} y={H - 8} className="axis" textAnchor="middle">
                  {h.hour.getHours().toString().padStart(2, '0')}:00
                </text>
              )}
            </g>
          )
        })}
        <line x1={L} x2={W - R} y1={y(0)} y2={y(0)} className="baseline" />
      </svg>
      {hover != null && (
        <div className="tooltip" style={{ left: `${((L + hover * band + band / 2) / W) * 100}%` }}>
          <b>{hours[hover].hour.toLocaleString(undefined, { weekday: 'short', hour: '2-digit', minute: '2-digit' })}</b>
          <div><i className="swatch s1" />{hours[hover].ok} successful</div>
          <div><i className="swatch s2" />{hours[hover].failed} failed</div>
        </div>
      )}
      <details className="tableview">
        <summary>Show as table</summary>
        <table>
          <thead><tr><th>Hour</th><th className="num">Successful</th><th className="num">Failed</th></tr></thead>
          <tbody>
            {hours.map((h, i) => (
              <tr key={i}>
                <td>{h.hour.toLocaleString(undefined, { weekday: 'short', hour: '2-digit', minute: '2-digit' })}</td>
                <td className="num">{h.ok}</td><td className="num">{h.failed}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </details>
    </figure>
  )
}

// Bar has a 4px rounded top and a square base on the baseline.
function Bar({ x, y, w, h, cls, round }) {
  if (h <= 0) return null
  const r = round ? Math.min(4, w / 2, h) : 0
  const d = `M${x},${y + h} V${y + r} Q${x},${y} ${x + r},${y} H${x + w - r} Q${x + w},${y} ${x + w},${y + r} V${y + h} Z`
  return <path d={d} className={cls} />
}

function niceStep(max) {
  const raw = max / 4
  const p = 10 ** Math.floor(Math.log10(raw))
  return [1, 2, 5, 10].map((m) => m * p).find((s) => s >= raw)
}
