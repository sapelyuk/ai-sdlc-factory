// Run lifecycle activity names (issue #169, Stage 2).
//
// These constants are the single source of truth for Temporal activity names.
// The worker registration (cmd/main.go) and the workflow call sites (Stage 3)
// must use these exact values.
package workflow

const (
	// CreateRunActivityName creates or returns a run in status "idea".
	CreateRunActivityName = "CreateRun"

	// UpdateRunStatusActivityName persists an accepted SDLC transition and
	// writes the audit record and JetStream event.
	UpdateRunStatusActivityName = "UpdateRunStatus"

	// UpdateRunOutcomeActivityName records the terminal run outcome: cancelled
	// on a kill (ADR-028 §5, #137), succeeded/failed on normal completion
	// (ADR-027 point 3, #190).
	UpdateRunOutcomeActivityName = "UpdateRunOutcome"

	// CreateStageRunActivityName creates or returns a pending stage run.
	CreateStageRunActivityName = "CreateStageRun"

	// UpdateStageRunStatusActivityName persists a guarded stage transition.
	UpdateStageRunStatusActivityName = "UpdateStageRunStatus"

	// CreateTaskRunActivityName creates or returns a pending task run with
	// the deterministic ID computed by RunWorkflow.
	CreateTaskRunActivityName = "CreateTaskRun"

	// UpdateTaskRunStatusActivityName persists a guarded task transition.
	UpdateTaskRunStatusActivityName = "UpdateTaskRunStatus"

	// CleanupRunActivityName closes the open rows of a run at a terminal exit.
	CleanupRunActivityName = "CleanupRun"

	// PublishRunEventActivityName publishes a transition event to JetStream.
	PublishRunEventActivityName = "PublishRunEvent"

	// GetRunActivityName reads the current persisted state of a run.
	// Added in Stage 3 for the conflict re-read path (ADR-027 point 2).
	GetRunActivityName = "GetRun"

	// LoadSDLCContractActivityName loads the authoritative SDLC transition
	// table from the contract JSON file (issue #169, Stage 3).
	LoadSDLCContractActivityName = "LoadSDLCContract"
)
