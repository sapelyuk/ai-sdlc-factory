package runs

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contractPath is the machine-readable SDLC table, four levels up from this
// package directory (apps/worker/internal/runs).
const contractPath = "../../../../packages/contracts/state-machine/sdlc_transitions.json"

type stateMachineContract struct {
	States []struct {
		ID string `json:"id"`
	} `json:"states"`
}

// TestRunStatusesMatchContract guards the Go status list against drifting from
// the machine-readable table that the workflow will validate transitions
// against (ADR-027 point 1).
func TestRunStatusesMatchContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Clean(contractPath))
	require.NoError(t, err, "read the SDLC contract")

	var contract stateMachineContract
	require.NoError(t, json.Unmarshal(raw, &contract))
	require.Len(t, contract.States, 15)

	contractStates := make([]RunStatus, 0, len(contract.States))
	for _, state := range contract.States {
		contractStates = append(contractStates, RunStatus(state.ID))
	}
	assert.Equal(t, contractStates, RunStatuses(),
		"RunStatuses must match packages/contracts/state-machine/sdlc_transitions.json")
}

func TestRunStatusValid(t *testing.T) {
	for _, status := range RunStatuses() {
		assert.True(t, status.Valid(), "status %q must be valid", status)
	}
	assert.False(t, RunStatus("done").Valid())
	assert.False(t, RunStatus("").Valid())
}

func TestRunOutcomeValid(t *testing.T) {
	for _, outcome := range []RunOutcome{OutcomeRunning, OutcomeSucceeded, OutcomeFailed, OutcomeCancelled} {
		assert.True(t, outcome.Valid(), "outcome %q must be valid", outcome)
	}
	assert.False(t, RunOutcome("done").Valid())
}

func TestStageStatusValidAndTerminal(t *testing.T) {
	for _, status := range []StageStatus{
		StageStatusPending, StageStatusRunning, StageStatusApproved,
		StageStatusRejected, StageStatusSkipped, StageStatusCancelled,
		StageStatusFailed,
	} {
		assert.True(t, status.Valid(), "stage status %q must be valid", status)
	}
	assert.False(t, StageStatus("done").Valid())
	assert.False(t, StageStatusPending.Terminal())
	assert.False(t, StageStatusRunning.Terminal())
	assert.True(t, StageStatusApproved.Terminal())
	assert.True(t, StageStatusRejected.Terminal())
	assert.True(t, StageStatusSkipped.Terminal())
	assert.True(t, StageStatusCancelled.Terminal())
	assert.True(t, StageStatusFailed.Terminal())
}

func TestTaskStatusValidAndTerminal(t *testing.T) {
	for _, status := range []TaskStatus{TaskStatusPending, TaskStatusRunning, TaskStatusCompleted, TaskStatusFailed, TaskStatusCancelled} {
		assert.True(t, status.Valid(), "task status %q must be valid", status)
	}
	assert.False(t, TaskStatus("approved").Valid())
	assert.False(t, TaskStatusPending.Terminal())
	assert.False(t, TaskStatusRunning.Terminal())
	assert.True(t, TaskStatusCompleted.Terminal())
	assert.True(t, TaskStatusFailed.Terminal())
	assert.True(t, TaskStatusCancelled.Terminal())
}

// TestRunIDIsDeterministic pins the idempotency contract: the same external
// command key maps to the same row UUID, so a retried CreateRun cannot insert
// a duplicate.
func TestRunIDIsDeterministic(t *testing.T) {
	workspaceID := uuid.New()
	first := RunID(workspaceID, "command-1")
	second := RunID(workspaceID, "command-1")
	assert.Equal(t, first, second)
	assert.NotEqual(t, first, RunID(workspaceID, "command-2"),
		"a different idempotency key must produce a different run")
	assert.NotEqual(t, first, RunID(uuid.New(), "command-1"),
		"the same key in another workspace must produce a different run")
}

func TestStageRunIDIsDeterministicAndCycleScoped(t *testing.T) {
	runID := uuid.New()
	cycle1 := StageRunID(runID, "research:1")
	assert.Equal(t, cycle1, StageRunID(runID, "research:1"))
	assert.NotEqual(t, cycle1, StageRunID(runID, "research:2"),
		"a new feedback cycle must create a new stage run")
	assert.NotEqual(t, cycle1, StageRunID(uuid.New(), "research:1"))
}

func TestConflictError(t *testing.T) {
	id := uuid.New()
	err := &ConflictError{Resource: "run", ID: id, From: "idea", To: "research", Current: "qa"}

	assert.True(t, errors.Is(err, ErrConflict), "errors.Is must match the sentinel")
	assert.Contains(t, err.Error(), "idea")
	assert.Contains(t, err.Error(), "research")
	assert.Contains(t, err.Error(), "qa")

	var target *ConflictError
	require.True(t, errors.As(err, &target))
	assert.Equal(t, id, target.ID)
}

func TestValidateCreateRun(t *testing.T) {
	valid := CreateRunParams{WorkspaceID: uuid.New(), IdempotencyKey: "cmd-1", Name: "run"}

	tests := []struct {
		name   string
		mutate func(*CreateRunParams)
	}{
		{name: "missing workspace", mutate: func(p *CreateRunParams) { p.WorkspaceID = uuid.Nil }},
		{name: "missing key", mutate: func(p *CreateRunParams) { p.IdempotencyKey = "  " }},
		{name: "long key", mutate: func(p *CreateRunParams) { p.IdempotencyKey = string(make([]byte, 257)) }},
		{name: "missing name", mutate: func(p *CreateRunParams) { p.Name = " " }},
		{name: "long name", mutate: func(p *CreateRunParams) {
			name := make([]rune, 257)
			for i := range name {
				name[i] = 'a'
			}
			p.Name = string(name)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			params := valid
			test.mutate(&params)
			assert.ErrorIs(t, validateCreateRun(params), ErrInvalidParams)
		})
	}
	assert.NoError(t, validateCreateRun(valid))
}

func TestValidateCreateStageRun(t *testing.T) {
	valid := CreateStageRunParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(),
		IdempotencyKey: "research:1", Name: "Research", StageOrder: 1,
	}

	tests := []struct {
		name   string
		mutate func(*CreateStageRunParams)
	}{
		{name: "missing workspace", mutate: func(p *CreateStageRunParams) { p.WorkspaceID = uuid.Nil }},
		{name: "missing run", mutate: func(p *CreateStageRunParams) { p.RunID = uuid.Nil }},
		{name: "missing key", mutate: func(p *CreateStageRunParams) { p.IdempotencyKey = "" }},
		{name: "long key", mutate: func(p *CreateStageRunParams) { p.IdempotencyKey = string(make([]byte, 257)) }},
		{name: "missing name", mutate: func(p *CreateStageRunParams) { p.Name = "" }},
		{name: "long name", mutate: func(p *CreateStageRunParams) {
			name := make([]rune, 129)
			for i := range name {
				name[i] = 'a'
			}
			p.Name = string(name)
		}},
		{name: "negative order", mutate: func(p *CreateStageRunParams) { p.StageOrder = -1 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			params := valid
			test.mutate(&params)
			assert.ErrorIs(t, validateCreateStageRun(params), ErrInvalidParams)
		})
	}
	assert.NoError(t, validateCreateStageRun(valid))
}
