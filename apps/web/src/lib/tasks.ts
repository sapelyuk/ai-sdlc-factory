import { useAuthStore } from '@/store/auth'
import { isLegalTransition, type RunStatus } from '@/lib/sdlc'

/** How the run ended (OpenAPI `RunOutcome`, ADR-027 point 3). */
export type RunOutcome = 'running' | 'succeeded' | 'failed' | 'cancelled'

/**
 * An SDLC run as returned by the runs API (OpenAPI `Run`). The board renders
 * one card per run; `status` is written only by `RunWorkflow` (ADR-027 point 1).
 */
export interface Run {
  id: string
  workspace_id: string
  name: string
  status: RunStatus
  outcome: RunOutcome
  process_version?: string
  team_version?: string
  created_at: string
  updated_at: string
}

/**
 * Body of the `202 Accepted` answer of `POST /api/v1/runs/{id}/transitions`
 * (OpenAPI `TransitionAccepted`): the signal reached the workflow, the status
 * changes asynchronously.
 */
export interface TransitionAccepted {
  status: 'accepted'
  run_id: string
  to: RunStatus
}

/**
 * Board data seam. Components depend only on this interface: the HTTP
 * implementation is the production default, the fixture implementation below
 * stays exported for tests (owner decision on #163 AC3: fixture kept as an
 * explicit option, not behind a runtime flag).
 *
 * Every client is wrapped with `withTransitionGuard` before use, so the
 * legal-transition guard applies to any implementation behind the seam (#168
 * AC1). The seam carries only the target status: the POST body is `{to}`, as
 * required by OpenAPI `TransitionRequest` (owner decision on #186).
 */
export interface BoardClient {
  listRuns(token: string): Promise<Run[]>
  recordTransition(
    token: string,
    runId: string,
    to: RunStatus,
  ): Promise<TransitionAccepted>
}

/**
 * Wraps any `BoardClient` with the shared legal-transition guard (#168 AC1).
 *
 * The guard runs once, before the transition is delegated to the inner client,
 * and keeps `lib/sdlc.ts` (`isLegalTransition`) as the single source of truth
 * for the documented transitions (SDLC_STATE_MACHINE.md section 3).
 *
 * The seam no longer carries the source status (#186: `TransitionRequest` is
 * `{to, actor?, reason?}`), so the wrapper reads the current run status through
 * the inner `listRuns`. This keeps the guard correct for every implementation
 * without hidden state. The API stays the authority: it re-validates the pair
 * and answers 409 when the status changed between the read and the transition
 * signal (ADR-028).
 */
export function withTransitionGuard(client: BoardClient): BoardClient {
  return {
    listRuns: (token) => client.listRuns(token),

    async recordTransition(
      token: string,
      runId: string,
      to: RunStatus,
    ): Promise<TransitionAccepted> {
      const runs = await client.listRuns(token)
      const run = runs.find((item) => item.id === runId)
      if (!run) {
        throw new Error(`Unknown run: ${runId}`)
      }
      if (!isLegalTransition(run.status, to)) {
        throw new Error(`Illegal transition: ${run.status} -> ${to}`)
      }
      // Terminal-outcome runs are rejected by the API with 409 "run already
      // completed, cannot transition" (#191). Mirror that at the seam so the
      // fixture behaves like the HTTP client.
      if (run.outcome !== 'running') {
        throw new Error('run already completed, cannot transition')
      }
      return client.recordTransition(token, runId, to)
    },
  }
}

export const FIXTURE_RUNS: readonly Run[] = [
  {
    id: 'run-0001',
    workspace_id: 'ws-0001',
    name: 'SDLC kanban board',
    status: 'in_dev',
    outcome: 'running',
    created_at: '2026-11-20T09:00:00Z',
    updated_at: '2026-11-24T10:00:00Z',
  },
  {
    id: 'run-0002',
    workspace_id: 'ws-0001',
    name: 'Run state machine on Temporal',
    status: 'code_review',
    outcome: 'running',
    created_at: '2026-11-20T09:00:00Z',
    updated_at: '2026-11-24T09:30:00Z',
  },
  {
    id: 'run-0003',
    workspace_id: 'ws-0001',
    name: 'Platform API contracts',
    status: 'qa',
    outcome: 'running',
    created_at: '2026-11-19T16:45:00Z',
    updated_at: '2026-11-23T16:45:00Z',
  },
  {
    id: 'run-0004',
    workspace_id: 'ws-0001',
    name: 'Sandbox network policy',
    status: 'release',
    outcome: 'running',
    created_at: '2026-11-18T12:15:00Z',
    updated_at: '2026-11-22T12:15:00Z',
  },
  {
    id: 'run-0005',
    workspace_id: 'ws-0001',
    name: 'Observability baseline',
    status: 'monitoring',
    outcome: 'running',
    created_at: '2026-11-17T08:00:00Z',
    updated_at: '2026-11-21T08:00:00Z',
  },
  {
    id: 'run-0006',
    workspace_id: 'ws-0001',
    name: 'Team registry v2',
    status: 'idea',
    outcome: 'running',
    created_at: '2026-11-16T18:20:00Z',
    updated_at: '2026-11-20T18:20:00Z',
  },
]

/**
 * In-memory fixture client, kept as an explicit option for unit tests (owner
 * decision on #163 AC3; there is no storybook in apps/web). It stands in for
 * the server: transition legality is enforced by `withTransitionGuard` at the
 * seam, not here (#168 AC1, #186).
 */
export function createFixtureBoardClient(seed: readonly Run[] = FIXTURE_RUNS): BoardClient {
  const runs: Run[] = seed.map((run) => ({ ...run }))

  return {
    async listRuns(): Promise<Run[]> {
      return runs.map((run) => ({ ...run }))
    },

    async recordTransition(
      _token: string,
      runId: string,
      to: RunStatus,
    ): Promise<TransitionAccepted> {
      const run = runs.find((item) => item.id === runId)
      if (!run) {
        throw new Error(`Unknown run: ${runId}`)
      }
      run.status = to
      run.updated_at = new Date().toISOString()
      return { status: 'accepted', run_id: runId, to }
    },
  }
}

/**
 * HTTP implementation of the same seam. It is wired as the production default
 * via `defaultClient` below (owner decision on #163 AC3: HTTP immediately,
 * fixture kept as an explicit option for tests).
 *
 * Paths are injected by the caller to keep endpoint configuration explicit.
 */
export interface HttpBoardClientOptions {
  /** Base URL of the platform API; defaults to VITE_API_URL or /api. */
  baseUrl?: string
  /** Path of the runs collection, taken from the #163 contract. */
  runsPath: string
  /** Builds the transition request path for a run, taken from the #163 contract. */
  transitionPath: (runId: string) => string
}

/**
 * Extract an error message from the API response body.
 *
 * The API reports failures as `{"error": "..."}` (see `apps/api writeError`).
 * When the body is empty or not JSON (e.g. HTTP 401 from a proxy), falls back
 * to the plain status code string.
 */
async function apiError(response: Response): Promise<Error> {
  let message = ''
  try {
    const body = (await response.json()) as { error?: unknown }
    if (typeof body.error === 'string' && body.error) {
      message = body.error
    }
  } catch {
    // empty or non-JSON body: fall back to the status line
  }
  if (response.status === 401) {
    useAuthStore.getState().clearAuth()
  }
  return new Error(message || `HTTP ${response.status}`)
}

export function createHttpBoardClient(options: HttpBoardClientOptions): BoardClient {
  const base = options.baseUrl ?? (import.meta.env.VITE_API_URL || '/api')

  return {
    async listRuns(token: string): Promise<Run[]> {
      const response = await fetch(`${base}${options.runsPath}`, {
        headers: { Authorization: `Bearer ${token}` },
      })

      if (!response.ok) {
        throw await apiError(response)
      }

      return response.json()
    },

    async recordTransition(
      token: string,
      runId: string,
      to: RunStatus,
    ): Promise<TransitionAccepted> {
      const response = await fetch(`${base}${options.transitionPath(runId)}`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          Authorization: `Bearer ${token}`,
        },
        body: JSON.stringify({ to }),
      })

      if (!response.ok) {
        throw await apiError(response)
      }

      return response.json()
    },
  }
}

// Production default — the board talks to the runs/transitions REST API
// (#183), with the shared transition guard applied at the seam (#168 AC1).
// `createFixtureBoardClient` stays exported for tests.
const defaultClient: BoardClient = withTransitionGuard(
  createHttpBoardClient({
    runsPath: '/v1/runs',
    transitionPath: (runId) => `/v1/runs/${runId}/transitions`,
  }),
)

export function listRuns(token: string): Promise<Run[]> {
  return defaultClient.listRuns(token)
}

export function recordTransition(
  token: string,
  runId: string,
  to: RunStatus,
): Promise<TransitionAccepted> {
  return defaultClient.recordTransition(token, runId, to)
}
