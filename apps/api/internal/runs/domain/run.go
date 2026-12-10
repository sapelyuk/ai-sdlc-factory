// Package domain defines the read models of the runs/transitions REST API
// (ADR-028). The API never writes runs.status: RunWorkflow is the single writer
// (ADR-027 point 1), so these types are projections of the persisted rows plus
// the command payloads of the two write endpoints.
package domain

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	approvalsdomain "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/approvals/domain"
)

// ErrNotFound is returned when a run, stage run or task run does not exist in
// the caller's workspace.
var ErrNotFound = errors.New("run not found")

// RunOutcome is how a run ended (ADR-027 point 3). The four values mirror the
// runs_outcome_check constraint added by migration 0019.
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

// Run is the list projection of a run (OpenAPI schema Run). The pinned
// specs_snapshot is exposed on RunDetail, not on the list.
type Run struct {
	ID             uuid.UUID `json:"id"`
	WorkspaceID    uuid.UUID `json:"workspace_id"`
	Name           string    `json:"name"`
	Status         string    `json:"status"`
	Outcome        string    `json:"outcome"`
	ProcessVersion string    `json:"process_version"`
	TeamVersion    string    `json:"team_version"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// RunDetail is Run plus the pinned specs_snapshot and the currently pending
// human-approval gate (OpenAPI schema RunDetail, ADR-028 point 7).
type RunDetail struct {
	Run
	SpecsSnapshot json.RawMessage                  `json:"specs_snapshot"`
	PendingGate   *approvalsdomain.ApprovalRequest `json:"pending_gate"`
}

// StageRun is one row of stage_runs (OpenAPI schema StageRun).
type StageRun struct {
	ID          uuid.UUID  `json:"id"`
	RunID       uuid.UUID  `json:"run_id"`
	WorkspaceID uuid.UUID  `json:"workspace_id"`
	Name        string     `json:"name"`
	StageOrder  int        `json:"stage_order"`
	Status      string     `json:"status"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// TaskRun is one row of task_runs (OpenAPI schema TaskRun).
type TaskRun struct {
	ID          uuid.UUID  `json:"id"`
	StageRunID  uuid.UUID  `json:"stage_run_id"`
	WorkspaceID uuid.UUID  `json:"workspace_id"`
	Name        string     `json:"name"`
	AgentID     uuid.UUID  `json:"agent_id"`
	Status      string     `json:"status"`
	BranchName  string     `json:"branch_name"`
	PRURL       string     `json:"pr_url"`
	StepCount   int        `json:"step_count"`
	CostUSD     float64    `json:"cost_usd"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// CreateRunRequest is the body of POST /api/v1/runs (OpenAPI schema
// CreateRunRequest). idempotency_key is required: the run UUID is derived from
// it (ADR-028 point 3).
type CreateRunRequest struct {
	Name           string `json:"name"`
	Goal           string `json:"goal"`
	TeamName       string `json:"team_name"`
	ProcessName    string `json:"process_name"`
	IdempotencyKey string `json:"idempotency_key"`
}

// TransitionRequest is the body of POST /api/v1/runs/{id}/transitions
// (OpenAPI schema TransitionRequest).
type TransitionRequest struct {
	To     string `json:"to"`
	Reason string `json:"reason"`
	Actor  string `json:"actor"`
}

// TransitionAccepted is the 202 body of a legal transition (OpenAPI schema
// TransitionAccepted, ADR-028 point 8).
type TransitionAccepted struct {
	Status string    `json:"status"`
	RunID  uuid.UUID `json:"run_id"`
	To     string    `json:"to"`
}

// KillRunRequest is the optional body of POST /api/v1/runs/{id}/kill (OpenAPI
// killRun requestBody). Only reason is accepted: the actor is always the
// authenticated principal, so an "actor" field is rejected as an unknown
// property (ADR-028 §5).
type KillRunRequest struct {
	Reason string `json:"reason"`
}

// KillAccepted is the 202 body of a kill request (OpenAPI killRun 202 schema).
// "terminating" is the only status: the run row keeps outcome='running' until
// the workflow cancellation handler writes 'cancelled' (ADR-028 §5).
type KillAccepted struct {
	Status string    `json:"status"`
	RunID  uuid.UUID `json:"run_id"`
}
