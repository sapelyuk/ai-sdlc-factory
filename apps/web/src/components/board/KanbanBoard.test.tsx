import type { ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { DragEndEvent, DragStartEvent } from '@dnd-kit/core'
import { KanbanBoard } from '@/components/board/KanbanBoard'
import { AuthContext } from '@/lib/auth-context'
import {
  FIXTURE_RUNS,
  createFixtureBoardClient,
  listRuns,
  recordTransition,
  withTransitionGuard,
  type Run,
} from '@/lib/tasks'

const harness = vi.hoisted(() => ({
  onDragStart: undefined as ((event: DragStartEvent) => void) | undefined,
  onDragEnd: undefined as ((event: DragEndEvent) => void) | undefined,
  onDragCancel: undefined as (() => void) | undefined,
  overId: null as string | null,
}))

vi.mock('@dnd-kit/core', () => ({
  DndContext: (props: {
    children?: ReactNode
    onDragStart?: (event: DragStartEvent) => void
    onDragEnd?: (event: DragEndEvent) => void
    onDragCancel?: () => void
  }) => {
    harness.onDragStart = props.onDragStart
    harness.onDragEnd = props.onDragEnd
    harness.onDragCancel = props.onDragCancel
    return <div data-testid="dnd-context">{props.children}</div>
  },
  useDraggable: () => ({
    attributes: {},
    listeners: {},
    setNodeRef: () => undefined,
    transform: null,
    isDragging: false,
  }),
  useDroppable: ({ id }: { id: string }) => ({
    setNodeRef: () => undefined,
    isOver: harness.overId === id,
  }),
  PointerSensor: class PointerSensor {},
  useSensor: () => ({}),
  useSensors: (...sensors: unknown[]) => sensors,
}))

vi.mock('@/lib/tasks', async (importOriginal) => {
  const original = await importOriginal<typeof import('@/lib/tasks')>()
  return {
    ...original,
    listRuns: vi.fn(),
    recordTransition: vi.fn(),
  }
})

function renderBoard() {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })

  return render(
    <QueryClientProvider client={queryClient}>
      <AuthContext.Provider
        value={{
          token: 'test-token',
          user: { id: '1', email: 'admin@example.com', role: 'admin' },
          login: vi.fn(),
          logout: vi.fn(),
        }}
      >
        <KanbanBoard />
      </AuthContext.Provider>
    </QueryClientProvider>,
  )
}

function dragStart(id: string) {
  act(() => {
    harness.onDragStart?.({ active: { id } } as unknown as DragStartEvent)
  })
}

function drop(id: string, over: string | null) {
  act(() => {
    harness.onDragEnd?.({
      active: { id },
      over: over === null ? null : { id: over },
    } as unknown as DragEndEvent)
  })
}

beforeEach(() => {
  harness.onDragStart = undefined
  harness.onDragEnd = undefined
  harness.onDragCancel = undefined
  harness.overId = null
  // The production default is HTTP; the board tests run on the explicit
  // fixture client (owner decision on #163 AC3).
  const fixture = withTransitionGuard(createFixtureBoardClient())
  vi.mocked(listRuns).mockImplementation((token) => fixture.listRuns(token))
  vi.mocked(recordTransition).mockImplementation((token, runId, to) =>
    fixture.recordTransition(token, runId, to),
  )
})

afterEach(() => {
  vi.clearAllMocks()
})

describe('KanbanBoard', () => {
  it('places a run in the column matching its status (AC1)', async () => {
    renderBoard()

    const inDevColumn = await screen.findByTestId('column-in_dev')
    expect(within(inDevColumn).getByText('SDLC kanban board')).toBeInTheDocument()

    const codeReviewColumn = screen.getByTestId('column-code_review')
    expect(within(codeReviewColumn).getByText('Run state machine on Temporal')).toBeInTheDocument()
    expect(within(codeReviewColumn).queryByText('SDLC kanban board')).not.toBeInTheDocument()
  })

  it('renders all 15 columns with counts and an empty state', async () => {
    vi.mocked(listRuns).mockResolvedValue([{ ...FIXTURE_RUNS[0] }])
    renderBoard()

    await screen.findByTestId('column-idea')

    expect(screen.getAllByTestId(/^column-/)).toHaveLength(15)
    expect(screen.getByTestId('count-in_dev')).toHaveTextContent('1')
    expect(screen.getByTestId('count-idea')).toHaveTextContent('0')
    expect(within(screen.getByTestId('column-idea')).getByText('No runs')).toBeInTheDocument()
  })

  it('shows a skeleton while the board is loading', async () => {
    vi.mocked(listRuns).mockImplementation(() => new Promise(() => undefined))
    renderBoard()

    expect(await screen.findByTestId('board-loading')).toBeInTheDocument()
  })

  it('shows an error banner when the board fails to load', async () => {
    vi.mocked(listRuns).mockRejectedValue(new Error('HTTP 500'))
    renderBoard()

    expect(await screen.findByText('Failed to load the board: HTTP 500')).toBeInTheDocument()
  })

  it('shows a permission error when the API denies access to runs', async () => {
    vi.mocked(listRuns).mockRejectedValue(
      new Error('insufficient role: requires viewer'),
    )
    renderBoard()

    expect(
      await screen.findByText('Failed to load the board: insufficient role: requires viewer'),
    ).toBeInTheDocument()
  })

  it('marks an accepted transition pending and moves the card on refetch (AC2)', async () => {
    const inDevRun = { ...FIXTURE_RUNS[0] }
    const movedRun: Run = {
      ...inDevRun,
      status: 'code_review',
      updated_at: '2026-11-25T00:00:00Z',
    }
    // The first read shows the run in in_dev; the refetch triggered after the
    // 202 answer is held open so the pending marker is observable, then it
    // returns the run as RunWorkflow applied the transition.
    let resolveRefetch!: (runs: Run[]) => void
    const refetch = new Promise<Run[]>((resolve) => {
      resolveRefetch = resolve
    })
    let boardReads = 0
    vi.mocked(listRuns).mockImplementation(() => {
      boardReads += 1
      return boardReads === 1 ? Promise.resolve([inDevRun]) : refetch
    })
    vi.mocked(recordTransition).mockResolvedValue({
      status: 'accepted',
      run_id: inDevRun.id,
      to: 'code_review',
    })
    renderBoard()

    await screen.findByTestId('column-in_dev')
    dragStart(inDevRun.id)
    drop(inDevRun.id, 'code_review')

    await waitFor(() =>
      expect(recordTransition).toHaveBeenCalledWith(
        'test-token',
        inDevRun.id,
        'code_review',
      ),
    )

    // 202 semantics: the card is not moved client-side; the board marks the
    // transition pending and refetches the board query.
    expect(await screen.findByTestId('transition-pending')).toHaveTextContent(
      'Transition to CodeReview accepted',
    )
    expect(
      within(screen.getByTestId('column-in_dev')).getByText(inDevRun.name),
    ).toBeInTheDocument()

    resolveRefetch([movedRun])

    await waitFor(() =>
      expect(
        within(screen.getByTestId('column-code_review')).getByText(inDevRun.name),
      ).toBeInTheDocument(),
    )
    expect(
      within(screen.getByTestId('column-in_dev')).queryByText(inDevRun.name),
    ).not.toBeInTheDocument()
    // The pending marker clears once the refetched board shows the new status.
    await waitFor(() =>
      expect(screen.queryByTestId('transition-pending')).not.toBeInTheDocument(),
    )
    expect(screen.queryByText(/Transition rejected/)).not.toBeInTheDocument()
  })

  it('disables columns that are not a legal drop target for the dragged run', async () => {
    vi.mocked(listRuns).mockResolvedValue([{ ...FIXTURE_RUNS[0] }])
    renderBoard()

    await screen.findByTestId('column-in_dev')
    expect(screen.getByTestId('column-qa')).toHaveAttribute('aria-disabled', 'false')

    dragStart(FIXTURE_RUNS[0].id)

    expect(screen.getByTestId('column-code_review')).toHaveAttribute('aria-disabled', 'false')
    expect(screen.getByTestId('column-in_dev')).toHaveAttribute('aria-disabled', 'false')
    expect(screen.getByTestId('column-qa')).toHaveAttribute('aria-disabled', 'true')
    expect(screen.getByTestId('column-idea')).toHaveAttribute('aria-disabled', 'true')
  })

  it('enables the newly documented idea -> research transition', async () => {
    renderBoard()

    await screen.findByTestId('column-idea')
    dragStart('run-0006')

    expect(screen.getByTestId('column-research')).toHaveAttribute('aria-disabled', 'false')
    expect(screen.getByTestId('column-requirements')).toHaveAttribute('aria-disabled', 'true')
  })

  it('enables the deploy -> monitoring transition from the contract', async () => {
    const deployRun: Run = {
      ...FIXTURE_RUNS[0],
      id: 'run-deploy',
      status: 'deploy',
    }
    vi.mocked(listRuns).mockResolvedValue([deployRun])
    renderBoard()

    await screen.findByTestId('column-deploy')
    dragStart(deployRun.id)

    expect(screen.getByTestId('column-monitoring')).toHaveAttribute('aria-disabled', 'false')
    expect(screen.getByTestId('column-release')).toHaveAttribute('aria-disabled', 'true')
  })

  it('rejects an undocumented drop and keeps the card in place', async () => {
    // Uses the guarded fixture client from beforeEach: run-0001 is in_dev and
    // in_dev -> qa is not one of the 15 documented transitions, so the seam
    // guard rejects it before any transition request goes out.
    renderBoard()

    const inDevColumn = await screen.findByTestId('column-in_dev')
    expect(within(inDevColumn).getByText('SDLC kanban board')).toBeInTheDocument()

    dragStart(FIXTURE_RUNS[0].id)
    drop(FIXTURE_RUNS[0].id, 'qa')

    expect(await screen.findByText(/Transition rejected/)).toBeInTheDocument()
    expect(within(inDevColumn).getByText('SDLC kanban board')).toBeInTheDocument()
    expect(
      within(screen.getByTestId('column-qa')).queryByText('SDLC kanban board'),
    ).not.toBeInTheDocument()
  })

  it('shows the API permission error when a transition is forbidden', async () => {
    vi.mocked(recordTransition).mockRejectedValue(
      new Error('insufficient role: requires operator'),
    )
    renderBoard()

    await screen.findByTestId('column-in_dev')
    dragStart(FIXTURE_RUNS[0].id)
    drop(FIXTURE_RUNS[0].id, 'code_review')

    expect(
      await screen.findByText('Transition rejected: insufficient role: requires operator'),
    ).toBeInTheDocument()
  })

  it('highlights the hovered column and re-enables columns when the drag is cancelled', async () => {
    vi.mocked(listRuns).mockResolvedValue([{ ...FIXTURE_RUNS[0] }])
    harness.overId = 'code_review'
    renderBoard()

    await screen.findByTestId('column-in_dev')

    dragStart(FIXTURE_RUNS[0].id)
    expect(screen.getByTestId('column-code_review')).toHaveClass('ring-2')
    expect(screen.getByTestId('column-qa')).toHaveAttribute('aria-disabled', 'true')

    act(() => {
      harness.onDragCancel?.()
    })

    expect(screen.getByTestId('column-qa')).toHaveAttribute('aria-disabled', 'false')
    expect(recordTransition).not.toHaveBeenCalled()
  })

  it.each(['cancelled', 'failed', 'succeeded'] as const)(
    'does not let a %s run start a drag or transition and keeps it in its status column',
    async (outcome) => {
      const terminalRun: Run = { ...FIXTURE_RUNS[0], outcome }
      vi.mocked(listRuns).mockResolvedValue([terminalRun])
      renderBoard()

      const inDevColumn = await screen.findByTestId('column-in_dev')
      expect(within(inDevColumn).getByText(terminalRun.name)).toBeInTheDocument()

      dragStart(terminalRun.id)
      // The terminal card never becomes an active drag: every column stays
      // enabled, including qa and idea which a running in_dev drag would disable.
      const columns = screen.getAllByTestId(/^column-/)
      expect(columns).toHaveLength(15)
      for (const column of columns) {
        expect(column).toHaveAttribute('aria-disabled', 'false')
      }

      drop(terminalRun.id, 'code_review')

      expect(recordTransition).not.toHaveBeenCalled()
      expect(within(inDevColumn).getByText(terminalRun.name)).toBeInTheDocument()
      expect(
        within(screen.getByTestId('column-code_review')).queryByText(terminalRun.name),
      ).not.toBeInTheDocument()
    },
  )

  it('ignores drops outside a column, on the source column or for unknown runs', async () => {
    vi.mocked(listRuns).mockResolvedValue([{ ...FIXTURE_RUNS[0] }])
    renderBoard()

    await screen.findByTestId('column-in_dev')

    dragStart(FIXTURE_RUNS[0].id)
    drop(FIXTURE_RUNS[0].id, null)
    drop(FIXTURE_RUNS[0].id, 'in_dev')
    drop(FIXTURE_RUNS[0].id, 'unknown-status')
    drop('unknown-run', 'code_review')

    expect(recordTransition).not.toHaveBeenCalled()
  })
})
