import { useCallback, useEffect, useRef, useState } from 'react'
import type { BoxData, CIJob, CIStatus } from './types'

// useBoxes reads this box plus every peer in its status. Each box is fetched
// on its own and shown the moment it answers, so one slow or sleeping peer
// never holds up the page; a request that takes longer than TIMEOUT_MS is
// dropped and retried on the next poll. The last answer from every box is kept
// in localStorage, so a reload paints at once and then refreshes.

const POLL_MS = 5000
const TIMEOUT_MS = 6000
const JOB_LIMIT = 60
const CACHE_KEY = 'ue5-ci-cache-v1'

interface Cache {
  boxes: Pick<BoxData, 'base' | 'status' | 'jobs' | 'updatedAt'>[]
}

function readCache(): BoxData[] {
  try {
    const c = JSON.parse(localStorage.getItem(CACHE_KEY) ?? 'null') as Cache | null
    if (!c?.boxes) return []
    return c.boxes.map((b) => ({ ...b, fresh: false }))
  } catch {
    return []
  }
}

function writeCache(boxes: BoxData[]) {
  try {
    const c: Cache = {
      boxes: boxes
        .filter((b) => b.status)
        .map(({ base, status, jobs, updatedAt }) => ({ base, status, jobs, updatedAt })),
    }
    localStorage.setItem(CACHE_KEY, JSON.stringify(c))
  } catch {
    /* private window or full storage: no cache, just slower reloads */
  }
}

export async function getJSON<T>(url: string, timeoutMs = TIMEOUT_MS): Promise<T> {
  const res = await fetch(url, { signal: AbortSignal.timeout(timeoutMs) })
  if (!res.ok) {
    const err = new Error(`${res.status} ${res.statusText}`) as Error & { status?: number }
    err.status = res.status
    throw err
  }
  return res.json()
}

function describe(e: unknown): string {
  if (e instanceof DOMException && (e.name === 'TimeoutError' || e.name === 'AbortError')) {
    return `no answer in ${TIMEOUT_MS / 1000}s`
  }
  if (e instanceof TypeError) return 'cannot reach it (asleep, offline, or name does not resolve)'
  return e instanceof Error ? e.message : String(e)
}

// Boxes on an older ue5 have no /overview; remember them and use two calls.
const noOverview = new Set<string>()

async function fetchBox(base: string): Promise<{ status: CIStatus; jobs: CIJob[] }> {
  if (!noOverview.has(base)) {
    try {
      return await getJSON<{ status: CIStatus; jobs: CIJob[] }>(`${base}/api/ci/overview?limit=${JOB_LIMIT}`)
    } catch (e) {
      if ((e as { status?: number }).status !== 404) throw e
      noOverview.add(base)
    }
  }
  const [status, jobs] = await Promise.all([
    getJSON<CIStatus>(`${base}/api/ci/status`),
    getJSON<{ jobs: CIJob[] }>(`${base}/api/ci/jobs?limit=${JOB_LIMIT}`),
  ])
  return { status, jobs: jobs.jobs }
}

const norm = (p: string) => p.replace(/\/$/, '')

export function useBoxes(): { boxes: BoxData[]; refresh: () => void } {
  const [boxes, setBoxes] = useState<BoxData[]>(readCache)
  const refreshRef = useRef<() => void>(() => {})

  useEffect(() => {
    let alive = true
    const inflight = new Set<string>()
    let known: string[] = []

    const put = (base: string, patch: Partial<BoxData>) => {
      setBoxes((old) => {
        const i = old.findIndex((b) => b.base === base)
        const prev: BoxData = i >= 0 ? old[i] : { base, status: null, jobs: [], updatedAt: 0, fresh: false }
        const next = { ...prev, ...patch }
        let out = i >= 0 ? old.map((b, k) => (k === i ? next : b)) : [...old, next]
        // Keep this box first and peers in the order this box lists them;
        // drop peers it no longer lists.
        const self = out.find((b) => b.base === '')
        if (self?.status) {
          const peers = self.status.peers.map(norm)
          out = out
            .filter((b) => b.base === '' || peers.includes(b.base))
            .sort((a, b) => (a.base === '' ? -1 : b.base === '' ? 1 : peers.indexOf(a.base) - peers.indexOf(b.base)))
        }
        known = out.map((b) => b.base)
        writeCache(out)
        return out
      })
    }

    const load = (base: string) => {
      if (inflight.has(base)) return
      inflight.add(base)
      fetchBox(base)
        .then(({ status, jobs }) => {
          if (!alive) return
          put(base, { status, jobs, error: undefined, updatedAt: Date.now(), fresh: true })
          if (base === '') {
            for (const p of status.peers.map(norm)) {
              if (!known.includes(p)) put(p, {}) // a placeholder card while it loads
              load(p)
            }
          }
        })
        .catch((e) => {
          if (alive) put(base, { error: describe(e), fresh: true })
        })
        .finally(() => inflight.delete(base))
    }

    const refresh = () => {
      load('')
      // Peers we already know start now instead of after this box answers.
      known.filter((b) => b !== '').forEach(load)
    }
    refreshRef.current = refresh

    known = readCache().map((b) => b.base)
    refresh()
    const t = setInterval(() => {
      if (!document.hidden) refresh()
    }, POLL_MS)
    const onVisible = () => {
      if (!document.hidden) refresh()
    }
    document.addEventListener('visibilitychange', onVisible)
    return () => {
      alive = false
      clearInterval(t)
      document.removeEventListener('visibilitychange', onVisible)
    }
  }, [])

  const refresh = useCallback(() => refreshRef.current(), [])
  return { boxes, refresh }
}
