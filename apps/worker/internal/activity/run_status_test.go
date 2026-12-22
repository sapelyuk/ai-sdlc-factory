package activity

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"

	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runevents"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// ── fakes ─────────────────────────────────────────────────────────

type fakeRunStore struct {
	createResult runs.CreateRunResult
	createErr    error
	getResult    runs.Run
	getErr       error
	updateResult runs.UpdateRunStatusResult
	updateErr    error

	outcomeResult runs.UpdateRunOutcomeResult
	outcomeErr    error

	createCalls  int
	updateCalls  int
	outcomeCalls int
	lastCreate   runs.CreateRunParams
	lastUpdate   runs.UpdateRunStatusParams
	lastOutcome  runs.UpdateRunOutcomeParams
}

func (s *fakeRunStore) CreateRun(_ context.Context, params runs.CreateRunParams) (runs.CreateRunResult, error) {
	s.createCalls++
	s.lastCreate = params
	return s.createResult, s.createErr
}

func (s *fakeRunStore) GetRun(context.Context, uuid.UUID, uuid.UUID) (runs.Run, error) {
	return s.getResult, s.getErr
}

func (s *fakeRunStore) UpdateRunStatus(_ context.Context, params runs.UpdateRunStatusParams) (runs.UpdateRunStatusResult, error) {
	s.updateCalls++
	s.lastUpdate = params
	return s.updateResult, s.updateErr
}

func (s *fakeRunStore) UpdateRunOutcome(_ context.Context, params runs.UpdateRunOutcomeParams) (runs.UpdateRunOutcomeResult, error) {
	s.outcomeCalls++
	s.lastOutcome = params
	return s.outcomeResult, s.outcomeErr
}

type fakeStageRunStore struct {
	createResult runs.CreateStageRunResult
	createErr    error
	updateResult runs.UpdateStageRunStatusResult
	updateErr    error

	createCalls int
	updateCalls int
	lastCreate  runs.CreateStageRunParams
	lastUpdate  runs.UpdateStageRunStatusParams
}

func (s *fakeStageRunStore) CreateStageRun(_ context.Context, params runs.CreateStageRunParams) (runs.CreateStageRunResult, error) {
	s.createCalls++
	s.lastCreate = params
	return s.createResult, s.createErr
}

func (s *fakeStageRunStore) UpdateStageRunStatus(_ context.Context, params runs.UpdateStageRunStatusParams) (runs.UpdateStageRunStatusResult, error) {
	s.updateCalls++
	s.lastUpdate = params
	return s.updateResult, s.updateErr
}

type fakeTaskRunStore struct {
	createResult runs.CreateTaskRunResult
	createErr    error
	updateResult runs.UpdateTaskRunStatusResult
	updateErr    error

	createCalls int
	updateCalls int
	lastCreate  runs.CreateTaskRunParams
	lastUpdate  runs.UpdateTaskRunStatusParams
}

func (s *fakeTaskRunStore) CreateTaskRun(_ context.Context, params runs.CreateTaskRunParams) (runs.CreateTaskRunResult, error) {
	s.createCalls++
	s.lastCreate = params
	return s.createResult, s.createErr
}

func (s *fakeTaskRunStore) UpdateTaskRunStatus(_ context.Context, params runs.UpdateTaskRunStatusParams) (runs.UpdateTaskRunStatusResult, error) {
	s.updateCalls++
	s.lastUpdate = params
	return s.updateResult, s.updateErr
}

type sequenceAuditor struct {
	events []sdkaudit.Event
	err    error
}

func (a *sequenceAuditor) Log(_ context.Context, event sdkaudit.Event) error {
	a.events = append(a.events, event)
	return a.err
}

type recordingPublisher struct {
	result runevents.PublishResult
	err    error

	events []runevents.RunEvent
	keys   []string
}

func (p *recordingPublisher) PublishStageTransition(_ context.Context, event runevents.RunEvent, idempotencyKey string) (runevents.PublishResult, error) {
	p.events = append(p.events, event)
	p.keys = append(p.keys, idempotencyKey)
	return p.result, p.err
}

// ── helpers ───────────────────────────────────────────────────────

func requireNonRetryable(t *testing.T, err error, wantType string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) {
		t.Fatalf("error %v is not a Temporal application error", err)
	}
	if !appErr.NonRetryable() {
		t.Fatalf("application error %v is retryable, want non-retryable", appErr)
	}
	if appErr.Type() != wantType {
		t.Fatalf("application error type = %q, want %q", appErr.Type(), wantType)
	}
}

func requireRetryable(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		t.Fatalf("error %v is a non-retryable application error, want a plain retryable error", appErr)
	}
}

// validUpdateRunStatusInput models transition 3.1 of sdlc_transitions.json
// (idea → research): the contract declares gate null, so Gate is empty.
func validUpdateRunStatusInput() UpdateRunStatusInput {
	return UpdateRunStatusInput{
		WorkspaceID: uuid.New(),
		RunID:       uuid.New(),
		From:        string(runs.RunStatusIdea),
		To:          string(runs.RunStatusResearch),
		Actor:       "agent:" + uuid.New().String(),
		Gate:        "",
		Reason:      "auto-approved",
		Sequence:    3,
	}
}

// ── CreateRun ─────────────────────────────────────────────────────

func TestCreateRunActivityCreatesRun(t *testing.T) {
	workspaceID := uuid.New()
	runID := runs.RunID(workspaceID, "cmd-1")
	store := &fakeRunStore{createResult: runs.CreateRunResult{
		Run:     runs.Run{ID: runID, Status: runs.RunStatusIdea, Outcome: runs.OutcomeRunning},
		Created: true,
	}}

	output, err := NewCreateRunActivity(store).Execute(context.Background(), CreateRunInput{
		WorkspaceID:    workspaceID,
		IdempotencyKey: "cmd-1",
		Name:           "Ship feature",
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.RunID != runID.String() || output.Status != "idea" || output.Outcome != "running" || !output.Created {
		t.Fatalf("output = %+v", output)
	}
	if store.lastCreate.WorkspaceID != workspaceID ||
		store.lastCreate.IdempotencyKey != "cmd-1" ||
		store.lastCreate.Name != "Ship feature" {
		t.Fatalf("create params = %+v", store.lastCreate)
	}
}

func TestCreateRunActivityRetryReturnsExistingRun(t *testing.T) {
	store := &fakeRunStore{createResult: runs.CreateRunResult{
		Run:     runs.Run{ID: uuid.New(), Status: runs.RunStatusIdea, Outcome: runs.OutcomeRunning},
		Created: false,
	}}
	input := CreateRunInput{WorkspaceID: uuid.New(), IdempotencyKey: "cmd-1", Name: "Ship feature"}

	first, err := NewCreateRunActivity(store).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewCreateRunActivity(store).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if first.RunID != second.RunID || first.Created || second.Created {
		t.Fatalf("retry = %+v, want the same run with Created=false", second)
	}
	if store.createCalls != 2 {
		t.Fatalf("store calls = %d, want 2", store.createCalls)
	}
}

func TestCreateRunActivityRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name  string
		input CreateRunInput
	}{
		{name: "workspace", input: CreateRunInput{IdempotencyKey: "cmd-1", Name: "n"}},
		{name: "idempotency key", input: CreateRunInput{WorkspaceID: uuid.New(), Name: "n"}},
		{name: "blank idempotency key", input: CreateRunInput{WorkspaceID: uuid.New(), IdempotencyKey: "  ", Name: "n"}},
		{name: "name", input: CreateRunInput{WorkspaceID: uuid.New(), IdempotencyKey: "cmd-1"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeRunStore{createErr: errors.New("must not be called")}
			_, err := NewCreateRunActivity(store).Execute(context.Background(), test.input)
			requireNonRetryable(t, err, "InvalidInput")
			if store.createCalls != 0 {
				t.Fatalf("store calls = %d, want 0", store.createCalls)
			}
		})
	}
}

func TestCreateRunActivityMapsStoreErrors(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantType string
	}{
		{name: "invalid params", err: runs.ErrInvalidParams, wantType: "InvalidInput"},
		{name: "not found", err: runs.ErrNotFound, wantType: "NotFound"},
		{name: "conflict", err: runs.ErrConflict, wantType: "StatusConflict"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeRunStore{createErr: test.err}
			_, err := NewCreateRunActivity(store).Execute(context.Background(), CreateRunInput{
				WorkspaceID: uuid.New(), IdempotencyKey: "cmd-1", Name: "n",
			})
			requireNonRetryable(t, err, test.wantType)
		})
	}

	store := &fakeRunStore{createErr: errors.New("connection reset")}
	_, err := NewCreateRunActivity(store).Execute(context.Background(), CreateRunInput{
		WorkspaceID: uuid.New(), IdempotencyKey: "cmd-1", Name: "n",
	})
	requireRetryable(t, err)
}

// ── UpdateRunStatus ───────────────────────────────────────────────

func TestUpdateRunStatusActivityWritesAuditAndEvent(t *testing.T) {
	input := validUpdateRunStatusInput()
	stageRunID := uuid.New()
	input.StageRunID = &stageRunID

	store := &fakeRunStore{updateResult: runs.UpdateRunStatusResult{
		Run:     runs.Run{ID: input.RunID, Status: runs.RunStatus(input.To)},
		Applied: true,
	}}
	auditor := &sequenceAuditor{}
	publisher := &recordingPublisher{result: runevents.PublishResult{
		Stream: runevents.StreamName, Sequence: 42,
	}}

	output, err := NewUpdateRunStatusActivity(store, auditor, publisher).
		Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if output.RunID != input.RunID.String() || output.Status != input.To ||
		!output.Applied || output.EventSequence != 42 || output.EventDuplicate {
		t.Fatalf("output = %+v", output)
	}
	if store.lastUpdate.From != runs.RunStatus(input.From) || store.lastUpdate.To != runs.RunStatus(input.To) {
		t.Fatalf("update params = %+v", store.lastUpdate)
	}

	// (D) audit record: action, resource, idempotency key and the seven
	// ADR-027 details fields.
	if len(auditor.events) != 1 {
		t.Fatalf("audit events = %d, want 1", len(auditor.events))
	}
	event := auditor.events[0]
	if event.WorkspaceID != input.WorkspaceID ||
		event.ActorID != input.Actor ||
		event.Action != sdkaudit.ActionRunStatusChanged ||
		event.ResourceID != input.RunID.String() ||
		event.IdempotencyKey != input.RunID.String()+":3" {
		t.Fatalf("audit event = %+v", event)
	}
	wantDetails := map[string]any{
		"run_id":       input.RunID.String(),
		"stage_run_id": stageRunID.String(),
		"from":         input.From,
		"to":           input.To,
		"actor":        input.Actor,
		"gate":         input.Gate,
		"reason":       input.Reason,
	}
	if !reflect.DeepEqual(event.Details, wantDetails) {
		t.Fatalf("audit details = %#v, want %#v", event.Details, wantDetails)
	}

	// (E) event: contract type, per-run subject payload and transition key.
	if len(publisher.events) != 1 {
		t.Fatalf("published events = %d, want 1", len(publisher.events))
	}
	published := publisher.events[0]
	if published.RunID != input.RunID.String() ||
		published.EventType != runevents.RunEventTypeStageTransition ||
		published.Timestamp.IsZero() {
		t.Fatalf("published event = %+v", published)
	}
	wantPayload := runevents.StageTransitionPayload{
		RunID:      input.RunID.String(),
		StageRunID: stageRunID.String(),
		From:       input.From,
		To:         input.To,
		Actor:      input.Actor,
		Gate:       input.Gate,
		Reason:     input.Reason,
	}
	if published.Payload != wantPayload {
		t.Fatalf("published payload = %+v, want %+v", published.Payload, wantPayload)
	}
	if publisher.keys[0] != input.RunID.String()+":3" {
		t.Fatalf("publish key = %q", publisher.keys[0])
	}

	// Contract binding (sdlc_transitions.json transition 3.1 idea → research
	// declares gate null): the audit record and the published payload must
	// carry an empty gate. This assertion is independent of the fixture so a
	// regression that reintroduces a gate name on a no-gate transition fails.
	if event.Details["gate"] != "" {
		t.Fatalf("audit gate = %v, want empty for the no-gate transition 3.1", event.Details["gate"])
	}
	if published.Payload.Gate != "" {
		t.Fatalf("published gate = %q, want empty for the no-gate transition 3.1", published.Payload.Gate)
	}
}

func TestUpdateRunStatusActivityReplayStillWritesAuditAndEvent(t *testing.T) {
	input := validUpdateRunStatusInput()
	store := &fakeRunStore{updateResult: runs.UpdateRunStatusResult{
		Run:     runs.Run{ID: input.RunID, Status: runs.RunStatus(input.To)},
		Applied: false,
	}}
	auditor := &sequenceAuditor{}
	publisher := &recordingPublisher{result: runevents.PublishResult{Sequence: 7, Duplicate: true}}

	output, err := NewUpdateRunStatusActivity(store, auditor, publisher).
		Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if output.Applied || !output.EventDuplicate {
		t.Fatalf("output = %+v, want Applied=false and a duplicate ack", output)
	}
	// A retried activity must converge: the idempotent audit append and the
	// deduplicated publish are replayed, not skipped.
	if len(auditor.events) != 1 || len(publisher.events) != 1 {
		t.Fatalf("audit events = %d, published events = %d, want 1 and 1",
			len(auditor.events), len(publisher.events))
	}
}

func TestUpdateRunStatusActivityConflictIsNotRetryable(t *testing.T) {
	input := validUpdateRunStatusInput()
	store := &fakeRunStore{updateErr: &runs.ConflictError{
		Resource: "run",
		ID:       input.RunID,
		From:     input.From,
		To:       input.To,
		Current:  "design",
	}}
	auditor := &sequenceAuditor{}
	publisher := &recordingPublisher{}

	_, err := NewUpdateRunStatusActivity(store, auditor, publisher).
		Execute(context.Background(), input)
	requireNonRetryable(t, err, "StatusConflict")
	if len(auditor.events) != 0 || len(publisher.events) != 0 {
		t.Fatal("a conflicted transition must not be audited or published")
	}
}

func TestUpdateRunStatusActivityRejectsInvalidInput(t *testing.T) {
	zeroUUID := uuid.Nil
	tests := []struct {
		name   string
		mutate func(*UpdateRunStatusInput)
	}{
		{name: "workspace", mutate: func(in *UpdateRunStatusInput) { in.WorkspaceID = uuid.Nil }},
		{name: "run", mutate: func(in *UpdateRunStatusInput) { in.RunID = uuid.Nil }},
		{name: "zero stage run", mutate: func(in *UpdateRunStatusInput) { in.StageRunID = &zeroUUID }},
		{name: "from", mutate: func(in *UpdateRunStatusInput) { in.From = "unknown" }},
		{name: "to", mutate: func(in *UpdateRunStatusInput) { in.To = "done" }},
		{name: "actor", mutate: func(in *UpdateRunStatusInput) { in.Actor = "robot" }},
		{name: "sequence", mutate: func(in *UpdateRunStatusInput) { in.Sequence = -1 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := validUpdateRunStatusInput()
			test.mutate(&input)
			store := &fakeRunStore{updateErr: errors.New("must not be called")}
			auditor := &sequenceAuditor{}
			publisher := &recordingPublisher{}

			_, err := NewUpdateRunStatusActivity(store, auditor, publisher).
				Execute(context.Background(), input)
			requireNonRetryable(t, err, "InvalidInput")
			if store.updateCalls != 0 || len(auditor.events) != 0 || len(publisher.events) != 0 {
				t.Fatal("invalid input must not reach the store, the audit log or the broker")
			}
		})
	}
}

func TestUpdateRunStatusActivityAuditFailureIsRetryable(t *testing.T) {
	sentinel := errors.New("audit storage unavailable")
	input := validUpdateRunStatusInput()
	store := &fakeRunStore{updateResult: runs.UpdateRunStatusResult{
		Run: runs.Run{ID: input.RunID, Status: runs.RunStatus(input.To)},
	}}
	publisher := &recordingPublisher{}

	_, err := NewUpdateRunStatusActivity(store, &sequenceAuditor{err: sentinel}, publisher).
		Execute(context.Background(), input)
	requireRetryable(t, err)
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want %v", err, sentinel)
	}
	if len(publisher.events) != 0 {
		t.Fatal("the event must not be published when the audit append failed")
	}
}

func TestUpdateRunStatusActivityPublishFailureIsRetryable(t *testing.T) {
	sentinel := errors.New("nats unavailable")
	input := validUpdateRunStatusInput()
	store := &fakeRunStore{updateResult: runs.UpdateRunStatusResult{
		Run: runs.Run{ID: input.RunID, Status: runs.RunStatus(input.To)},
	}}
	auditor := &sequenceAuditor{}

	_, err := NewUpdateRunStatusActivity(store, auditor, &recordingPublisher{err: sentinel}).
		Execute(context.Background(), input)
	requireRetryable(t, err)
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want %v", err, sentinel)
	}
	if len(auditor.events) != 1 {
		t.Fatalf("audit events = %d, want 1", len(auditor.events))
	}
}

func TestUpdateRunStatusActivityAllowsNilDependencies(t *testing.T) {
	input := validUpdateRunStatusInput()
	store := &fakeRunStore{updateResult: runs.UpdateRunStatusResult{
		Run: runs.Run{ID: input.RunID, Status: runs.RunStatus(input.To)},
	}}

	if _, err := NewUpdateRunStatusActivity(store, nil, nil).Execute(context.Background(), input); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRunStatusActivityOmitsEmptyStageRunID(t *testing.T) {
	input := validUpdateRunStatusInput()
	store := &fakeRunStore{updateResult: runs.UpdateRunStatusResult{
		Run: runs.Run{ID: input.RunID, Status: runs.RunStatus(input.To)},
	}}
	auditor := &sequenceAuditor{}
	publisher := &recordingPublisher{}

	if _, err := NewUpdateRunStatusActivity(store, auditor, publisher).
		Execute(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if auditor.events[0].Details["stage_run_id"] != "" {
		t.Fatalf("stage_run_id = %v, want an empty string", auditor.events[0].Details["stage_run_id"])
	}
	if publisher.events[0].Payload.StageRunID != "" {
		t.Fatalf("payload stage_run_id = %q, want empty", publisher.events[0].Payload.StageRunID)
	}
}

// ── CreateStageRun ────────────────────────────────────────────────

func TestCreateStageRunActivityCreatesAndReplays(t *testing.T) {
	runID := uuid.New()
	stageRunID := runs.StageRunID(runID, "research:1")
	store := &fakeStageRunStore{createResult: runs.CreateStageRunResult{
		StageRun: runs.StageRun{ID: stageRunID, Status: runs.StageStatusPending},
		Created:  true,
	}}
	input := CreateStageRunInput{
		WorkspaceID:    uuid.New(),
		RunID:          runID,
		IdempotencyKey: "research:1",
		Name:           "research",
		StageOrder:     1,
	}

	output, err := NewCreateStageRunActivity(store).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if output.StageRunID != stageRunID.String() || output.Status != "pending" || !output.Created {
		t.Fatalf("output = %+v", output)
	}
	if store.lastCreate.RunID != runID ||
		store.lastCreate.IdempotencyKey != "research:1" ||
		store.lastCreate.Name != "research" ||
		store.lastCreate.StageOrder != 1 {
		t.Fatalf("create params = %+v", store.lastCreate)
	}

	store.createResult.Created = false
	output, err = NewCreateStageRunActivity(store).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if output.Created || output.StageRunID != stageRunID.String() {
		t.Fatalf("retry output = %+v, want the same stage run with Created=false", output)
	}
}

func TestCreateStageRunActivityRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name  string
		input CreateStageRunInput
	}{
		{name: "workspace", input: CreateStageRunInput{RunID: uuid.New(), IdempotencyKey: "k", Name: "n"}},
		{name: "run", input: CreateStageRunInput{WorkspaceID: uuid.New(), IdempotencyKey: "k", Name: "n"}},
		{name: "idempotency key", input: CreateStageRunInput{WorkspaceID: uuid.New(), RunID: uuid.New(), Name: "n"}},
		{name: "name", input: CreateStageRunInput{WorkspaceID: uuid.New(), RunID: uuid.New(), IdempotencyKey: "k"}},
		{name: "stage order", input: CreateStageRunInput{
			WorkspaceID: uuid.New(), RunID: uuid.New(), IdempotencyKey: "k", Name: "n", StageOrder: -1,
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeStageRunStore{createErr: errors.New("must not be called")}
			_, err := NewCreateStageRunActivity(store).Execute(context.Background(), test.input)
			requireNonRetryable(t, err, "InvalidInput")
			if store.createCalls != 0 {
				t.Fatalf("store calls = %d, want 0", store.createCalls)
			}
		})
	}
}

func TestCreateStageRunActivityMapsStoreErrors(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantType string
	}{
		{name: "invalid params", err: runs.ErrInvalidParams, wantType: "InvalidInput"},
		{name: "not found", err: runs.ErrNotFound, wantType: "NotFound"},
		{name: "conflict", err: runs.ErrConflict, wantType: "StatusConflict"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeStageRunStore{createErr: test.err}
			_, err := NewCreateStageRunActivity(store).Execute(context.Background(), CreateStageRunInput{
				WorkspaceID: uuid.New(), RunID: uuid.New(), IdempotencyKey: "k", Name: "n",
			})
			requireNonRetryable(t, err, test.wantType)
		})
	}
}

// ── UpdateStageRunStatus ──────────────────────────────────────────

func TestUpdateStageRunStatusActivityAppliesTransition(t *testing.T) {
	stageRunID := uuid.New()
	store := &fakeStageRunStore{updateResult: runs.UpdateStageRunStatusResult{
		StageRun: runs.StageRun{ID: stageRunID, Status: runs.StageStatusRunning},
		Applied:  true,
	}}

	output, err := NewUpdateStageRunStatusActivity(store).Execute(context.Background(), UpdateStageRunStatusInput{
		WorkspaceID: uuid.New(),
		StageRunID:  stageRunID,
		From:        string(runs.StageStatusPending),
		To:          string(runs.StageStatusRunning),
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.StageRunID != stageRunID.String() || output.Status != "running" || !output.Applied {
		t.Fatalf("output = %+v", output)
	}
	if store.lastUpdate.From != runs.StageStatusPending || store.lastUpdate.To != runs.StageStatusRunning {
		t.Fatalf("update params = %+v", store.lastUpdate)
	}

	store.updateResult.Applied = false
	output, err = NewUpdateStageRunStatusActivity(store).Execute(context.Background(), UpdateStageRunStatusInput{
		WorkspaceID: uuid.New(),
		StageRunID:  stageRunID,
		From:        string(runs.StageStatusPending),
		To:          string(runs.StageStatusRunning),
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.Applied {
		t.Fatalf("replay output = %+v, want Applied=false", output)
	}
}

func TestUpdateStageRunStatusActivityRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name  string
		input UpdateStageRunStatusInput
	}{
		{name: "workspace", input: UpdateStageRunStatusInput{StageRunID: uuid.New(), From: "pending", To: "running"}},
		{name: "stage run", input: UpdateStageRunStatusInput{WorkspaceID: uuid.New(), From: "pending", To: "running"}},
		{name: "from", input: UpdateStageRunStatusInput{WorkspaceID: uuid.New(), StageRunID: uuid.New(), From: "idea", To: "running"}},
		{name: "to", input: UpdateStageRunStatusInput{WorkspaceID: uuid.New(), StageRunID: uuid.New(), From: "pending", To: "completed"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeStageRunStore{updateErr: errors.New("must not be called")}
			_, err := NewUpdateStageRunStatusActivity(store).Execute(context.Background(), test.input)
			requireNonRetryable(t, err, "InvalidInput")
			if store.updateCalls != 0 {
				t.Fatalf("store calls = %d, want 0", store.updateCalls)
			}
		})
	}
}

func TestUpdateStageRunStatusActivityMapsStoreErrors(t *testing.T) {
	store := &fakeStageRunStore{updateErr: &runs.ConflictError{Resource: "stage_run", Current: "approved"}}
	_, err := NewUpdateStageRunStatusActivity(store).Execute(context.Background(), UpdateStageRunStatusInput{
		WorkspaceID: uuid.New(), StageRunID: uuid.New(), From: "pending", To: "running",
	})
	requireNonRetryable(t, err, "StatusConflict")

	store = &fakeStageRunStore{updateErr: runs.ErrNotFound}
	_, err = NewUpdateStageRunStatusActivity(store).Execute(context.Background(), UpdateStageRunStatusInput{
		WorkspaceID: uuid.New(), StageRunID: uuid.New(), From: "pending", To: "running",
	})
	requireNonRetryable(t, err, "NotFound")

	store = &fakeStageRunStore{updateErr: errors.New("connection reset")}
	_, err = NewUpdateStageRunStatusActivity(store).Execute(context.Background(), UpdateStageRunStatusInput{
		WorkspaceID: uuid.New(), StageRunID: uuid.New(), From: "pending", To: "running",
	})
	requireRetryable(t, err)
}

// ── CreateTaskRun ─────────────────────────────────────────────────

func validCreateTaskRunInput() CreateTaskRunInput {
	return CreateTaskRunInput{
		WorkspaceID: uuid.New(),
		TaskRunID:   uuid.New(),
		StageRunID:  uuid.New(),
		AgentID:     uuid.New(),
		Name:        "implement",
	}
}

func TestCreateTaskRunActivityCreatesAndReplays(t *testing.T) {
	input := validCreateTaskRunInput()
	store := &fakeTaskRunStore{createResult: runs.CreateTaskRunResult{
		TaskRun: runs.TaskRun{ID: input.TaskRunID, Status: runs.TaskStatusPending},
		Created: true,
	}}

	output, err := NewCreateTaskRunActivity(store).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if output.TaskRunID != input.TaskRunID.String() || output.Status != "pending" || !output.Created {
		t.Fatalf("output = %+v", output)
	}
	if store.lastCreate.WorkspaceID != input.WorkspaceID ||
		store.lastCreate.TaskRunID != input.TaskRunID ||
		store.lastCreate.StageRunID != input.StageRunID ||
		store.lastCreate.AgentID != input.AgentID ||
		store.lastCreate.Name != input.Name {
		t.Fatalf("create params = %+v", store.lastCreate)
	}

	// A retried create maps to the same deterministic ID: the store returns
	// the existing row with Created=false instead of duplicating it.
	store.createResult.Created = false
	output, err = NewCreateTaskRunActivity(store).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if output.Created || output.TaskRunID != input.TaskRunID.String() {
		t.Fatalf("retry output = %+v, want the same task run with Created=false", output)
	}
	if store.createCalls != 2 {
		t.Fatalf("store calls = %d, want 2", store.createCalls)
	}
}

func TestCreateTaskRunActivityRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*CreateTaskRunInput)
	}{
		{name: "workspace", mutate: func(in *CreateTaskRunInput) { in.WorkspaceID = uuid.Nil }},
		{name: "task run", mutate: func(in *CreateTaskRunInput) { in.TaskRunID = uuid.Nil }},
		{name: "stage run", mutate: func(in *CreateTaskRunInput) { in.StageRunID = uuid.Nil }},
		{name: "agent", mutate: func(in *CreateTaskRunInput) { in.AgentID = uuid.Nil }},
		{name: "blank name", mutate: func(in *CreateTaskRunInput) { in.Name = "  " }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := validCreateTaskRunInput()
			test.mutate(&input)
			store := &fakeTaskRunStore{createErr: errors.New("must not be called")}
			_, err := NewCreateTaskRunActivity(store).Execute(context.Background(), input)
			requireNonRetryable(t, err, "InvalidInput")
			if store.createCalls != 0 {
				t.Fatalf("store calls = %d, want 0", store.createCalls)
			}
		})
	}
}

func TestCreateTaskRunActivityMapsStoreErrors(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantType string
	}{
		{name: "invalid params", err: runs.ErrInvalidParams, wantType: "InvalidInput"},
		{name: "not found", err: runs.ErrNotFound, wantType: "NotFound"},
		{name: "conflict", err: runs.ErrConflict, wantType: "StatusConflict"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeTaskRunStore{createErr: test.err}
			_, err := NewCreateTaskRunActivity(store).Execute(context.Background(), validCreateTaskRunInput())
			requireNonRetryable(t, err, test.wantType)
		})
	}

	// Transport/database failures stay retryable: a retry can converge.
	store := &fakeTaskRunStore{createErr: errors.New("connection reset")}
	_, err := NewCreateTaskRunActivity(store).Execute(context.Background(), validCreateTaskRunInput())
	requireRetryable(t, err)
}

// ── UpdateTaskRunStatus ───────────────────────────────────────────

func TestUpdateTaskRunStatusActivityAppliesTransition(t *testing.T) {
	taskRunID := uuid.New()
	store := &fakeTaskRunStore{updateResult: runs.UpdateTaskRunStatusResult{
		TaskRun: runs.TaskRun{ID: taskRunID, Status: runs.TaskStatusCompleted},
		Applied: true,
	}}

	output, err := NewUpdateTaskRunStatusActivity(store).Execute(context.Background(), UpdateTaskRunStatusInput{
		WorkspaceID: uuid.New(),
		TaskRunID:   taskRunID,
		From:        string(runs.TaskStatusRunning),
		To:          string(runs.TaskStatusCompleted),
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.TaskRunID != taskRunID.String() || output.Status != "completed" || !output.Applied {
		t.Fatalf("output = %+v", output)
	}
	if store.lastUpdate.From != runs.TaskStatusRunning || store.lastUpdate.To != runs.TaskStatusCompleted {
		t.Fatalf("update params = %+v", store.lastUpdate)
	}
}

func TestUpdateTaskRunStatusActivityRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name  string
		input UpdateTaskRunStatusInput
	}{
		{name: "workspace", input: UpdateTaskRunStatusInput{TaskRunID: uuid.New(), From: "running", To: "completed"}},
		{name: "task run", input: UpdateTaskRunStatusInput{WorkspaceID: uuid.New(), From: "running", To: "completed"}},
		{name: "from", input: UpdateTaskRunStatusInput{WorkspaceID: uuid.New(), TaskRunID: uuid.New(), From: "idea", To: "completed"}},
		{name: "to", input: UpdateTaskRunStatusInput{WorkspaceID: uuid.New(), TaskRunID: uuid.New(), From: "running", To: "approved"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeTaskRunStore{updateErr: errors.New("must not be called")}
			_, err := NewUpdateTaskRunStatusActivity(store).Execute(context.Background(), test.input)
			requireNonRetryable(t, err, "InvalidInput")
			if store.updateCalls != 0 {
				t.Fatalf("store calls = %d, want 0", store.updateCalls)
			}
		})
	}
}

func TestUpdateTaskRunStatusActivityMapsStoreErrors(t *testing.T) {
	store := &fakeTaskRunStore{updateErr: &runs.ConflictError{Resource: "task_run", Current: "failed"}}
	_, err := NewUpdateTaskRunStatusActivity(store).Execute(context.Background(), UpdateTaskRunStatusInput{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(), From: "running", To: "completed",
	})
	requireNonRetryable(t, err, "StatusConflict")

	store = &fakeTaskRunStore{updateErr: runs.ErrNotFound}
	_, err = NewUpdateTaskRunStatusActivity(store).Execute(context.Background(), UpdateTaskRunStatusInput{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(), From: "running", To: "completed",
	})
	requireNonRetryable(t, err, "NotFound")

	store = &fakeTaskRunStore{updateErr: errors.New("connection reset")}
	_, err = NewUpdateTaskRunStatusActivity(store).Execute(context.Background(), UpdateTaskRunStatusInput{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(), From: "running", To: "completed",
	})
	requireRetryable(t, err)
}

// ── CleanupRun ────────────────────────────────────────────────────

type fakeCleanupStore struct {
	result runs.CleanupRunResult
	err    error
}

func (s *fakeCleanupStore) CleanupRun(context.Context, runs.CleanupRunParams) (runs.CleanupRunResult, error) {
	return s.result, s.err
}

func TestCleanupRunActivity(t *testing.T) {
	ws, runID := uuid.New(), uuid.New()
	input := runs.CleanupRunParams{
		WorkspaceID: ws, RunID: runID, StageStatus: runs.StageStatusCancelled, TaskStatus: runs.TaskStatusCancelled,
	}
	store := &fakeCleanupStore{result: runs.CleanupRunResult{StageRuns: 2, TaskRuns: 1}}
	out, err := NewCleanupRunActivity(store).Execute(context.Background(), input)
	require.NoError(t, err)
	assert.Equal(t, runs.CleanupRunResult{StageRuns: 2, TaskRuns: 1}, out)

	failed := input
	failed.StageStatus, failed.TaskStatus = runs.StageStatusFailed, runs.TaskStatusFailed
	for _, test := range []struct {
		err      error
		wantType string
	}{
		{&runs.ConflictError{Resource: "stage_run", Current: "approved"}, "StatusConflict"},
		{runs.ErrNotFound, "NotFound"},
		{runs.ErrInvalidParams, "InvalidInput"},
	} {
		_, err := NewCleanupRunActivity(&fakeCleanupStore{err: test.err}).Execute(context.Background(), failed)
		requireNonRetryable(t, err, test.wantType)
	}
	_, err = NewCleanupRunActivity(&fakeCleanupStore{err: errors.New("connection reset")}).Execute(context.Background(), failed)
	requireRetryable(t, err)
}

// ── PublishRunEvent ───────────────────────────────────────────────

func validStageTransitionPayload() runevents.StageTransitionPayload {
	return runevents.StageTransitionPayload{
		RunID:  uuid.New().String(),
		From:   string(runs.RunStatusIdea),
		To:     string(runs.RunStatusResearch),
		Actor:  sdkaudit.SystemActor("worker"),
		Gate:   "",
		Reason: "auto",
	}
}

func TestPublishRunEventActivityPublishesWithTransitionKey(t *testing.T) {
	payload := validStageTransitionPayload()
	publisher := &recordingPublisher{result: runevents.PublishResult{
		Stream: runevents.StreamName, Sequence: 11,
	}}

	output, err := NewPublishRunEventActivity(publisher).Execute(context.Background(), PublishRunEventInput{
		Payload:  payload,
		Sequence: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantSubject := runevents.SubjectPrefix + payload.RunID + runevents.SubjectSuffix
	if output.Subject != wantSubject || output.EventSequence != 11 || output.EventDuplicate {
		t.Fatalf("output = %+v", output)
	}
	if publisher.keys[0] != payload.RunID+":2" {
		t.Fatalf("publish key = %q", publisher.keys[0])
	}
	if publisher.events[0].Payload != payload ||
		publisher.events[0].EventType != runevents.RunEventTypeStageTransition ||
		publisher.events[0].Timestamp.IsZero() {
		t.Fatalf("published event = %+v", publisher.events[0])
	}
}

func TestPublishRunEventActivityRejectsInvalidInput(t *testing.T) {
	invalidPayload := validStageTransitionPayload()
	invalidPayload.From = "unknown"
	tests := []struct {
		name  string
		input PublishRunEventInput
	}{
		{name: "payload", input: PublishRunEventInput{Payload: invalidPayload}},
		{name: "sequence", input: PublishRunEventInput{Payload: validStageTransitionPayload(), Sequence: -1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			publisher := &recordingPublisher{}
			_, err := NewPublishRunEventActivity(publisher).Execute(context.Background(), test.input)
			requireNonRetryable(t, err, "InvalidInput")
			if len(publisher.events) != 0 {
				t.Fatal("invalid input must not reach the broker")
			}
		})
	}
}

func TestPublishRunEventActivityFailureIsRetryable(t *testing.T) {
	sentinel := errors.New("nats unavailable")
	publisher := &recordingPublisher{err: sentinel}

	_, err := NewPublishRunEventActivity(publisher).Execute(context.Background(), PublishRunEventInput{
		Payload: validStageTransitionPayload(),
	})
	requireRetryable(t, err)
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want %v", err, sentinel)
	}
}

func TestPublishRunEventActivityAllowsNilPublisher(t *testing.T) {
	output, err := NewPublishRunEventActivity(nil).Execute(context.Background(), PublishRunEventInput{
		Payload: validStageTransitionPayload(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.EventSequence != 0 || output.EventDuplicate {
		t.Fatalf("output = %+v", output)
	}
}

// ── UpdateRunOutcome ──────────────────────────────────────────────

func validUpdateRunOutcomeInput() UpdateRunOutcomeInput {
	return UpdateRunOutcomeInput{
		WorkspaceID: uuid.New(),
		RunID:       uuid.New(),
		Outcome:     string(runs.OutcomeCancelled),
	}
}

func TestUpdateRunOutcomeActivityAppliesCancel(t *testing.T) {
	input := validUpdateRunOutcomeInput()
	store := &fakeRunStore{outcomeResult: runs.UpdateRunOutcomeResult{
		RunID:   input.RunID,
		Outcome: runs.OutcomeCancelled,
		Applied: true,
	}}

	output, err := NewUpdateRunOutcomeActivity(store).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if output.RunID != input.RunID.String() || output.Outcome != "cancelled" || !output.Applied {
		t.Fatalf("output = %+v", output)
	}
	if store.outcomeCalls != 1 {
		t.Fatalf("store calls = %d, want 1", store.outcomeCalls)
	}
	if store.lastOutcome.RunID != input.RunID || store.lastOutcome.Outcome != runs.OutcomeCancelled {
		t.Fatalf("params = %+v", store.lastOutcome)
	}
}

func TestUpdateRunOutcomeActivityIdempotentOnClosedRun(t *testing.T) {
	input := validUpdateRunOutcomeInput()
	store := &fakeRunStore{outcomeResult: runs.UpdateRunOutcomeResult{
		RunID:   input.RunID,
		Outcome: runs.OutcomeSucceeded,
		Applied: false,
	}}

	output, err := NewUpdateRunOutcomeActivity(store).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if output.Applied || output.Outcome != "succeeded" {
		t.Fatalf("output = %+v, want Applied=false and the stored terminal outcome", output)
	}
}

func TestUpdateRunOutcomeActivityNotFoundIsNoop(t *testing.T) {
	input := validUpdateRunOutcomeInput()
	store := &fakeRunStore{outcomeErr: runs.ErrNotFound}

	output, err := NewUpdateRunOutcomeActivity(store).Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("a cancel of a missing run must not fail: %v", err)
	}
	if output.Applied {
		t.Fatalf("output = %+v, want Applied=false", output)
	}
}

func TestUpdateRunOutcomeActivityRejectsUnsupportedOutcome(t *testing.T) {
	// "running" is not a terminal outcome and must never be written back.
	for _, outcome := range []string{"", "running", "unknown"} {
		t.Run(outcome, func(t *testing.T) {
			input := validUpdateRunOutcomeInput()
			input.Outcome = outcome
			store := &fakeRunStore{outcomeErr: errors.New("must not be called")}

			_, err := NewUpdateRunOutcomeActivity(store).Execute(context.Background(), input)
			requireNonRetryable(t, err, "InvalidInput")
			if store.outcomeCalls != 0 {
				t.Fatalf("store calls = %d, want 0", store.outcomeCalls)
			}
		})
	}
}

// TestUpdateRunOutcomeActivityAcceptsTerminalOutcomes pins the #190 contract:
// the activity accepts the three terminal outcomes and forwards each of them
// unchanged to the guarded store write.
func TestUpdateRunOutcomeActivityAcceptsTerminalOutcomes(t *testing.T) {
	for _, outcome := range []runs.RunOutcome{
		runs.OutcomeSucceeded, runs.OutcomeFailed, runs.OutcomeCancelled,
	} {
		t.Run(string(outcome), func(t *testing.T) {
			input := validUpdateRunOutcomeInput()
			input.Outcome = string(outcome)
			store := &fakeRunStore{outcomeResult: runs.UpdateRunOutcomeResult{
				RunID:   input.RunID,
				Outcome: outcome,
				Applied: true,
			}}

			output, err := NewUpdateRunOutcomeActivity(store).Execute(context.Background(), input)
			if err != nil {
				t.Fatal(err)
			}
			if output.Outcome != string(outcome) || !output.Applied {
				t.Fatalf("output = %+v, want outcome %q applied", output, outcome)
			}
			if store.outcomeCalls != 1 || store.lastOutcome.Outcome != outcome {
				t.Fatalf("store calls = %d, params = %+v", store.outcomeCalls, store.lastOutcome)
			}
		})
	}
}

func TestUpdateRunOutcomeActivityRejectsMissingIDs(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*UpdateRunOutcomeInput)
	}{
		{name: "workspace", mutate: func(in *UpdateRunOutcomeInput) { in.WorkspaceID = uuid.Nil }},
		{name: "run", mutate: func(in *UpdateRunOutcomeInput) { in.RunID = uuid.Nil }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := validUpdateRunOutcomeInput()
			test.mutate(&input)
			store := &fakeRunStore{outcomeErr: errors.New("must not be called")}

			_, err := NewUpdateRunOutcomeActivity(store).Execute(context.Background(), input)
			requireNonRetryable(t, err, "InvalidInput")
			if store.outcomeCalls != 0 {
				t.Fatalf("store calls = %d, want 0", store.outcomeCalls)
			}
		})
	}
}

func TestUpdateRunOutcomeActivityMapsStoreErrors(t *testing.T) {
	store := &fakeRunStore{outcomeErr: runs.ErrInvalidParams}
	_, err := NewUpdateRunOutcomeActivity(store).Execute(context.Background(), validUpdateRunOutcomeInput())
	requireNonRetryable(t, err, "InvalidInput")

	store = &fakeRunStore{outcomeErr: errors.New("connection reset")}
	_, err = NewUpdateRunOutcomeActivity(store).Execute(context.Background(), validUpdateRunOutcomeInput())
	requireRetryable(t, err)
}
