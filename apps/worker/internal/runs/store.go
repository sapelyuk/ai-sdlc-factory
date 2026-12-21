package runs

import (
	"context"

	"github.com/google/uuid"
)

// Store is the persistence surface of the run lifecycle.
type Store interface {
	RunStore
	StageRunStore
	TaskRunStore
	CleanupStore
}

// RunStore persists runs and is the only writer of runs.status.
type RunStore interface {
	// CreateRun inserts a run in status "idea" with outcome "running". A
	// repeated call with the same idempotency key returns the existing row
	// with Created == false.
	CreateRun(ctx context.Context, params CreateRunParams) (CreateRunResult, error)
	// GetRun returns one run of the workspace.
	GetRun(ctx context.Context, workspaceID, runID uuid.UUID) (Run, error)
	// UpdateRunStatus performs the guarded transition and reports a
	// *ConflictError when the row is not in From (ADR-027 point 2).
	UpdateRunStatus(ctx context.Context, params UpdateRunStatusParams) (UpdateRunStatusResult, error)
	// UpdateRunOutcome records how the run ended (ADR-027 point 3). It writes
	// only runs.outcome and never touches runs.status, so the last SDLC state
	// is preserved (ADR-027 point 1). A terminal outcome is immutable: a cancel
	// of an already-closed run is a no-op (ADR-028 §5).
	UpdateRunOutcome(ctx context.Context, params UpdateRunOutcomeParams) (UpdateRunOutcomeResult, error)
}

// StageRunStore persists stage runs.
type StageRunStore interface {
	// CreateStageRun inserts a pending stage run. A repeated call with the same
	// idempotency key returns the existing row with Created == false.
	CreateStageRun(ctx context.Context, params CreateStageRunParams) (CreateStageRunResult, error)
	// UpdateStageRunStatus performs the guarded stage transition.
	UpdateStageRunStatus(ctx context.Context, params UpdateStageRunStatusParams) (UpdateStageRunStatusResult, error)
}

// TaskRunStore persists task runs.
type TaskRunStore interface {
	// CreateTaskRun inserts a pending task run with the deterministic ID
	// computed by RunWorkflow. A repeated call with the same ID returns the
	// existing row with Created == false.
	CreateTaskRun(ctx context.Context, params CreateTaskRunParams) (CreateTaskRunResult, error)
	// UpdateTaskRunStatus performs the guarded task transition.
	UpdateTaskRunStatus(ctx context.Context, params UpdateTaskRunStatusParams) (UpdateTaskRunStatusResult, error)
}

// CleanupStore closes the open rows of a run at a terminal exit (#212 Part 6).
type CleanupStore interface {
	CleanupRun(ctx context.Context, params CleanupRunParams) (CleanupRunResult, error)
}

// CleanupRunParams are the terminal targets of the cleanup matrix.
type CleanupRunParams struct {
	WorkspaceID, RunID uuid.UUID
	StageStatus        StageStatus
	TaskStatus         TaskStatus
}

type CleanupRunResult struct{ StageRuns, TaskRuns int64 }

// CreateRunParams is the input of CreateRun.
type CreateRunParams struct {
	WorkspaceID uuid.UUID
	// IdempotencyKey is the external command identifier. It is mapped to the
	// run UUID (see RunID), so a retry is a no-op.
	IdempotencyKey string
	Name           string
	// SpecsSnapshot is the raw JSONB pinned at run start (ADR-027 point 6).
	// It is written by the first create only: a retried create hits
	// ON CONFLICT (id) DO NOTHING, so the original snapshot survives and the
	// column stays immutable for the life of the run. An empty value stores
	// NULL, which is what a run created before Stage 3 carries.
	SpecsSnapshot []byte
}

// CreateRunResult is the result of CreateRun.
type CreateRunResult struct {
	Run Run
	// Created is false when the row already existed for this idempotency key.
	Created bool
}

// UpdateRunStatusParams is the input of the guarded run transition.
type UpdateRunStatusParams struct {
	WorkspaceID uuid.UUID
	RunID       uuid.UUID
	From        RunStatus
	To          RunStatus
}

// UpdateRunStatusResult is the result of UpdateRunStatus.
type UpdateRunStatusResult struct {
	Run Run
	// Applied is false when the row was already in To: the same transition
	// was applied by an earlier (retried) activity invocation. In that case no
	// row changed, but the transition is not a conflict.
	Applied bool
}

// UpdateRunOutcomeParams is the input of UpdateRunOutcome. It carries no SDLC
// state: the outcome is recorded independently of runs.status (ADR-027 point 3).
type UpdateRunOutcomeParams struct {
	WorkspaceID uuid.UUID
	RunID       uuid.UUID
	// Outcome is the terminal value to record. The store validates it against
	// the runs_outcome_check values; the activity restricts it to the terminal
	// set {succeeded, failed, cancelled} (#137, #190).
	Outcome RunOutcome
}

// UpdateRunOutcomeResult is the result of UpdateRunOutcome.
type UpdateRunOutcomeResult struct {
	RunID uuid.UUID
	// Outcome is the value persisted after the call: the requested outcome when
	// it was applied, otherwise the terminal outcome already stored.
	Outcome RunOutcome
	// Applied is false when the run was already closed (a terminal outcome was
	// already stored) or already carried the requested outcome: the call is
	// idempotent and nothing changed.
	Applied bool
}

// CreateStageRunParams is the input of CreateStageRun.
type CreateStageRunParams struct {
	WorkspaceID uuid.UUID
	RunID       uuid.UUID
	// IdempotencyKey is unique per feedback cycle, for example
	// "<run_id>:research:2". See StageRun for the cycle-identification rule.
	IdempotencyKey string
	Name           string
	StageOrder     int
}

// CreateStageRunResult is the result of CreateStageRun.
type CreateStageRunResult struct {
	StageRun StageRun
	Created  bool
}

// UpdateStageRunStatusParams is the input of the guarded stage transition.
type UpdateStageRunStatusParams struct {
	WorkspaceID uuid.UUID
	StageRunID  uuid.UUID
	From        StageStatus
	To          StageStatus
}

// UpdateStageRunStatusResult is the result of UpdateStageRunStatus.
type UpdateStageRunStatusResult struct {
	StageRun StageRun
	Applied  bool
}

// CreateTaskRunParams is the input of CreateTaskRun. TaskRunID is the
// deterministic UUID computed by RunWorkflow (task and rework formulas), so a
// retried activity maps to the same row.
type CreateTaskRunParams struct {
	WorkspaceID uuid.UUID
	TaskRunID   uuid.UUID
	StageRunID  uuid.UUID
	Name        string
	// AgentID must reference an existing agents row (NOT NULL FK);
	// CreateTaskRun does not resolve it and fails on an unknown agent.
	AgentID uuid.UUID
}

// CreateTaskRunResult is the result of CreateTaskRun.
type CreateTaskRunResult struct {
	TaskRun TaskRun
	Created bool
}

// UpdateTaskRunStatusParams is the input of the guarded task transition.
type UpdateTaskRunStatusParams struct {
	WorkspaceID uuid.UUID
	TaskRunID   uuid.UUID
	From        TaskStatus
	To          TaskStatus
}

// UpdateTaskRunStatusResult is the result of UpdateTaskRunStatus.
type UpdateTaskRunStatusResult struct {
	TaskRun TaskRun
	Applied bool
}
