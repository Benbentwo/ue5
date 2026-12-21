import type { BoxData, CIJob } from './types'

// A box's dispatch token, remembered per box in this browser. Boxes keep
// different tokens, so a cancel sent to a peer uses that peer's.
const TOKEN_KEY = 'ue5-ci-token'
const tokenKey = (box: string) => `${TOKEN_KEY}:${box}`

function readToken(box: string): string {
  try {
    return localStorage.getItem(tokenKey(box)) ?? localStorage.getItem(TOKEN_KEY) ?? ''
  } catch {
    return ''
  }
}

function saveToken(box: string, token: string) {
  try {
    localStorage.setItem(tokenKey(box), token)
  } catch {
    /* private window: ask again next time */
  }
}

export function forgetToken(box: string) {
  try {
    localStorage.removeItem(tokenKey(box))
    localStorage.removeItem(TOKEN_KEY)
  } catch {
    /* ignore */
  }
}

export function hasToken(box: string): boolean {
  return readToken(box) !== ''
}

// boxFor finds which box (and so which base URL) owns a job.
export function boxFor(boxes: BoxData[], id: string): BoxData | undefined {
  return boxes.find((b) => b.jobs.some((j) => j.id === id))
}

// postAction sends cancel or retry to the box that owns the job. It returns the
// JSON body on success and throws an Error with a readable message otherwise.
// A cancel goes without a token when the box allows it from the local network.
export async function postAction(
  box: BoxData | undefined,
  job: CIJob,
  action: 'cancel' | 'retry',
): Promise<{ id?: string }> {
  const base = box?.base ?? ''
  const name = box?.status?.box ?? job.box
  const tokenless = action === 'cancel' && box?.status?.lan_cancel === true
  let token = tokenless ? '' : readToken(name)
  if (!tokenless && !token) {
    token = (
      window.prompt(
        `Paste the dispatch token of ${name} (its ~/.ue5/ci/token, or the token_file in its config). It is remembered in this browser.`,
      ) ?? ''
    ).trim()
    if (!token) throw new Error('canceled: no token given')
    saveToken(name, token)
  }
  const res = await fetch(`${base}/api/ci/jobs/${job.id}/${action}`, {
    method: 'POST',
    headers: token ? { Authorization: `Bearer ${token}` } : {},
  })
  const body = await res.json().catch(() => ({}))
  if (!res.ok) {
    if (res.status === 401) {
      forgetToken(name)
      throw new Error(`${name} did not accept the token (it has been forgotten; try again to enter it).`)
    }
    throw new Error(body.error ?? `${res.status} ${res.statusText}`)
  }
  return body
}

export function confirmCancel(job: CIJob): boolean {
  if (job.state !== 'running') return true
  return window.confirm(
    `Stop the running ${job.game} ${job.kind} · ${job.platform} on ${job.box}? The build is lost.`,
  )
}
