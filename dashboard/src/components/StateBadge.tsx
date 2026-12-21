import type { CIState } from '../ci/types'

const stateStyle: Record<CIState, string> = {
  queued: 'bg-gray-700 text-gray-200',
  running: 'bg-yellow-500/20 text-yellow-300',
  succeeded: 'bg-green-500/20 text-green-300',
  failed: 'bg-red-500/20 text-red-300',
  superseded: 'bg-gray-800 text-gray-500',
  canceled: 'bg-gray-800 text-gray-400',
  interrupted: 'bg-orange-500/20 text-orange-300',
}

export default function StateBadge({ state }: { state: CIState }) {
  return (
    <span className={`inline-flex items-center gap-1 rounded px-2 py-0.5 text-xs font-medium ${stateStyle[state] ?? stateStyle.queued}`}>
      {state === 'running' && <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-yellow-300" />}
      {state}
    </span>
  )
}
