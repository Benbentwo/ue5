import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { BoxData, CIJob } from '../ci/types'
import { isLive } from '../ci/types'
import { getJSON } from '../ci/useBoxes'
import { ago, dur, when } from '../ci/format'
import { boxFor, confirmCancel, forgetToken, hasToken, postAction } from '../ci/actions'
import StateBadge from './StateBadge'

const LIVE_POLL_MS = 2000
// The first load shows the end of the log; older lines load on request.
const FIRST_TAIL = 256 * 1024
// A long build keeps only the newest part of its log on screen while it runs.
const KEEP_LIVE = 2 * 1024 * 1024

// useJobBase works out which box owns the job. Usually the job list already
// says; for a link to an older job it asks every box at once.
function useJobBase(id: string, boxes: BoxData[]): { base: string | null | undefined; owner?: BoxData } {
  const owner = boxFor(boxes, id)
  const [probed, setProbed] = useState<string | null | undefined>(undefined)
  const settled = boxes.length > 0 && boxes.every((b) => b.fresh)
  const bases = boxes.map((b) => b.base).join('|')
  useEffect(() => {
    if (owner || !settled || probed !== undefined) return
    let alive = true
    const all = bases.split('|')
    Promise.any(all.map((b) => getJSON<CIJob>(`${b}/api/ci/jobs/${id}`).then(() => b)))
      .then((b) => alive && setProbed(b))
      .catch(() => alive && setProbed(null))
    return () => {
      alive = false
    }
  }, [owner, settled, probed, bases, id])
  if (owner) return { base: owner.base, owner }
  return { base: probed, owner: boxes.find((b) => b.base === probed) }
}

type Level = 'error' | 'warning' | null
const errorRe = /(\berror\b|\bfatal\b|\bfailed\b|exception|exit code [1-9])/i
const warnRe = /\bwarning\b/i

function level(line: string): Level {
  if (errorRe.test(line) && !/\b0 error/i.test(line)) return 'error'
  if (warnRe.test(line) && !/\b0 warning/i.test(line)) return 'warning'
  return null
}

function LogView({ text, live, rawUrl, truncated, onLoadAll }: {
  text: string
  live: boolean
  rawUrl: string
  truncated: boolean
  onLoadAll: () => void
}) {
  const pre = useRef<HTMLDivElement>(null)
  const [follow, setFollow] = useState(true)
  const [wrap, setWrap] = useState(false)
  const [errIdx, setErrIdx] = useState(-1)
  const lines = useMemo(() => (text ? text.replace(/\n$/, '').split('\n') : []), [text])
  const levels = useMemo(() => lines.map(level), [lines])
  const errorLines = useMemo(() => levels.flatMap((l, i) => (l === 'error' ? [i] : [])), [levels])

  useLayoutEffect(() => {
    if (follow && pre.current) pre.current.scrollTop = pre.current.scrollHeight
  }, [text, follow])

  const onScroll = () => {
    const el = pre.current
    if (!el) return
    const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 40
    if (atBottom !== follow) setFollow(atBottom)
  }

  const jump = (dir: 1 | -1) => {
    if (!errorLines.length) return
    const next = (errIdx + dir + errorLines.length) % errorLines.length
    setErrIdx(next)
    setFollow(false)
    pre.current?.querySelector(`[data-line="${errorLines[next]}"]`)?.scrollIntoView({ block: 'center' })
  }

  const btn = 'rounded px-2 py-0.5 hover:bg-gray-800 hover:text-gray-200'
  return (
    <div className="flex flex-col overflow-hidden rounded-lg border border-gray-800 bg-black">
      <div className="flex flex-wrap items-center gap-2 border-b border-gray-800 bg-gray-900 px-3 py-1.5 text-xs text-gray-400">
        <span>{lines.length.toLocaleString()} lines</span>
        {errorLines.length > 0 && (
          <span className="flex items-center gap-1 text-red-300">
            {errorLines.length} error line{errorLines.length > 1 ? 's' : ''}
            <button onClick={() => jump(-1)} className={btn} title="Previous error">↑</button>
            <button onClick={() => jump(1)} className={btn} title="Next error">↓</button>
          </span>
        )}
        <span className="ml-auto flex items-center gap-1">
          {truncated && <button onClick={onLoadAll} className={btn}>Load full log</button>}
          <button onClick={() => setWrap(!wrap)} className={`${btn} ${wrap ? 'text-gray-100' : ''}`}>Wrap</button>
          {live && (
            <button onClick={() => setFollow(!follow)} className={`${btn} ${follow ? 'text-blue-300' : ''}`}>
              {follow ? 'Following' : 'Follow'}
            </button>
          )}
          <a href={rawUrl} target="_blank" rel="noreferrer" className={btn}>Raw</a>
        </span>
      </div>
      <div
        ref={pre}
        onScroll={onScroll}
        className={`h-[65vh] overflow-auto p-3 font-mono text-xs leading-5 text-gray-300 ${wrap ? 'whitespace-pre-wrap break-all' : 'whitespace-pre'}`}
      >
        {truncated && <div className="text-gray-600">… earlier lines not loaded</div>}
        {lines.map((l, i) => (
          <div
            key={i}
            data-line={i}
            className={
              levels[i] === 'error'
                ? `bg-red-500/10 text-red-300 ${errorLines[errIdx] === i ? 'outline outline-1 outline-red-500' : ''}`
                : levels[i] === 'warning'
                  ? 'text-yellow-200/80'
                  : undefined
            }
          >
            {l || ' '}
          </div>
        ))}
        {!lines.length && <div className="text-gray-500">{live ? 'Waiting for output…' : 'No log.'}</div>}
      </div>
    </div>
  )
}

export default function JobDetail({ id, boxes }: { id: string; boxes: BoxData[] }) {
  const { base, owner } = useJobBase(id, boxes)
  const listed = owner?.jobs.find((j) => j.id === id) ?? null
  const [fetched, setFetched] = useState<CIJob | null>(null)
  const job = fetched ?? listed
  const [log, setLog] = useState('')
  const [truncated, setTruncated] = useState(false)
  const [full, setFull] = useState(false)
  const [actionError, setActionError] = useState<string | null>(null)
  const size = useRef(0)
  const live = job ? isLive(job) : true

  useEffect(() => {
    if (base == null) return
    let alive = true
    let timer: ReturnType<typeof setTimeout> | undefined
    size.current = 0
    async function load() {
      let again = true
      try {
        const j = await getJSON<CIJob>(`${base}/api/ci/jobs/${id}`)
        if (!alive) return
        setFetched(j)
        const first = size.current === 0
        const q = first ? (full ? '' : `tail=${FIRST_TAIL}`) : `offset=${size.current}`
        const res = await fetch(`${base}/api/ci/jobs/${id}/log?${q}`)
        const text = await res.text()
        const n = Number(res.headers.get('X-Log-Size') ?? '0')
        if (!alive) return
        if (first) {
          setTruncated(!full && n > text.length + 1 && n > FIRST_TAIL)
          // A tail starts mid-line: drop the partial first line.
          setLog(!full && n > FIRST_TAIL ? text.slice(text.indexOf('\n') + 1) : text)
        } else if (text) {
          setLog((old) => {
            const next = old + text
            if (next.length <= KEEP_LIVE) return next
            setTruncated(true)
            const cut = next.length - KEEP_LIVE / 2
            return next.slice(next.indexOf('\n', cut) + 1)
          })
        }
        size.current = n
        // A finished build's log never changes, so stop asking.
        again = isLive(j)
      } catch {
        /* the next poll retries */
      }
      if (alive && again) timer = setTimeout(load, document.hidden ? LIVE_POLL_MS * 5 : LIVE_POLL_MS)
    }
    load()
    return () => {
      alive = false
      clearTimeout(timer)
    }
  }, [id, base, full])

  const act = useCallback(
    async (action: 'cancel' | 'retry') => {
      if (!job) return
      setActionError(null)
      if (action === 'cancel' && !confirmCancel(job)) return
      try {
        const body = await postAction(owner, job, action)
        if (action === 'retry' && body.id) window.location.hash = `#/ci/${body.id}`
      } catch (e) {
        setActionError(e instanceof Error ? e.message : String(e))
      }
    },
    [owner, job],
  )

  const back = <a href="#/ci" className="text-sm text-blue-400 hover:underline">← all builds</a>
  if (base === null) {
    return (
      <div className="flex flex-col gap-4">
        {back}
        <div className="text-gray-400">No box knows build {id}. It may have been trimmed from the history.</div>
      </div>
    )
  }
  if (!job) {
    return (
      <div className="flex flex-col gap-4">
        {back}
        <div className="h-28 animate-pulse rounded-lg border border-gray-800 bg-gray-900" />
        <div className="h-[65vh] animate-pulse rounded-lg border border-gray-800 bg-black" />
      </div>
    )
  }
  return (
    <div className="flex flex-col gap-4">
      {back}
      <div className="rounded-lg border border-gray-800 bg-gray-900 p-4">
        <div className="flex flex-wrap items-center gap-3">
          <StateBadge state={job.state} />
          <span className="text-lg font-semibold text-gray-100">
            {job.game} {job.kind} · {job.platform}
          </span>
          <span className="font-mono text-sm text-gray-400" title={job.sha}>{job.sha.slice(0, 12)}</span>
          {job.branch && <span className="rounded bg-gray-800 px-1.5 text-xs text-gray-400">{job.branch}</span>}
          <span className="text-sm text-gray-400">on {job.box}</span>
          <span className="ml-auto flex gap-2">
            {isLive(job) ? (
              <button onClick={() => act('cancel')} className="rounded bg-gray-800 px-3 py-1 text-sm text-gray-200 hover:bg-gray-700">
                Cancel
              </button>
            ) : (
              <button onClick={() => act('retry')} className="rounded bg-blue-600 px-3 py-1 text-sm text-white hover:bg-blue-500">
                Retry
              </button>
            )}
          </span>
        </div>
        {actionError && <div className="mt-2 text-sm text-red-400">{actionError}</div>}
        {hasToken(job.box) && (
          <button
            onClick={() => {
              forgetToken(job.box)
              setActionError(null)
            }}
            className="mt-2 text-xs text-gray-500 hover:text-gray-300 hover:underline"
          >
            Forget {job.box}'s token in this browser
          </button>
        )}
        <dl className="mt-3 grid grid-cols-2 gap-x-6 gap-y-1 text-sm md:grid-cols-4">
          <dt className="text-gray-500">Queued</dt>
          <dd className="text-gray-300" title={when(job.queued_at)}>{ago(job.queued_at)}</dd>
          <dt className="text-gray-500">Took</dt>
          <dd className="text-gray-300">{dur(job.duration_sec) || '—'}</dd>
          <dt className="text-gray-500">From</dt>
          <dd className="text-gray-300">
            {job.source_url ? <a className="text-blue-400 hover:underline" href={job.source_url}>{job.source}</a> : job.source || '—'}
          </dd>
          <dt className="text-gray-500">Exit</dt>
          <dd className="text-gray-300">{job.exit_code ?? '—'}</dd>
          {job.retry_of && (
            <>
              <dt className="text-gray-500">Retry of</dt>
              <dd className="text-gray-300"><a className="text-blue-400 hover:underline" href={`#/ci/${job.retry_of}`}>{job.retry_of.slice(0, 8)}</a></dd>
            </>
          )}
          {job.superseded_by && (
            <>
              <dt className="text-gray-500">Replaced by</dt>
              <dd className="text-gray-300"><a className="text-blue-400 hover:underline" href={`#/ci/${job.superseded_by}`}>{job.superseded_by.slice(0, 8)}</a></dd>
            </>
          )}
          {job.message && (<><dt className="text-gray-500">Note</dt><dd className="col-span-3 text-gray-300">{job.message}</dd></>)}
        </dl>
        {job.errors && job.errors.length > 0 && (
          <div className="mt-4">
            <div className="mb-1 text-xs uppercase text-gray-500">Key error lines</div>
            <ul className="space-y-1 font-mono text-xs text-red-300">
              {job.errors.map((e, i) => (
                <li key={i} className="break-all">{e}</li>
              ))}
            </ul>
          </div>
        )}
      </div>
      <LogView
        text={log}
        live={live}
        rawUrl={`${base ?? ''}/api/ci/jobs/${id}/log`}
        truncated={truncated}
        onLoadAll={() => setFull(true)}
      />
    </div>
  )
}
