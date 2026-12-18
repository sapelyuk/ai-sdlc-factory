// Package runs persists the SDLC run lifecycle: runs, stage_runs and
// task_runs (migration 0002, extended by 0019).
//
// It owns the single writer of runs.status (ADR-027 point 1): UpdateRunStatus
// is the only code path that executes UPDATE runs SET status = .... Every
// caller (workflow activity, API command handler in a later stage) goes
// through it, so an optimistic-locking conflict is detected instead of being
// silently overwritten.
//
// Idempotency without an extra column: a create receives an external
// idempotency key (the command identifier) and derives the row UUID from it
// with UUIDv5. The primary key is therefore the idempotency key, and a retried
// insert hits ON CONFLICT (id) DO NOTHING instead of creating a duplicate.
package runs

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// RunStatus is one of the 15 SDLC states of runs.status. The values mirror the
// CHECK constraint in migrations/postgres/0002_init_tasks_and_sdlc.up.sql and
// packages/contracts/state-machine/sdlc_transitions.json; the contract test in
// this package fails when the Go list and the JSON table drift.
type RunStatus string

// The 15 SDLC states, in contract order.
const (
	RunStatusIdea               RunStatus = "idea"
	RunStatusResearch           RunStatus = "research"
	RunStatusRequirements       RunStatus = "requirements"
	RunStatusRequirementsReview RunStatus = "requirements_review"
	RunStatusDesign             RunStatus = "design"
	RunStatusArchitecture       RunStatus = "architecture"
	RunStatusArchitectureReview RunStatus = "architecture_review"
	RunStatusPlanning           RunStatus = "planning"
	RunStatusInDev              RunStatus = "in_dev"
	RunStatusCodeReview         RunStatus = "code_review"
	RunStatusQA                 RunStatus = "qa"
	RunStatusBuild              RunStatus = "build"
	RunStatusRelease            RunStatus = "release"
	RunStatusDeploy             RunStatus = "deploy"
	RunStatusMonitoring         RunStatus = "monitoring"
)

// runStatusOrder is the contract order (SDLC_STATE_MACHINE.md section 2).
var runStatusOrder = []RunStatus{
	RunStatusIdea,
	RunStatusResearch,
	RunStatusRequirements,
	RunStatusRequirementsReview,
	RunStatusDesign,
	RunStatusArchitecture,
	RunStatusArchitectureReview,
	RunStatusPlanning,
	RunStatusInDev,
	RunStatusCodeReview,
	RunStatusQA,
	RunStatusBuild,
	RunStatusRelease,
	RunStatusDeploy,
	RunStatusMonitoring,
}

// RunStatuses returns the 15 SDLC states in contract order.
func RunStatuses() []RunStatus {
	out := make([]RunStatus, len(runStatusOrder))
	copy(out, runStatusOrder)
	return out
}

// Valid reports whether s is one of the 15 SDLC states.
func (s RunStatus) Valid() bool {
	for _, candidate := range runStatusOrder {
		if s == candidate {
			return true
		}
	}
	return false
}

// RunOutcome records how a run ended, independently of runs.status
// (ADR-027 point 3). The values mirror the runs_outcome_check constraint
// added by migration 0019.
type RunOutcome string

const (
	OutcomeRunning   RunOutcome = "running"
	OutcomeSucceeded RunOutcome = "succeeded"
	OutcomeFailed    RunOutcome = "failed"
	OutcomeCancelled RunOutcome = "cancelled"
)

// Valid reports whether o is one of the four outcomes.
func (o RunOutcome) Valid() bool {
	switch o {
	case OutcomeRunning, OutcomeSucceeded, OutcomeFailed, OutcomeCancelled:
		return true
	default:
		return false
	}
}

// StageStatus is one of the stage_runs.status values (migrations 0002 and
// 0020).
type StageStatus string

const (
	StageStatusPending   StageStatus = "pending"
	StageStatusRunning   StageStatus = "running"
	StageStatusApproved  StageStatus = "approved"
	StageStatusRejected  StageStatus = "rejected"
	StageStatusSkipped   StageStatus = "skipped"
	StageStatusCancelled StageStatus = "cancelled"
	StageStatusFailed    StageStatus = "failed"
)

// Valid reports whether s is one of the seven stage statuses.
func (s StageStatus) Valid() bool {
	switch s {
	case StageStatusPending, StageStatusRunning, StageStatusApproved,
		StageStatusRejected, StageStatusSkipped, StageStatusCancelled,
		StageStatusFailed:
		return true
	default:
		return false
	}
}

// Terminal reports whether the status closes the stage.
func (s StageStatus) Terminal() bool {
	switch s {
	case StageStatusApproved, StageStatusRejected, StageStatusSkipped,
		StageStatusCancelled, StageStatusFailed:
		return true
	default:
		return false
	}
}

// TaskStatus is one of the task_runs.status values (migration 0002).
type TaskStatus string

const (
	TaskStatusPending   TaskStatus = "pending"
	TaskStatusRunning   TaskStatus = "running"
	TaskStatusCompleted TaskStatus = "completed"
	TaskStatusFailed    TaskStatus = "failed"
	TaskStatusCancelled TaskStatus = "cancelled"
)

// Valid reports whether s is one of the five task statuses.
func (s TaskStatus) Valid() bool {
	switch s {
	case TaskStatusPending, TaskStatusRunning, TaskStatusCompleted, TaskStatusFailed, TaskStatusCancelled:
		return true
	default:
		return false
	}
}

// Terminal reports whether the status closes the task run.
func (s TaskStatus) Terminal() bool {
	return s == TaskStatusCompleted || s == TaskStatusFailed || s == TaskStatusCancelled
}

// Sentinel errors returned by the store. A conflict is also returned as
// *ConflictError so the caller can inspect the observed status.
var (
	// ErrNotFound means the row does not exist in the caller's workspace.
	ErrNotFound = errors.New("runs: not found")
	// ErrConflict means the guarded update matched no row and the row is not
	// in the target status: someone else moved it (ADR-027 point 2).
	ErrConflict = errors.New("runs: status conflict")
	// ErrInvalidParams means the request cannot be persisted at all; retrying
	// it unchanged cannot help.
	ErrInvalidParams = errors.New("runs: invalid params")
)

// ConflictError reports a guarded update that lost the optimistic lock.
type ConflictError struct {
	// Resource is "run", "stage_run" or "task_run".
	Resource string
	ID       uuid.UUID
	From     string
	To       string
	// Current is the status observed when the update matched no row.
	Current string
}

// Error implements error.
func (e *ConflictError) Error() string {
	return fmt.Sprintf("runs: %s %s status conflict: from %q to %q, current %q",
		e.Resource, e.ID, e.From, e.To, e.Current)
}

// Is makes errors.Is(err, ErrConflict) true for every conflict.
func (e *ConflictError) Is(target error) bool { return target == ErrConflict }

// Run is one row of the runs table.
type Run struct {
	ID             uuid.UUID
	WorkspaceID    uuid.UUID
	Name           string
	ProcessVersion string
	TeamVersion    string
	SLPVersion     string
	Status         RunStatus
	Outcome        RunOutcome
	CurrentStage   string
	// SpecsSnapshot is the raw JSONB pinned at run start (ADR-027 point 6).
	// It stays nil until Stage 3 writes it.
	SpecsSnapshot []byte
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// StageRun is one row of the stage_runs table.
//
// stage_runs is 1:1 with the 15 SDLC statuses, not with Process.stages[]
// (ADR-027 point 7). Because the Monitoring -> Research feedback loop restarts
// the cycle, (run_id, status) is deliberately not unique: one status may have
// several rows for the same run.
//
// There is no cycle column. A cycle is identified by creation order: the Nth
// row for (run_id, status) ordered by (created_at, id) belongs to cycle N. The
// workflow also supplies a per-cycle idempotency key to CreateStageRun, so a
// retried create maps to the same row. started_at is set when the row enters
// "running" and completed_at when it reaches a terminal status, but created_at
// is the stable ordering key because started_at is NULL for pending rows.
type StageRun struct {
	ID          uuid.UUID
	RunID       uuid.UUID
	WorkspaceID uuid.UUID
	Name        string
	StageOrder  int
	Status      StageStatus
	StartedAt   *time.Time
	CompletedAt *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// TaskRun is one row of the task_runs table.
type TaskRun struct {
	ID          uuid.UUID
	StageRunID  uuid.UUID
	WorkspaceID uuid.UUID
	Name        string
	AgentID     uuid.UUID
	Status      TaskStatus
	BranchName  string
	PRURL       string
	StepCount   int
	CostUSD     float64
	StartedAt   *time.Time
	CompletedAt *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// RunID derives the deterministic run UUID from the workspace and the external
// idempotency key. The same key always produces the same run ID, so a retried
// CreateRun cannot create a second row (the primary key enforces it).
//
// This is the single source of truth for the run UUID formula: RunWorkflow
// (apps/worker/internal/workflow) calls it directly instead of duplicating the
// derivation (issue #163 R0). apps/api cannot import this worker package, so
// the run-start path in #163 (Phase 2) replicates the formula once and a CI
// parity test pins it against golden vectors (see #163).
func RunID(workspaceID uuid.UUID, idempotencyKey string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID,
		[]byte("ai-sdlc-factory/run\x00"+workspaceID.String()+"\x00"+idempotencyKey))
}

// StageRunID derives the deterministic stage run UUID from the run and the
// per-cycle idempotency key. A feedback cycle passes a new key, so the same
// (run_id, status) can legitimately have several rows.
func StageRunID(runID uuid.UUID, idempotencyKey string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID,
		[]byte("ai-sdlc-factory/stage-run\x00"+runID.String()+"\x00"+idempotencyKey))
}
