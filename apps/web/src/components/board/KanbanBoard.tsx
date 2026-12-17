import { useEffect, useState } from 'react'
import {
  DndContext,
  PointerSensor,
  useSensor,
  useSensors,
  type DragEndEvent,
  type DragStartEvent,
} from '@dnd-kit/core'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Skeleton } from '@/components/ui/skeleton'
import { useAuth } from '@/lib/auth-context'
import {
  SDLC_STATES,
  isKnownStatus,
  isLegalTransition,
  stateLabel,
  type RunStatus,
} from '@/lib/sdlc'
import { listRuns, recordTransition } from '@/lib/tasks'
import { BoardColumn } from './BoardColumn'

export function KanbanBoard() {
  const { token } = useAuth()
  const queryClient = useQueryClient()
  const [activeRunId, setActiveRunId] = useState<string | null>(null)
  const [pendingTransition, setPendingTransition] = useState<{
    runId: string
    to: RunStatus
  } | null>(null)

  const { data, isLoading, error } = useQuery({
    queryKey: ['board'],
    queryFn: () => listRuns(token!),
    enabled: !!token,
  })

  const transition = useMutation({
    mutationFn: ({ runId, to }: { runId: string; to: RunStatus }) =>
      recordTransition(token!, runId, to),
    // The API answers 202 (TransitionAccepted): RunWorkflow applies the state
    // change asynchronously (ADR-027 point 1). The board marks the transition
    // pending and refetches the board query instead of moving the card itself.
    onSuccess: (accepted) => {
      setPendingTransition({ runId: accepted.run_id, to: accepted.to })
      queryClient.invalidateQueries({ queryKey: ['board'] })
    },
  })

  const runs = data ?? []
  const activeRun = runs.find((run) => run.id === activeRunId) ?? null

  // The pending marker clears once the refetched board shows the new status.
  // There is no polling here: SSE/push updates are #164 and out of scope.
  useEffect(() => {
    if (!pendingTransition) {
      return
    }
    const run = runs.find((item) => item.id === pendingTransition.runId)
    if (run?.status === pendingTransition.to) {
      setPendingTransition(null)
    }
  }, [runs, pendingTransition])

  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 4 } }),
  )

  function handleDragStart(event: DragStartEvent) {
    const run = runs.find((item) => item.id === String(event.active.id))
    if (!run || run.outcome !== 'running') {
      setActiveRunId(null)
      return
    }
    transition.reset()
    setPendingTransition(null)
    setActiveRunId(String(event.active.id))
  }

  function handleDragEnd(event: DragEndEvent) {
    setActiveRunId(null)
    const run = runs.find((item) => item.id === String(event.active.id))
    const target = event.over?.id
    if (
      !run ||
      run.outcome !== 'running' ||
      typeof target !== 'string' ||
      !isKnownStatus(target) ||
      run.status === target
    ) {
      return
    }
    // The shared seam guard (`withTransitionGuard`) re-reads the run status and
    // rejects undocumented pairs before the request; the API re-validates and
    // answers 409 when the status changed concurrently (ADR-028). The board
    // surfaces that rejection instead of moving the card.
    transition.mutate({ runId: run.id, to: target })
  }

  if (isLoading) {
    return (
      <div className="space-y-2" data-testid="board-loading">
        <Skeleton className="h-24 w-full" />
        <Skeleton className="h-24 w-full" />
      </div>
    )
  }

  if (error) {
    return (
      <p
        role="alert"
        className="rounded-md border border-destructive bg-destructive/10 p-4 text-sm text-destructive"
      >
        Failed to load the board: {error.message}
      </p>
    )
  }

  return (
    <div className="space-y-4">
      {pendingTransition && (
        <p
          role="status"
          data-testid="transition-pending"
          className="rounded-md border bg-muted p-4 text-sm text-muted-foreground"
        >
          Transition to {stateLabel(pendingTransition.to)} accepted - waiting for the workflow to
          apply it
        </p>
      )}
      {transition.error && (
        <p
          role="alert"
          className="rounded-md border border-destructive bg-destructive/10 p-4 text-sm text-destructive"
        >
          Transition rejected: {transition.error.message}
        </p>
      )}
      <DndContext
        sensors={sensors}
        onDragStart={handleDragStart}
        onDragEnd={handleDragEnd}
        onDragCancel={() => setActiveRunId(null)}
      >
        <div className="flex gap-3 overflow-x-auto pb-4">
          {SDLC_STATES.map((state) => (
            <BoardColumn
              key={state.id}
              state={state}
              runs={runs.filter((run) => run.status === state.id)}
              disabled={
                activeRun !== null &&
                activeRun.status !== state.id &&
                !isLegalTransition(activeRun.status, state.id)
              }
            />
          ))}
        </div>
      </DndContext>
    </div>
  )
}
