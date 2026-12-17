import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { TaskCard } from '@/components/board/TaskCard'
import type { Run } from '@/lib/tasks'

const draggable = vi.hoisted(() => ({
  transform: null as { x: number; y: number } | null,
  isDragging: false,
  onPointerDown: vi.fn(),
}))

vi.mock('@dnd-kit/core', () => ({
  useDraggable: ({ disabled }: { id: string; disabled?: boolean }) => ({
    attributes: {
      role: 'button',
      tabIndex: 0,
      'aria-roledescription': 'draggable',
    },
    listeners: disabled ? undefined : { onPointerDown: draggable.onPointerDown },
    setNodeRef: () => undefined,
    transform: draggable.transform,
    isDragging: draggable.isDragging,
  }),
}))

const run: Run = {
  id: 'run-0001',
  workspace_id: 'ws-0001',
  name: 'SDLC kanban board',
  status: 'in_dev',
  outcome: 'running',
  created_at: '2026-11-20T09:00:00Z',
  updated_at: '2026-11-24T10:00:00Z',
}

beforeEach(() => {
  draggable.transform = null
  draggable.isDragging = false
  draggable.onPointerDown.mockClear()
})

describe('TaskCard', () => {
  it('renders the run name, the state badge and updated_at', () => {
    render(<TaskCard run={run} />)

    expect(screen.getByText('SDLC kanban board')).toBeInTheDocument()
    expect(screen.getByText('InDev')).toBeInTheDocument()

    const timestamp = screen.getByText('2026-11-24 10:00 UTC')
    expect(timestamp).toBeInTheDocument()
    expect(timestamp).toHaveAttribute('datetime', run.updated_at)
  })

  it('keeps the raw value when updated_at is not a valid date', () => {
    render(<TaskCard run={{ ...run, updated_at: 'not-a-date' }} />)

    expect(screen.getByText('not-a-date')).toBeInTheDocument()
  })

  it('offsets the card while it is being dragged', () => {
    draggable.transform = { x: 12, y: 40 }
    draggable.isDragging = true

    render(<TaskCard run={run} />)

    expect(screen.getByTestId('task-run-0001')).toHaveStyle('transform: translate3d(12px, 40px, 0)')

    draggable.transform = null
    draggable.isDragging = false
  })

  it('shows no outcome badge and keeps the grab cursor while the run is running', () => {
    render(<TaskCard run={run} />)

    expect(screen.queryByTestId('outcome-run-0001')).not.toBeInTheDocument()
    expect(screen.queryByText('Cancelled')).not.toBeInTheDocument()
    expect(screen.queryByText('Failed')).not.toBeInTheDocument()
    expect(screen.queryByText('Succeeded')).not.toBeInTheDocument()

    const card = screen.getByTestId('task-run-0001')
    expect(card).toHaveClass('cursor-grab')
    expect(card).not.toHaveClass('cursor-default')
  })

  it('wires pointer-down drag listeners on a running card', () => {
    render(<TaskCard run={run} />)

    const card = screen.getByTestId('task-run-0001')
    expect(card).toHaveAttribute('role', 'button')
    fireEvent.pointerDown(card)
    expect(draggable.onPointerDown).toHaveBeenCalledTimes(1)
  })

  it.each([
    ['cancelled', 'Cancelled'],
    ['failed', 'Failed'],
    ['succeeded', 'Succeeded'],
  ] as const)('shows the %s outcome badge and disables dragging', (outcome, label) => {
    render(<TaskCard run={{ ...run, outcome }} />)

    expect(screen.getByTestId('outcome-run-0001')).toHaveTextContent(label)

    const card = screen.getByTestId('task-run-0001')
    expect(card).toHaveClass('cursor-default')
    expect(card).not.toHaveClass('cursor-grab')
    // No active drag listeners: a pointer-down never reaches the drag handler.
    fireEvent.pointerDown(card)
    expect(draggable.onPointerDown).not.toHaveBeenCalled()
  })
})
