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

	// CreateStageRunActivityName creates or returns a pending stage run.
	CreateStageRunActivityName = "CreateStageRun"

	// UpdateStageRunStatusActivityName persists a guarded stage transition.
	UpdateStageRunStatusActivityName = "UpdateStageRunStatus"

	// UpdateTaskRunStatusActivityName persists a guarded task transition.
	UpdateTaskRunStatusActivityName = "UpdateTaskRunStatus"

	// PublishRunEventActivityName publishes a transition event to JetStream.
	PublishRunEventActivityName = "PublishRunEvent"
)
