// Build service (pkg/ci) API shapes.

export type CIState =
  | 'queued'
  | 'running'
  | 'succeeded'
  | 'failed'
  | 'superseded'
  | 'canceled'
  | 'interrupted'

export interface CIJob {
  id: string
  game: string
  kind: 'compile' | 'package' | 'steam' | string
  platform: string
  repo: string
  sha: string
  branch?: string
  source?: string
  source_url?: string
  state: CIState
  queued_at: string
  started_at?: string
  finished_at?: string
  exit_code?: number
  message?: string
  errors?: string[]
  superseded_by?: string
  retry_of?: string
  box: string
  position?: number
  duration_sec: number
  url: string
}

export interface CIStatus {
  box: string
  enabled: boolean
  public_url: string
  running?: CIJob
  queued: number
  free_gb: number
  total_gb?: number
  disk_floor_gb: number
  work_root: string
  peers: string[]
  reporting: boolean
  report_error?: string
  lan_cancel?: boolean
  now: string
}

export interface BoxData {
  base: string // '' for this box
  status: CIStatus | null
  jobs: CIJob[]
  error?: string
  // updatedAt is when this box last answered (ms); 0 if it never has.
  updatedAt: number
  // fresh is true once this page load has heard from the box (or given up).
  fresh: boolean
}

export const isLive = (j: CIJob) => j.state === 'running' || j.state === 'queued'
