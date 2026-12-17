import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  FIXTURE_RUNS,
  createFixtureBoardClient,
  createHttpBoardClient,
  listRuns,
  recordTransition,
  withTransitionGuard,
  type BoardClient,
  type Run,
  type TransitionAccepted,
} from '@/lib/tasks'
import { useAuthStore } from '@/store/auth'
import type { RunStatus } from '@/lib/sdlc'

const IN_DEV_RUN: Run = {
  id: 'run-test',
  workspace_id: 'ws-test',
  name: 'Board fixture',
  status: 'in_dev',
  outcome: 'running',
  created_at: '2026-11-23T10:00:00Z',
  updated_at: '2026-11-24T10:00:00Z',
}

const HTTP_OPTS = {
  baseUrl: '/api',
  runsPath: '/v1/runs',
  transitionPath: (runId: string) => `/v1/runs/${runId}/transitions`,
}

describe('fixture board client', () => {
  it('lists the seeded runs', async () => {
    const client = createFixtureBoardClient()

    const runs = await client.listRuns('token')

    expect(runs).toEqual(FIXTURE_RUNS)
  })

  it('accepts a documented transition, applies it locally and returns TransitionAccepted', async () => {
    const client = withTransitionGuard(createFixtureBoardClient([IN_DEV_RUN]))

    const accepted = await client.recordTransition('token', IN_DEV_RUN.id, 'code_review')

    expect(accepted).toEqual({ status: 'accepted', run_id: IN_DEV_RUN.id, to: 'code_review' })

    const runs = await client.listRuns('token')
    expect(runs[0].status).toBe('code_review')
    expect(runs[0].updated_at).not.toBe(IN_DEV_RUN.updated_at)
  })

  it('accepts every transition in the machine-readable contract', async () => {
    const client = withTransitionGuard(
      createFixtureBoardClient([{ ...IN_DEV_RUN, status: 'idea' }]),
    )

    const chain: RunStatus[] = [
      'research',
      'requirements',
      'requirements_review',
      'design',
      'architecture',
      'architecture_review',
      'planning',
      'in_dev',
      'code_review',
      'qa',
      'build',
      'release',
      'deploy',
      'monitoring',
      'research',
    ]

    for (const to of chain) {
      const accepted = await client.recordTransition('token', IN_DEV_RUN.id, to)
      expect(accepted).toEqual({ status: 'accepted', run_id: IN_DEV_RUN.id, to })

      const runs = await client.listRuns('token')
      expect(runs[0].status).toBe(to)
    }
  })

  it('rejects an undocumented transition without moving the run', async () => {
    const client = withTransitionGuard(createFixtureBoardClient([IN_DEV_RUN]))

    await expect(client.recordTransition('token', IN_DEV_RUN.id, 'qa')).rejects.toThrow(
      'Illegal transition: in_dev -> qa',
    )

    const runs = await client.listRuns('token')
    expect(runs[0].status).toBe('in_dev')
  })

  it('rejects a transition for an unknown run', async () => {
    const client = withTransitionGuard(createFixtureBoardClient([IN_DEV_RUN]))

    await expect(client.recordTransition('token', 'missing', 'code_review')).rejects.toThrow(
      'Unknown run: missing',
    )
  })

  it('rejects a transition for a terminal-outcome run without moving it', async () => {
    const cancelledRun: Run = { ...IN_DEV_RUN, outcome: 'cancelled' }
    const client = withTransitionGuard(createFixtureBoardClient([cancelledRun]))

    await expect(client.recordTransition('token', cancelledRun.id, 'code_review')).rejects.toThrow(
      'run already completed, cannot transition',
    )

    const runs = await client.listRuns('token')
    expect(runs[0].status).toBe('in_dev')
  })

  it('applies any target status when used without the guard (server stand-in)', async () => {
    // The fixture stands in for the server: on its own it does not validate
    // transition legality, `withTransitionGuard` does (#168 AC1).
    const client = createFixtureBoardClient([IN_DEV_RUN])

    const accepted = await client.recordTransition('token', IN_DEV_RUN.id, 'monitoring')

    expect(accepted).toEqual({ status: 'accepted', run_id: IN_DEV_RUN.id, to: 'monitoring' })

    const runs = await client.listRuns('token')
    expect(runs[0].status).toBe('monitoring')
  })

  it('rejects an unknown run when used without the guard', async () => {
    const client = createFixtureBoardClient([IN_DEV_RUN])

    await expect(client.recordTransition('token', 'missing', 'code_review')).rejects.toThrow(
      'Unknown run: missing',
    )
  })
})

describe('shared transition guard (#168 AC1)', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('rejects an undocumented transition for any client and never delegates it', async () => {
    // A plain mock client (not the fixture, not the HTTP implementation): the
    // guard must hold for every BoardClient behind the seam.
    const inner: BoardClient = {
      listRuns: vi.fn().mockResolvedValue([IN_DEV_RUN]),
      recordTransition: vi.fn(),
    }
    const client = withTransitionGuard(inner)

    await expect(client.recordTransition('token', IN_DEV_RUN.id, 'qa')).rejects.toThrow(
      'Illegal transition: in_dev -> qa',
    )

    expect(inner.recordTransition).not.toHaveBeenCalled()
  })

  it('delegates a documented transition to the inner client exactly once', async () => {
    const accepted: TransitionAccepted = {
      status: 'accepted',
      run_id: IN_DEV_RUN.id,
      to: 'code_review',
    }
    const inner: BoardClient = {
      listRuns: vi.fn().mockResolvedValue([IN_DEV_RUN]),
      recordTransition: vi.fn().mockResolvedValue(accepted),
    }
    const client = withTransitionGuard(inner)

    await expect(
      client.recordTransition('token', IN_DEV_RUN.id, 'code_review'),
    ).resolves.toEqual(accepted)

    expect(inner.recordTransition).toHaveBeenCalledTimes(1)
    expect(inner.recordTransition).toHaveBeenCalledWith('token', IN_DEV_RUN.id, 'code_review')
  })

  it('rejects a transition for a run missing from the client listing', async () => {
    const inner: BoardClient = {
      listRuns: vi.fn().mockResolvedValue([IN_DEV_RUN]),
      recordTransition: vi.fn(),
    }
    const client = withTransitionGuard(inner)

    await expect(client.recordTransition('token', 'missing', 'code_review')).rejects.toThrow(
      'Unknown run: missing',
    )
    expect(inner.recordTransition).not.toHaveBeenCalled()
  })

  it.each(['cancelled', 'failed', 'succeeded'] as const)(
    'rejects a transition for a %s run and never delegates it',
    async (outcome) => {
      const terminalRun: Run = { ...IN_DEV_RUN, outcome }
      const inner: BoardClient = {
        listRuns: vi.fn().mockResolvedValue([terminalRun]),
        recordTransition: vi.fn(),
      }
      const client = withTransitionGuard(inner)

      await expect(
        client.recordTransition('token', terminalRun.id, 'code_review'),
      ).rejects.toThrow('run already completed, cannot transition')
      expect(inner.recordTransition).not.toHaveBeenCalled()
    },
  )

  it('does not issue the transition request for a rejected transition (guarded HTTP client)', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response(JSON.stringify([IN_DEV_RUN]), { status: 200 }))
    vi.stubGlobal('fetch', fetchMock)

    const client = withTransitionGuard(createHttpBoardClient(HTTP_OPTS))

    await expect(client.recordTransition('token-1', IN_DEV_RUN.id, 'qa')).rejects.toThrow(
      'Illegal transition: in_dev -> qa',
    )

    // Only the status read goes out; the POST is never issued.
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/runs', {
      headers: { Authorization: 'Bearer token-1' },
    })
  })

  it('does not issue the transition request for a terminal-outcome run (guarded HTTP client)', async () => {
    const terminalRun: Run = { ...IN_DEV_RUN, outcome: 'cancelled' }
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response(JSON.stringify([terminalRun]), { status: 200 }))
    vi.stubGlobal('fetch', fetchMock)

    const client = withTransitionGuard(createHttpBoardClient(HTTP_OPTS))

    await expect(
      client.recordTransition('token-1', terminalRun.id, 'code_review'),
    ).rejects.toThrow('run already completed, cannot transition')

    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/runs', {
      headers: { Authorization: 'Bearer token-1' },
    })
  })
})

describe('default client seam (HTTP, #163)', () => {
  beforeEach(() => {
    useAuthStore.getState().setAuth('expired-token', {
      id: '1',
      email: 'admin@example.com',
      role: 'admin',
    })
  })

  afterEach(() => {
    vi.unstubAllGlobals()
    useAuthStore.getState().clearAuth()
  })

  it('routes listRuns through the HTTP client to /api/v1/runs', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(
        new Response(JSON.stringify([IN_DEV_RUN]), { status: 200 }),
      )
    vi.stubGlobal('fetch', fetchMock)

    const runs = await listRuns('token-1')

    expect(runs).toEqual([IN_DEV_RUN])
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/runs', {
      headers: { Authorization: 'Bearer token-1' },
    })
  })

  it('routes recordTransition through the HTTP client to the transitions path', async () => {
    const accepted: TransitionAccepted = {
      status: 'accepted',
      run_id: IN_DEV_RUN.id,
      to: 'code_review',
    }
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response(JSON.stringify([IN_DEV_RUN]), { status: 200 }))
      .mockResolvedValueOnce(new Response(JSON.stringify(accepted), { status: 202 }))
    vi.stubGlobal('fetch', fetchMock)

    const result = await recordTransition('token-1', IN_DEV_RUN.id, 'code_review')

    expect(result).toEqual(accepted)
    // The seam guard reads the current status first; the POST then carries the
    // OpenAPI TransitionRequest body, which is {to}.
    expect(fetchMock).toHaveBeenNthCalledWith(1, '/api/v1/runs', {
      headers: { Authorization: 'Bearer token-1' },
    })
    expect(fetchMock).toHaveBeenNthCalledWith(2, '/api/v1/runs/run-test/transitions', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Authorization: 'Bearer token-1',
      },
      body: JSON.stringify({ to: 'code_review' }),
    })
  })
})

describe('HTTP board client', () => {
  beforeEach(() => {
    useAuthStore.getState().setAuth('expired-token', {
      id: '1',
      email: 'admin@example.com',
      role: 'admin',
    })
  })

  afterEach(() => {
    vi.unstubAllGlobals()
    useAuthStore.getState().clearAuth()
  })

  it('fetches runs with the bearer token', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(
        new Response(JSON.stringify([IN_DEV_RUN]), { status: 200 }),
      )
    vi.stubGlobal('fetch', fetchMock)

    const runs = await createHttpBoardClient(HTTP_OPTS).listRuns('token-1')

    expect(runs).toEqual([IN_DEV_RUN])
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/runs', {
      headers: { Authorization: 'Bearer token-1' },
    })
  })

  it('clears auth when listing runs responds with 401', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(null, { status: 401 })))

    await expect(createHttpBoardClient(HTTP_OPTS).listRuns('expired-token')).rejects.toThrow('HTTP 401')
    expect(useAuthStore.getState().token).toBeNull()
    expect(useAuthStore.getState().user).toBeNull()
  })

  it('propagates other list errors without clearing auth', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(null, { status: 500 })))

    await expect(createHttpBoardClient(HTTP_OPTS).listRuns('expired-token')).rejects.toThrow('HTTP 500')
    expect(useAuthStore.getState().token).toBe('expired-token')
  })

  it('falls back to the status code when the error body carries no message', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(new Response(JSON.stringify({ error: { code: 'x' } }), { status: 500 })),
    )

    await expect(createHttpBoardClient(HTTP_OPTS).listRuns('expired-token')).rejects.toThrow('HTTP 500')
  })

  it('defaults to the /api base URL', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify([]), { status: 200 }))
    vi.stubGlobal('fetch', fetchMock)

    await createHttpBoardClient({ ...HTTP_OPTS, baseUrl: undefined }).listRuns('token-1')

    expect(fetchMock).toHaveBeenCalledWith('/api/v1/runs', {
      headers: { Authorization: 'Bearer token-1' },
    })
  })

  it('posts a transition and returns the 202 TransitionAccepted body', async () => {
    const accepted: TransitionAccepted = {
      status: 'accepted',
      run_id: IN_DEV_RUN.id,
      to: 'code_review',
    }
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(JSON.stringify(accepted), { status: 202 }),
    )
    vi.stubGlobal('fetch', fetchMock)

    const result = await createHttpBoardClient(HTTP_OPTS).recordTransition(
      'token-1',
      IN_DEV_RUN.id,
      'code_review',
    )

    expect(result).toEqual(accepted)
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/runs/run-test/transitions', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Authorization: 'Bearer token-1',
      },
      body: JSON.stringify({ to: 'code_review' }),
    })
  })

  it('surfaces the API error message for a rejected legal transition (409)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ error: 'illegal transition from in_dev to qa' }), {
          status: 409,
        }),
      ),
    )

    await expect(
      createHttpBoardClient(HTTP_OPTS).recordTransition(
        'token-1',
        IN_DEV_RUN.id,
        'code_review',
      ),
    ).rejects.toThrow('illegal transition from in_dev to qa')
    expect(useAuthStore.getState().token).toBe('expired-token')
  })

  it('surfaces the API permission error (403)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ error: 'insufficient role: requires operator' }), {
          status: 403,
        }),
      ),
    )

    await expect(
      createHttpBoardClient(HTTP_OPTS).recordTransition(
        'token-1',
        IN_DEV_RUN.id,
        'code_review',
      ),
    ).rejects.toThrow('insufficient role: requires operator')
    expect(useAuthStore.getState().token).toBe('expired-token')
  })

  it('surfaces run not found (404) from a transition response', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ error: 'run not found' }), { status: 404 }),
      ),
    )

    await expect(
      createHttpBoardClient(HTTP_OPTS).recordTransition(
        'token-1',
        IN_DEV_RUN.id,
        'code_review',
      ),
    ).rejects.toThrow('run not found')
    expect(useAuthStore.getState().token).toBe('expired-token')
  })

  it('clears auth when a transition responds with 401', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(null, { status: 401 })))

    await expect(
      createHttpBoardClient(HTTP_OPTS).recordTransition(
        'expired-token',
        IN_DEV_RUN.id,
        'code_review',
      ),
    ).rejects.toThrow('HTTP 401')
    expect(useAuthStore.getState().token).toBeNull()
  })

  it('propagates other transition errors without clearing auth', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(null, { status: 422 })))

    await expect(
      createHttpBoardClient(HTTP_OPTS).recordTransition(
        'expired-token',
        IN_DEV_RUN.id,
        'code_review',
      ),
    ).rejects.toThrow('HTTP 422')
    expect(useAuthStore.getState().token).toBe('expired-token')
  })
})
