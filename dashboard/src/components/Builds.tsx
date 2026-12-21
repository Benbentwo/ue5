import { useEffect, useMemo, useState } from 'react'
import type { BoxData, CIJob } from '../ci/types'
import { isLive } from '../ci/types'
import { useBoxes } from '../ci/useBoxes'
import { ago, dur, when } from '../ci/format'
import { boxFor, confirmCancel, postAction } from '../ci/actions'
import JobDetail from './JobDetail'
import StateBadge from './StateBadge'

// Build service (pkg/ci) views. Every box serves the same API, so this page
// reads its own box plus every peer in its status and shows them together.

function note(j: CIJob): string {
  if (j.state === 'queued' && j.position) return `#${j.position} in line${j.message ? ' · ' + j.message : ''}`
  if (j.errors?.length) return j.errors[0]
  return j.message ?? ''
}

function DiskBar({ free, total, floor }: { free: number; total?: number; floor: number }) {
  const low = free < floor
  if (!total) {
    return <span className={low ? 'text-red-400' : ''}>{free} GB free{low ? ` (floor ${floor})` : ''}</span>
  }
  const used = Math.min(100, Math.max(0, ((total - free) / total) * 100))
  const floorAt = Math.min(100, Math.max(0, ((total - floor) / total) * 100))
  return (
    <div className="flex min-w-40 flex-1 items-center gap-2" title={`${free} of ${total} GB free; jobs need at least ${floor} GB`}>
      <div className="relative h-1.5 flex-1 overflow-hidden rounded bg-gray-800">
        <div className={`h-full ${low ? 'bg-red-500' : used > floorAt - 10 ? 'bg-orange-400' : 'bg-blue-500'}`} style={{ width: `${used}%` }} />
        <div className="absolute top-0 h-full w-px bg-gray-400" style={{ left: `${floorAt}%` }} />
      </div>
      <span className={`whitespace-nowrap ${low ? 'text-red-400' : ''}`}>{free} GB free</span>
    </div>
  )
}

function BoxCard({ box }: { box: BoxData }) {
  const s = box.status
  const name = s?.box ?? (box.base || 'this box')
  if (!s) {
    return (
      <div className="rounded-lg border border-gray-800 bg-gray-900 p-4">
        <div className="font-semibold text-gray-200">{name}</div>
        {box.error ? (
          <div className="mt-1 text-sm text-red-400">Unreachable: {box.error}</div>
        ) : (
          <div className="mt-2 h-4 w-1/2 animate-pulse rounded bg-gray-800" />
        )}
      </div>
    )
  }
  const stale = !!box.error || !box.fresh
  return (
    <div className={`rounded-lg border bg-gray-900 p-4 ${box.error ? 'border-red-900' : 'border-gray-800'}`}>
      <div className="flex items-center justify-between gap-2">
        <div className="flex items-center gap-2 font-semibold text-gray-100">
          <span className={`h-2 w-2 rounded-full ${box.error ? 'bg-red-500' : s.running ? 'bg-yellow-400' : s.enabled ? 'bg-green-500' : 'bg-gray-600'}`} />
          {s.box}
        </div>
        <span className={`text-xs ${s.enabled ? 'text-green-400' : 'text-gray-500'}`}>
          {s.enabled ? 'taking builds' : 'build service off'}
        </span>
      </div>
      {box.error && (
        <div className="mt-1 text-xs text-red-400">
          Unreachable: {box.error}. Showing what it said {ago(box.updatedAt)}.
        </div>
      )}
      <div className={`mt-2 text-sm text-gray-300 ${stale ? 'opacity-60' : ''}`}>
        {s.running ? (
          <a href={`#/ci/${s.running.id}`} className="hover:underline">
            <span className="text-yellow-300">building</span> {s.running.game} {s.running.kind} · {s.running.platform}
            <span className="text-gray-500"> · {dur(s.running.duration_sec)}</span>
          </a>
        ) : (
          <span className="text-gray-500">idle</span>
        )}
      </div>
      <div className={`mt-3 flex flex-wrap items-center gap-x-4 gap-y-2 text-xs text-gray-400 ${stale ? 'opacity-60' : ''}`}>
        <span>{s.queued} queued</span>
        <DiskBar free={s.free_gb} total={s.total_gb} floor={s.disk_floor_gb} />
        {!s.reporting && <span className="text-orange-400">no Azure PAT: not reporting</span>}
      </div>
      {s.report_error && (
        <div className="mt-2 text-xs text-red-400">
          Azure reporting is failing: {s.report_error}. Run <code>ue5 ci doctor</code> on {s.box}.
        </div>
      )}
    </div>
  )
}

type View = 'all' | 'active' | 'failed'

const views: { key: View; label: string; match: (j: CIJob) => boolean }[] = [
  { key: 'all', label: 'All', match: () => true },
  { key: 'active', label: 'Active', match: isLive },
  { key: 'failed', label: 'Failed', match: (j) => j.state === 'failed' || j.state === 'interrupted' },
]

function readPref<T extends string>(key: string, fallback: T): T {
  try {
    return (localStorage.getItem(`ue5-ci-${key}`) as T) ?? fallback
  } catch {
    return fallback
  }
}

function usePref<T extends string>(key: string, fallback: T): [T, (v: T) => void] {
  const [v, setV] = useState<T>(() => readPref(key, fallback))
  return [
    v,
    (next: T) => {
      setV(next)
      try {
        localStorage.setItem(`ue5-ci-${key}`, next)
      } catch {
        /* ignore */
      }
    },
  ]
}

function JobTable({ jobs, boxes, loading }: { jobs: CIJob[]; boxes: BoxData[]; loading: boolean }) {
  const [game, setGame] = usePref<string>('game', '')
  const [box, setBox] = usePref<string>('box', '')
  const [view, setView] = usePref<View>('view', 'all')
  const [hideSuperseded, setHideSuperseded] = usePref<'1' | '0'>('hide-superseded', '1')
  const [busy, setBusy] = useState<string | null>(null)
  const [error, setError] = useState<string | null>(null)

  const cancel = async (e: React.MouseEvent, j: CIJob) => {
    e.stopPropagation()
    if (!confirmCancel(j)) return
    setError(null)
    setBusy(j.id)
    try {
      await postAction(boxFor(boxes, j.id), j, 'cancel')
    } catch (err) {
      setError(`Cancel ${j.game} ${j.kind} · ${j.platform}: ${err instanceof Error ? err.message : String(err)}`)
    } finally {
      setBusy(null)
    }
  }

  const games = useMemo(() => Array.from(new Set(jobs.map((j) => j.game))).sort(), [jobs])
  const boxNames = useMemo(() => Array.from(new Set(jobs.map((j) => j.box))).sort(), [jobs])
  const match = views.find((v) => v.key === view)?.match ?? (() => true)
  const shown = jobs.filter(
    (j) =>
      (!game || j.game === game) &&
      (!box || j.box === box) &&
      match(j) &&
      !(hideSuperseded === '1' && j.state === 'superseded'),
  )
  const count = (m: (j: CIJob) => boolean) => jobs.filter((j) => (!game || j.game === game) && (!box || j.box === box) && m(j)).length

  const select = 'rounded border border-gray-700 bg-gray-800 px-2 py-1 text-gray-300'
  return (
    <div className="rounded-lg border border-gray-800 bg-gray-900">
      <div className="flex flex-wrap items-center gap-3 border-b border-gray-800 px-4 py-2 text-sm">
        <div className="flex overflow-hidden rounded border border-gray-700">
          {views.map((v) => (
            <button
              key={v.key}
              onClick={() => setView(v.key)}
              className={`px-3 py-1 ${view === v.key ? 'bg-gray-700 text-gray-100' : 'text-gray-400 hover:bg-gray-800'}`}
            >
              {v.label}
              {v.key !== 'all' && <span className="ml-1 text-xs text-gray-500">{count(v.match)}</span>}
            </button>
          ))}
        </div>
        <select value={game} onChange={(e) => setGame(e.target.value)} className={select}>
          <option value="">All games</option>
          {games.map((g) => (
            <option key={g}>{g}</option>
          ))}
        </select>
        {boxNames.length > 1 && (
          <select value={box} onChange={(e) => setBox(e.target.value)} className={select}>
            <option value="">All boxes</option>
            {boxNames.map((b) => (
              <option key={b}>{b}</option>
            ))}
          </select>
        )}
        <label className="flex items-center gap-2 text-gray-400">
          <input
            type="checkbox"
            checked={hideSuperseded === '1'}
            onChange={(e) => setHideSuperseded(e.target.checked ? '1' : '0')}
          />
          hide superseded
        </label>
        <span className="ml-auto text-xs text-gray-500">
          {shown.length} of {jobs.length}
        </span>
      </div>
      {error && <div className="border-b border-gray-800 px-4 py-2 text-sm text-red-400">{error}</div>}
      <div className="overflow-x-auto">
        <table className="w-full text-left text-sm">
          <thead className="text-xs uppercase text-gray-500">
            <tr>
              <th className="px-4 py-2">State</th>
              <th className="px-4 py-2">Game</th>
              <th className="px-4 py-2">Job</th>
              <th className="px-4 py-2">Commit</th>
              <th className="px-4 py-2">Box</th>
              <th className="px-4 py-2">When</th>
              <th className="px-4 py-2">Took</th>
              <th className="px-4 py-2">Note</th>
              <th className="px-4 py-2"></th>
            </tr>
          </thead>
          <tbody>
            {shown.map((j) => (
              <tr
                key={`${j.box}/${j.id}`}
                onClick={() => (window.location.hash = `#/ci/${j.id}`)}
                className={`cursor-pointer border-t border-gray-800 hover:bg-gray-800/60 ${j.state === 'superseded' ? 'opacity-50' : ''} ${j.state === 'running' ? 'bg-yellow-500/5' : ''}`}
              >
                <td className="px-4 py-2"><StateBadge state={j.state} /></td>
                <td className="px-4 py-2 text-gray-200">{j.game}</td>
                <td className="whitespace-nowrap px-4 py-2 text-gray-300">{j.kind} · {j.platform}</td>
                <td className="px-4 py-2 font-mono text-xs text-gray-400" title={j.branch ? `${j.branch} @ ${j.sha}` : j.sha}>
                  {j.sha.slice(0, 9)}
                  {j.branch && j.branch !== 'main' && j.branch !== 'master' && (
                    <span className="ml-1 rounded bg-gray-800 px-1 font-sans text-gray-400">{j.branch}</span>
                  )}
                </td>
                <td className="px-4 py-2 text-gray-400">{j.box}</td>
                <td className="whitespace-nowrap px-4 py-2 text-gray-400" title={when(j.queued_at)}>{ago(j.queued_at)}</td>
                <td className="whitespace-nowrap px-4 py-2 text-gray-400">{dur(j.duration_sec)}</td>
                <td className={`max-w-md truncate px-4 py-2 ${j.errors?.length ? 'text-red-300/80' : 'text-gray-400'}`} title={note(j)}>{note(j)}</td>
                <td className="px-4 py-2 text-right">
                  {isLive(j) && (
                    <button
                      onClick={(e) => cancel(e, j)}
                      disabled={busy === j.id}
                      className="rounded bg-gray-800 px-2 py-0.5 text-xs text-gray-200 hover:bg-red-900 disabled:opacity-50"
                    >
                      {busy === j.id ? 'Canceling…' : 'Cancel'}
                    </button>
                  )}
                </td>
              </tr>
            ))}
            {loading &&
              shown.length === 0 &&
              [0, 1, 2, 3, 4].map((i) => (
                <tr key={`sk${i}`} className="border-t border-gray-800">
                  <td colSpan={9} className="px-4 py-3">
                    <div className="h-3 animate-pulse rounded bg-gray-800" style={{ width: `${90 - i * 12}%` }} />
                  </td>
                </tr>
              ))}
            {!loading && shown.length === 0 && (
              <tr>
                <td colSpan={9} className="px-4 py-6 text-center text-gray-500">
                  {jobs.length ? 'No builds match these filters.' : 'No builds yet.'}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </div>
  )
}

function Summary({ jobs, boxes, onRefresh }: { jobs: CIJob[]; boxes: BoxData[]; onRefresh: () => void }) {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(t)
  }, [])
  const running = jobs.filter((j) => j.state === 'running').length
  const queued = jobs.filter((j) => j.state === 'queued').length
  const dayAgo = now - 86400_000
  const recent = jobs.filter((j) => j.finished_at && new Date(j.finished_at).getTime() > dayAgo)
  const ok = recent.filter((j) => j.state === 'succeeded').length
  const bad = recent.filter((j) => j.state === 'failed' || j.state === 'interrupted').length
  const answered = boxes.filter((b) => b.fresh && !b.error)
  const updated = answered.length ? Math.min(...answered.map((b) => b.updatedAt)) : 0
  return (
    <div className="flex flex-wrap items-center gap-x-6 gap-y-1 text-sm text-gray-400">
      <span><span className="text-yellow-300">{running}</span> building</span>
      <span><span className="text-gray-200">{queued}</span> queued</span>
      <span>
        last 24h: <span className="text-green-300">{ok}</span> passed
        {bad > 0 && <>, <span className="text-red-300">{bad} failed</span></>}
      </span>
      <span className="ml-auto flex items-center gap-3 text-xs text-gray-500">
        {updated ? `updated ${ago(updated)}` : 'loading…'}
        <button onClick={onRefresh} className="rounded px-2 py-0.5 text-gray-400 hover:bg-gray-800 hover:text-gray-200">Refresh</button>
      </span>
    </div>
  )
}

export default function Builds({ jobId }: { jobId?: string }) {
  const { boxes, refresh } = useBoxes()
  const jobs = useMemo(
    () => boxes.flatMap((b) => b.jobs).sort((a, b) => b.queued_at.localeCompare(a.queued_at)),
    [boxes],
  )
  const running = jobs.filter((j) => j.state === 'running').length
  useEffect(() => {
    const before = document.title
    document.title = running ? `(${running} building) ue5 builds` : 'ue5 builds'
    return () => {
      document.title = before
    }
  }, [running])

  if (jobId) return <JobDetail key={jobId} id={jobId} boxes={boxes} />
  const loading = boxes.length === 0 || boxes.every((b) => !b.status && !b.error)
  return (
    <div className="flex flex-col gap-4">
      <Summary jobs={jobs} boxes={boxes} onRefresh={refresh} />
      <div className="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
        {boxes.length === 0 && <BoxCard box={{ base: '', status: null, jobs: [], updatedAt: 0, fresh: false }} />}
        {boxes.map((b) => (
          <BoxCard key={b.base || 'self'} box={b} />
        ))}
      </div>
      <JobTable jobs={jobs} boxes={boxes} loading={loading} />
    </div>
  )
}
