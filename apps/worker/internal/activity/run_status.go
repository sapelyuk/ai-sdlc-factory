package activity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"

	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runevents"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// Run lifecycle activities (issue #169, Stage 2; ADR-027).
//
// These activities are the only bridge between the deterministic workflow
// (Stage 3) and the run persistence layer. Validation failures, a missing row
// and an optimistic-locking conflict are non-retryable: no retry can change
// them, and the workflow re-reads the run and re-evaluates the transition
// (ADR-027 point 2). Database, audit and broker errors stay retryable; the
// audit append and the JetStream publish are idempotent on the transition key
// <run_id>:<sequence>, so a retry converges instead of duplicating.

// ── CreateRun ─────────────────────────────────────────────────────

// CreateRunInput starts a run. IdempotencyKey is the external command
// identifier: a retried activity maps to the same run row.
// SpecsSnapshot pins the resolved contract/spec versions for the whole run
// lifetime (ADR-027 point 6, issue #169 Stage 3). When nil, the column stays NULL.
type CreateRunInput struct {
	WorkspaceID    uuid.UUID       `json:"workspace_id"`
	IdempotencyKey string          `json:"idempotency_key"`
	Name           string          `json:"name"`
	SpecsSnapshot  json.RawMessage `json:"specs_snapshot,omitempty"`
}

// CreateRunOutput reports the persisted run.
type CreateRunOutput struct {
	RunID   string `json:"run_id"`
	Status  string `json:"status"`
	Outcome string `json:"outcome"`
	// Created is false when the idempotency key already had a run.
	Created bool `json:"created"`
	// SpecsPinned is true when a specs_snapshot was stored with the run
	// (issue #169, Stage 3).
	SpecsPinned bool `json:"specs_pinned,omitempty"`
}

// CreateRunActivity inserts a run in status "idea" with outcome "running".
type CreateRunActivity struct {
	store runs.RunStore
}

// NewCreateRunActivity creates the activity.
func NewCreateRunActivity(store runs.RunStore) *CreateRunActivity {
	return &CreateRunActivity{store: store}
}

// Execute creates or returns the run for the idempotency key.
func (a *CreateRunActivity) Execute(ctx context.Context, input CreateRunInput) (CreateRunOutput, error) {
	if input.WorkspaceID == uuid.Nil {
		return CreateRunOutput{}, invalidInput("workspace_id is required", nil)
	}
	if strings.TrimSpace(input.IdempotencyKey) == "" {
		return CreateRunOutput{}, invalidInput("idempotency_key is required", nil)
	}
	if strings.TrimSpace(input.Name) == "" {
		return CreateRunOutput{}, invalidInput("name is required", nil)
	}

	result, err := a.store.CreateRun(ctx, runs.CreateRunParams{
		WorkspaceID:    input.WorkspaceID,
		IdempotencyKey: input.IdempotencyKey,
		Name:           input.Name,
		SpecsSnapshot:  input.SpecsSnapshot,
	})
	if err != nil {
		return CreateRunOutput{}, mapRunStoreError(err)
	}
	return CreateRunOutput{
		RunID:       result.Run.ID.String(),
		Status:      string(result.Run.Status),
		Outcome:     string(result.Run.Outcome),
		Created:     result.Created,
		SpecsPinned: len(input.SpecsSnapshot) > 0,
	}, nil
}

// ── GetRun ────────────────────────────────────────────────────────

// GetRunInput reads one run by ID.
type GetRunInput struct {
	WorkspaceID uuid.UUID `json:"workspace_id"`
	RunID       uuid.UUID `json:"run_id"`
}

// GetRunOutput returns the persisted run state (issue #169, Stage 3).
type GetRunOutput struct {
	RunID         string          `json:"run_id"`
	Status        string          `json:"status"`
	Outcome       string          `json:"outcome"`
	SpecsSnapshot json.RawMessage `json:"specs_snapshot,omitempty"`
}

// GetRunActivity reads the current state of a run.
type GetRunActivity struct {
	store runs.RunStore
}

// NewGetRunActivity creates the activity.
func NewGetRunActivity(store runs.RunStore) *GetRunActivity {
	return &GetRunActivity{store: store}
}

// Execute returns the current persisted state of the run.
func (a *GetRunActivity) Execute(ctx context.Context, input GetRunInput) (GetRunOutput, error) {
	if input.WorkspaceID == uuid.Nil || input.RunID == uuid.Nil {
		return GetRunOutput{}, invalidInput("workspace_id and run_id are required", nil)
	}
	run, err := a.store.GetRun(ctx, input.WorkspaceID, input.RunID)
	if err != nil {
		return GetRunOutput{}, mapRunStoreError(err)
	}
	return GetRunOutput{
		RunID:         run.ID.String(),
		Status:        string(run.Status),
		Outcome:       string(run.Outcome),
		SpecsSnapshot: run.SpecsSnapshot,
	}, nil
}

// ── UpdateRunStatus ───────────────────────────────────────────────

// UpdateRunStatusInput performs one accepted SDLC transition. Sequence is the
// one-based ordinal of the transition in the run lifecycle and is owned by
// the workflow (Stage 3): the workflow seeds it at 0 and increments before
// each record, so the first transition carries 1. It is the idempotency key
// of the audit record and of the published event.
type UpdateRunStatusInput struct {
	WorkspaceID uuid.UUID  `json:"workspace_id"`
	RunID       uuid.UUID  `json:"run_id"`
	StageRunID  *uuid.UUID `json:"stage_run_id,omitempty"`
	From        string     `json:"from"`
	To          string     `json:"to"`
	Actor       string     `json:"actor"`
	// Gate is persisted as provided: the activity does not validate transition
	// legality or gate identity. RunWorkflow (Stage 3) validates the transition
	// against packages/contracts/state-machine/sdlc_transitions.json and
	// evaluates gates before calling this activity (ADR-027 point 1). Empty
	// string means the documented transition has no gate.
	Gate     string `json:"gate,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Sequence int64  `json:"sequence"`
}

// UpdateRunStatusOutput reports the persisted transition.
type UpdateRunStatusOutput struct {
	RunID  string `json:"run_id"`
	Status string `json:"status"`
	// Applied is false when the transition had already been applied by an
	// earlier invocation (idempotent retry).
	Applied        bool   `json:"applied"`
	EventSequence  uint64 `json:"event_sequence"`
	EventDuplicate bool   `json:"event_duplicate"`
}

// UpdateRunStatusActivity is the only writer of runs.status (ADR-027 point 1).
// An accepted transition also writes the run_status_changed audit record and
// publishes RUN_EVENT_TYPE_STAGE_TRANSITION.
type UpdateRunStatusActivity struct {
	store     runs.RunStore
	auditor   sdkaudit.Auditor
	publisher runevents.Publisher
}

// NewUpdateRunStatusActivity creates the activity. Nil dependencies are
// replaced by no-op implementations so a worker without an audit database or
// broker still starts.
func NewUpdateRunStatusActivity(store runs.RunStore, auditor sdkaudit.Auditor, publisher runevents.Publisher) *UpdateRunStatusActivity {
	if auditor == nil {
		auditor = sdkaudit.Nop()
	}
	if publisher == nil {
		publisher = runevents.NopPublisher{}
	}
	return &UpdateRunStatusActivity{store: store, auditor: auditor, publisher: publisher}
}

// Execute applies the guarded transition, then the audit record, then the
// event. A conflict is returned as a non-retryable StatusConflict error; the
// workflow decides whether to re-read and re-evaluate (ADR-027 point 2).
func (a *UpdateRunStatusActivity) Execute(ctx context.Context, input UpdateRunStatusInput) (UpdateRunStatusOutput, error) {
	if err := validateUpdateRunStatusInput(input); err != nil {
		return UpdateRunStatusOutput{}, err
	}

	result, err := a.store.UpdateRunStatus(ctx, runs.UpdateRunStatusParams{
		WorkspaceID: input.WorkspaceID,
		RunID:       input.RunID,
		From:        runs.RunStatus(input.From),
		To:          runs.RunStatus(input.To),
	})
	if err != nil {
		return UpdateRunStatusOutput{}, mapRunStoreError(err)
	}

	payload := transitionPayload(input)
	key := runevents.TransitionIDKey(input.RunID.String(), input.Sequence)

	if err := a.auditor.Log(ctx, sdkaudit.Event{
		WorkspaceID:    input.WorkspaceID,
		ActorID:        input.Actor,
		Action:         sdkaudit.ActionRunStatusChanged,
		IdempotencyKey: key,
		ResourceID:     input.RunID.String(),
		Details:        transitionDetails(payload),
	}); err != nil {
		return UpdateRunStatusOutput{}, fmt.Errorf("update run status: audit: %w", err)
	}

	published, err := publishTransition(ctx, a.publisher, payload, input.Sequence)
	if err != nil {
		return UpdateRunStatusOutput{}, fmt.Errorf("update run status: publish event: %w", err)
	}

	return UpdateRunStatusOutput{
		RunID:          result.Run.ID.String(),
		Status:         string(result.Run.Status),
		Applied:        result.Applied,
		EventSequence:  published.Sequence,
		EventDuplicate: published.Duplicate,
	}, nil
}

// ── UpdateRunOutcome ──────────────────────────────────────────────

// UpdateRunOutcomeInput records how a run ended (ADR-027 point 3, ADR-028 §5).
// The terminal outcomes are "succeeded" (RunWorkflow completed normally),
// "failed" (RunWorkflow returned an error or panicked, issue #198) and
// "cancelled" (kill switch).
// "running" is not a terminal outcome and is rejected.
type UpdateRunOutcomeInput struct {
	WorkspaceID uuid.UUID `json:"workspace_id"`
	RunID       uuid.UUID `json:"run_id"`
	Outcome     string    `json:"outcome"`
}

// UpdateRunOutcomeOutput reports the persisted outcome.
type UpdateRunOutcomeOutput struct {
	RunID   string `json:"run_id"`
	Outcome string `json:"outcome"`
	// Applied is false when the run was already closed or already carried the
	// requested outcome: the call is idempotent (ADR-028 §5, #190).
	Applied bool `json:"applied"`
}

// UpdateRunOutcomeActivity records the run outcome without touching the SDLC
// state (ADR-027 point 1, point 3; ADR-028 §5). The workflow remains the single
// writer of the run row.
type UpdateRunOutcomeActivity struct {
	store runs.RunStore
}

// NewUpdateRunOutcomeActivity creates the activity.
func NewUpdateRunOutcomeActivity(store runs.RunStore) *UpdateRunOutcomeActivity {
	return &UpdateRunOutcomeActivity{store: store}
}

// Execute writes the outcome. The store guard keeps the first terminal outcome:
// a write that loses the race against another writer (or a repeated write) is a
// silent no-op that reports the stored value with Applied == false (ADR-028 §5,
// #190). A missing run is a silent no-op too.
func (a *UpdateRunOutcomeActivity) Execute(ctx context.Context, input UpdateRunOutcomeInput) (UpdateRunOutcomeOutput, error) {
	if input.WorkspaceID == uuid.Nil {
		return UpdateRunOutcomeOutput{}, invalidInput("workspace_id is required", nil)
	}
	if input.RunID == uuid.Nil {
		return UpdateRunOutcomeOutput{}, invalidInput("run_id is required", nil)
	}
	outcome := runs.RunOutcome(input.Outcome)
	switch outcome {
	case runs.OutcomeSucceeded, runs.OutcomeFailed, runs.OutcomeCancelled:
	default:
		return UpdateRunOutcomeOutput{}, invalidInput(
			fmt.Sprintf("outcome %q is not allowed: expected one of %q, %q, %q", input.Outcome,
				runs.OutcomeSucceeded, runs.OutcomeFailed, runs.OutcomeCancelled), nil)
	}

	result, err := a.store.UpdateRunOutcome(ctx, runs.UpdateRunOutcomeParams{
		WorkspaceID: input.WorkspaceID,
		RunID:       input.RunID,
		Outcome:     outcome,
	})
	if err != nil {
		if errors.Is(err, runs.ErrNotFound) {
			// The run row is gone: there is nothing to record. Closing a
			// missing run is a no-op, not a failure (ADR-028 §5, #190).
			return UpdateRunOutcomeOutput{RunID: input.RunID.String(), Outcome: input.Outcome}, nil
		}
		return UpdateRunOutcomeOutput{}, mapRunStoreError(err)
	}
	return UpdateRunOutcomeOutput{
		RunID:   result.RunID.String(),
		Outcome: string(result.Outcome),
		Applied: result.Applied,
	}, nil
}

// ── CreateStageRun ────────────────────────────────────────────────

// CreateStageRunInput creates one stage run. IdempotencyKey is unique per
// feedback cycle (see runs.StageRun).
type CreateStageRunInput struct {
	WorkspaceID    uuid.UUID `json:"workspace_id"`
	RunID          uuid.UUID `json:"run_id"`
	IdempotencyKey string    `json:"idempotency_key"`
	Name           string    `json:"name"`
	StageOrder     int       `json:"stage_order"`
}

// CreateStageRunOutput reports the persisted stage run.
type CreateStageRunOutput struct {
	StageRunID string `json:"stage_run_id"`
	Status     string `json:"status"`
	Created    bool   `json:"created"`
}

// CreateStageRunActivity inserts a pending stage run.
type CreateStageRunActivity struct {
	store runs.StageRunStore
}

// NewCreateStageRunActivity creates the activity.
func NewCreateStageRunActivity(store runs.StageRunStore) *CreateStageRunActivity {
	return &CreateStageRunActivity{store: store}
}

// Execute creates or returns the stage run for the idempotency key.
func (a *CreateStageRunActivity) Execute(ctx context.Context, input CreateStageRunInput) (CreateStageRunOutput, error) {
	if input.WorkspaceID == uuid.Nil || input.RunID == uuid.Nil {
		return CreateStageRunOutput{}, invalidInput("workspace_id and run_id are required", nil)
	}
	if strings.TrimSpace(input.IdempotencyKey) == "" {
		return CreateStageRunOutput{}, invalidInput("idempotency_key is required", nil)
	}
	if strings.TrimSpace(input.Name) == "" {
		return CreateStageRunOutput{}, invalidInput("name is required", nil)
	}
	if input.StageOrder < 0 {
		return CreateStageRunOutput{}, invalidInput("stage_order must not be negative", nil)
	}

	result, err := a.store.CreateStageRun(ctx, runs.CreateStageRunParams{
		WorkspaceID:    input.WorkspaceID,
		RunID:          input.RunID,
		IdempotencyKey: input.IdempotencyKey,
		Name:           input.Name,
		StageOrder:     input.StageOrder,
	})
	if err != nil {
		return CreateStageRunOutput{}, mapRunStoreError(err)
	}
	return CreateStageRunOutput{
		StageRunID: result.StageRun.ID.String(),
		Status:     string(result.StageRun.Status),
		Created:    result.Created,
	}, nil
}

// ── UpdateStageRunStatus ──────────────────────────────────────────

// UpdateStageRunStatusInput performs one guarded stage transition.
type UpdateStageRunStatusInput struct {
	WorkspaceID uuid.UUID `json:"workspace_id"`
	StageRunID  uuid.UUID `json:"stage_run_id"`
	From        string    `json:"from"`
	To          string    `json:"to"`
}

// UpdateStageRunStatusOutput reports the persisted stage transition.
type UpdateStageRunStatusOutput struct {
	StageRunID string `json:"stage_run_id"`
	Status     string `json:"status"`
	Applied    bool   `json:"applied"`
}

// UpdateStageRunStatusActivity persists a stage transition.
type UpdateStageRunStatusActivity struct {
	store runs.StageRunStore
}

// NewUpdateStageRunStatusActivity creates the activity.
func NewUpdateStageRunStatusActivity(store runs.StageRunStore) *UpdateStageRunStatusActivity {
	return &UpdateStageRunStatusActivity{store: store}
}

// Execute applies the guarded stage transition.
func (a *UpdateStageRunStatusActivity) Execute(ctx context.Context, input UpdateStageRunStatusInput) (UpdateStageRunStatusOutput, error) {
	if input.WorkspaceID == uuid.Nil || input.StageRunID == uuid.Nil {
		return UpdateStageRunStatusOutput{}, invalidInput("workspace_id and stage_run_id are required", nil)
	}
	if !runs.StageStatus(input.From).Valid() || !runs.StageStatus(input.To).Valid() {
		return UpdateStageRunStatusOutput{}, invalidInput(
			fmt.Sprintf("invalid stage transition %q -> %q", input.From, input.To), nil)
	}

	result, err := a.store.UpdateStageRunStatus(ctx, runs.UpdateStageRunStatusParams{
		WorkspaceID: input.WorkspaceID,
		StageRunID:  input.StageRunID,
		From:        runs.StageStatus(input.From),
		To:          runs.StageStatus(input.To),
	})
	if err != nil {
		return UpdateStageRunStatusOutput{}, mapRunStoreError(err)
	}
	return UpdateStageRunStatusOutput{
		StageRunID: result.StageRun.ID.String(),
		Status:     string(result.StageRun.Status),
		Applied:    result.Applied,
	}, nil
}

// ── CreateTaskRun ─────────────────────────────────────────────────

// CreateTaskRunInput creates one task run. TaskRunID is the deterministic
// UUID computed by RunWorkflow (task and rework formulas), so a retried
// activity maps to the same row. AgentID must reference an existing agents
// row: the store does not resolve it and fails on an unknown agent.
type CreateTaskRunInput struct {
	WorkspaceID uuid.UUID `json:"workspace_id"`
	TaskRunID   uuid.UUID `json:"task_run_id"`
	StageRunID  uuid.UUID `json:"stage_run_id"`
	AgentID     uuid.UUID `json:"agent_id"`
	Name        string    `json:"name"`
}

// CreateTaskRunOutput reports the persisted task run.
type CreateTaskRunOutput struct {
	TaskRunID string `json:"task_run_id"`
	Status    string `json:"status"`
	// Created is false when the deterministic task run ID already had a row.
	Created bool `json:"created"`
}

// CreateTaskRunActivity inserts a pending task run.
type CreateTaskRunActivity struct {
	store runs.TaskRunStore
}

// NewCreateTaskRunActivity creates the activity.
func NewCreateTaskRunActivity(store runs.TaskRunStore) *CreateTaskRunActivity {
	return &CreateTaskRunActivity{store: store}
}

// Execute creates or returns the task run for the deterministic ID.
func (a *CreateTaskRunActivity) Execute(ctx context.Context, input CreateTaskRunInput) (CreateTaskRunOutput, error) {
	if input.WorkspaceID == uuid.Nil || input.TaskRunID == uuid.Nil ||
		input.StageRunID == uuid.Nil || input.AgentID == uuid.Nil {
		return CreateTaskRunOutput{}, invalidInput(
			"workspace_id, task_run_id, stage_run_id and agent_id are required", nil)
	}
	if strings.TrimSpace(input.Name) == "" {
		return CreateTaskRunOutput{}, invalidInput("name is required", nil)
	}

	result, err := a.store.CreateTaskRun(ctx, runs.CreateTaskRunParams{
		WorkspaceID: input.WorkspaceID,
		TaskRunID:   input.TaskRunID,
		StageRunID:  input.StageRunID,
		Name:        input.Name,
		AgentID:     input.AgentID,
	})
	if err != nil {
		return CreateTaskRunOutput{}, mapRunStoreError(err)
	}
	return CreateTaskRunOutput{
		TaskRunID: result.TaskRun.ID.String(),
		Status:    string(result.TaskRun.Status),
		Created:   result.Created,
	}, nil
}

// ── UpdateTaskRunStatus ───────────────────────────────────────────

// UpdateTaskRunStatusInput performs one guarded task transition.
type UpdateTaskRunStatusInput struct {
	WorkspaceID uuid.UUID `json:"workspace_id"`
	TaskRunID   uuid.UUID `json:"task_run_id"`
	From        string    `json:"from"`
	To          string    `json:"to"`
}

// UpdateTaskRunStatusOutput reports the persisted task transition.
type UpdateTaskRunStatusOutput struct {
	TaskRunID string `json:"task_run_id"`
	Status    string `json:"status"`
	Applied   bool   `json:"applied"`
}

// UpdateTaskRunStatusActivity persists a task transition.
type UpdateTaskRunStatusActivity struct {
	store runs.TaskRunStore
}

// NewUpdateTaskRunStatusActivity creates the activity.
func NewUpdateTaskRunStatusActivity(store runs.TaskRunStore) *UpdateTaskRunStatusActivity {
	return &UpdateTaskRunStatusActivity{store: store}
}

// Execute applies the guarded task transition.
func (a *UpdateTaskRunStatusActivity) Execute(ctx context.Context, input UpdateTaskRunStatusInput) (UpdateTaskRunStatusOutput, error) {
	if input.WorkspaceID == uuid.Nil || input.TaskRunID == uuid.Nil {
		return UpdateTaskRunStatusOutput{}, invalidInput("workspace_id and task_run_id are required", nil)
	}
	if !runs.TaskStatus(input.From).Valid() || !runs.TaskStatus(input.To).Valid() {
		return UpdateTaskRunStatusOutput{}, invalidInput(
			fmt.Sprintf("invalid task transition %q -> %q", input.From, input.To), nil)
	}

	result, err := a.store.UpdateTaskRunStatus(ctx, runs.UpdateTaskRunStatusParams{
		WorkspaceID: input.WorkspaceID,
		TaskRunID:   input.TaskRunID,
		From:        runs.TaskStatus(input.From),
		To:          runs.TaskStatus(input.To),
	})
	if err != nil {
		return UpdateTaskRunStatusOutput{}, mapRunStoreError(err)
	}
	return UpdateTaskRunStatusOutput{
		TaskRunID: result.TaskRun.ID.String(),
		Status:    string(result.TaskRun.Status),
		Applied:   result.Applied,
	}, nil
}

// ── CleanupRun ────────────────────────────────────────────────────

// CleanupRunActivity closes the open stage_runs and task_runs rows of a run at
// a terminal exit (#212 Part 6): the input carries the terminal matrix targets.
type CleanupRunActivity struct{ store runs.CleanupStore }

// NewCleanupRunActivity creates the activity.
func NewCleanupRunActivity(store runs.CleanupStore) *CleanupRunActivity {
	return &CleanupRunActivity{store: store}
}

// Execute applies the cleanup; the store validates the IDs and terminal targets.
func (a *CleanupRunActivity) Execute(ctx context.Context, input runs.CleanupRunParams) (runs.CleanupRunResult, error) {
	result, err := a.store.CleanupRun(ctx, input)
	if err != nil {
		return runs.CleanupRunResult{}, mapRunStoreError(err)
	}
	return result, nil
}

// ── PublishRunEvent ───────────────────────────────────────────────

// PublishRunEventInput publishes one transition that was already persisted
// elsewhere. Sequence is the transition ordinal (see UpdateRunStatusInput).
type PublishRunEventInput struct {
	Payload  runevents.StageTransitionPayload `json:"payload"`
	Sequence int64                            `json:"sequence"`
}

// PublishRunEventOutput reports the JetStream ack.
type PublishRunEventOutput struct {
	Subject        string `json:"subject"`
	EventSequence  uint64 `json:"event_sequence"`
	EventDuplicate bool   `json:"event_duplicate"`
}

// PublishRunEventActivity publishes a stage transition to JetStream. It is
// idempotent on <run_id>:<sequence>: a repeated call inside the JetStream
// dedup window returns the original sequence and stores nothing new.
type PublishRunEventActivity struct {
	publisher runevents.Publisher
}

// NewPublishRunEventActivity creates the activity.
func NewPublishRunEventActivity(publisher runevents.Publisher) *PublishRunEventActivity {
	if publisher == nil {
		publisher = runevents.NopPublisher{}
	}
	return &PublishRunEventActivity{publisher: publisher}
}

// Execute validates and publishes the event.
func (a *PublishRunEventActivity) Execute(ctx context.Context, input PublishRunEventInput) (PublishRunEventOutput, error) {
	if err := input.Payload.Validate(); err != nil {
		return PublishRunEventOutput{}, invalidInput(err.Error(), err)
	}
	if input.Sequence < 0 {
		return PublishRunEventOutput{}, invalidInput("sequence must not be negative", nil)
	}

	result, err := publishTransition(ctx, a.publisher, input.Payload, input.Sequence)
	if err != nil {
		return PublishRunEventOutput{}, fmt.Errorf("publish run event: %w", err)
	}
	subject, err := runevents.Subject(input.Payload.RunID)
	if err != nil {
		return PublishRunEventOutput{}, invalidInput(err.Error(), err)
	}
	return PublishRunEventOutput{
		Subject:        subject,
		EventSequence:  result.Sequence,
		EventDuplicate: result.Duplicate,
	}, nil
}

// ── helpers ───────────────────────────────────────────────────────

func validateUpdateRunStatusInput(input UpdateRunStatusInput) error {
	if input.WorkspaceID == uuid.Nil {
		return invalidInput("workspace_id is required", nil)
	}
	if input.RunID == uuid.Nil {
		return invalidInput("run_id is required", nil)
	}
	if input.StageRunID != nil && *input.StageRunID == uuid.Nil {
		return invalidInput("stage_run_id must not be the zero UUID", nil)
	}
	if !runs.RunStatus(input.From).Valid() || !runs.RunStatus(input.To).Valid() {
		return invalidInput(fmt.Sprintf("invalid run transition %q -> %q", input.From, input.To), nil)
	}
	if err := sdkaudit.ValidateActor(input.Actor); err != nil {
		return invalidInput(err.Error(), err)
	}
	if input.Sequence < 0 {
		return invalidInput("sequence must not be negative", nil)
	}
	return nil
}

func transitionPayload(input UpdateRunStatusInput) runevents.StageTransitionPayload {
	stageRunID := ""
	if input.StageRunID != nil {
		stageRunID = input.StageRunID.String()
	}
	return runevents.StageTransitionPayload{
		RunID:      input.RunID.String(),
		StageRunID: stageRunID,
		From:       input.From,
		To:         input.To,
		Actor:      input.Actor,
		Gate:       input.Gate,
		Reason:     input.Reason,
	}
}

// transitionDetails is the audit details structure of ADR-027 point 4. Every
// key is always present, so a consumer can rely on the shape.
func transitionDetails(payload runevents.StageTransitionPayload) map[string]any {
	return map[string]any{
		"run_id":       payload.RunID,
		"stage_run_id": payload.StageRunID,
		"from":         payload.From,
		"to":           payload.To,
		"actor":        payload.Actor,
		"gate":         payload.Gate,
		"reason":       payload.Reason,
	}
}

func publishTransition(
	ctx context.Context,
	publisher runevents.Publisher,
	payload runevents.StageTransitionPayload,
	sequence int64,
) (runevents.PublishResult, error) {
	event := runevents.RunEvent{
		RunID:     payload.RunID,
		EventType: runevents.RunEventTypeStageTransition,
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	}
	return publisher.PublishStageTransition(
		ctx, event, runevents.TransitionIDKey(payload.RunID, sequence))
}

// invalidInput reports a request that cannot succeed on retry.
func invalidInput(message string, cause error) error {
	if cause == nil {
		cause = runs.ErrInvalidParams
	}
	return temporal.NewNonRetryableApplicationError(message, "InvalidInput", cause)
}

// mapRunStoreError maps the store sentinels to non-retryable application
// errors and leaves transport/database failures retryable.
func mapRunStoreError(err error) error {
	switch {
	case errors.Is(err, runs.ErrInvalidParams):
		return temporal.NewNonRetryableApplicationError(err.Error(), "InvalidInput", err)
	case errors.Is(err, runs.ErrNotFound):
		return temporal.NewNonRetryableApplicationError(err.Error(), "NotFound", err)
	case errors.Is(err, runs.ErrConflict):
		return temporal.NewNonRetryableApplicationError(err.Error(), "StatusConflict", err)
	default:
		return err
	}
}
