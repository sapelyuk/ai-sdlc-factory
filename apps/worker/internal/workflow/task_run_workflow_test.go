// Task run status lifecycle tests (issue #212 Part 5).
//
// TaskRunWorkflow is the writer of the task_runs row of its own execution:
// it creates the row at start (pending → running) and closes it terminal
// before returning. These tests pin that lifecycle, the skip-create rule for
// unresolvable identifiers, and the guard contract shared with the stage
// lifecycle of #212 Part 2.
package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"

	workeract "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/agent"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/client"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/handoff"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
)

// fakeTaskRunStore models the task_runs guard of the production store inside a
// Temporal test environment. It records every call and applies the same rules
// as PostgresStore.CreateTaskRun / UpdateTaskRunStatus, reporting the store
// errors the activity mapper turns into non-retryable application errors.
type fakeTaskRunStore struct {
	mu sync.Mutex
	// rows maps the task run id to its stored status.
	rows map[string]string
	// created records every CreateTaskRun call, updated every
	// UpdateTaskRunStatus call, and applied mirrors the Applied flag of every
	// update in call order.
	created []workeract.CreateTaskRunInput
	updated []workeract.UpdateTaskRunStatusInput
	applied []bool
	// updateSawRow records whether the row already existed when the update ran:
	// the workflow must never write a status for a row it did not create.
	updateSawRow []bool
	// createErr is returned by the create (a store rejection, e.g. an unknown
	// agent foreign key).
	createErr error
	// statusOverride inserts the row with a status other than pending, so a
	// test can simulate another writer that already moved it.
	statusOverride string
	// rowMissing makes every update report the row as absent (ErrNotFound).
	rowMissing bool
	// failUpdateAt fails only the Nth update call (1-based, counted across
	// every update call, successful or not); 0 disables the knob.
	// failUpdateErr is the error that call returns and the stored row is
	// left untouched.
	failUpdateAt  int
	failUpdateErr error
	// updateCalls counts every update invocation in call order.
	updateCalls int
}

func newFakeTaskRunStore() *fakeTaskRunStore {
	return &fakeTaskRunStore{rows: map[string]string{}}
}

func (f *fakeTaskRunStore) create(_ context.Context, in workeract.CreateTaskRunInput) (workeract.CreateTaskRunOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, in)
	if f.createErr != nil {
		return workeract.CreateTaskRunOutput{}, f.createErr
	}
	id := in.TaskRunID.String()
	if status, ok := f.rows[id]; ok {
		// Idempotent create: the deterministic ID already has a row.
		return workeract.CreateTaskRunOutput{TaskRunID: id, Status: status, Created: false}, nil
	}
	status := string(runs.TaskStatusPending)
	if f.statusOverride != "" {
		status = f.statusOverride
	}
	f.rows[id] = status
	return workeract.CreateTaskRunOutput{TaskRunID: id, Status: status, Created: true}, nil
}

func (f *fakeTaskRunStore) update(_ context.Context, in workeract.UpdateTaskRunStatusInput) (workeract.UpdateTaskRunStatusOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := in.TaskRunID.String()
	f.updated = append(f.updated, in)
	f.updateCalls++
	current, ok := f.rows[id]
	f.updateSawRow = append(f.updateSawRow, ok)
	if f.failUpdateAt > 0 && f.updateCalls == f.failUpdateAt {
		return workeract.UpdateTaskRunStatusOutput{}, f.failUpdateErr
	}
	if f.rowMissing || !ok {
		err := runs.ErrNotFound
		return workeract.UpdateTaskRunStatusOutput{},
			temporal.NewNonRetryableApplicationError(err.Error(), "NotFound", err)
	}
	if current != in.From {
		if current == in.To {
			// Idempotent replay: the stored status already equals the requested
			// To, so the store reports Applied == false and changes nothing.
			f.applied = append(f.applied, false)
			return workeract.UpdateTaskRunStatusOutput{TaskRunID: id, Status: current, Applied: false}, nil
		}
		conflict := &runs.ConflictError{
			Resource: "task_run",
			ID:       in.TaskRunID,
			From:     in.From,
			To:       in.To,
			Current:  current,
		}
		return workeract.UpdateTaskRunStatusOutput{},
			temporal.NewNonRetryableApplicationError(conflict.Error(), "StatusConflict", conflict)
	}
	f.rows[id] = in.To
	f.applied = append(f.applied, true)
	return workeract.UpdateTaskRunStatusOutput{TaskRunID: id, Status: in.To, Applied: true}, nil
}

func (f *fakeTaskRunStore) status(id uuid.UUID) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rows[id.String()]
}

// TaskRunStatusSuite drives the real TaskRunWorkflow with mocked activities and
// the fake task_runs store.
type TaskRunStatusSuite struct {
	suite.Suite
	testsuite.WorkflowTestSuite
	env         *testsuite.TestWorkflowEnvironment
	store       *fakeTaskRunStore
	auditEvents *mockAuditActivity
	logs        *capturingLogger
	// stepFn scripts the AgentStep activity. Nil fails the test on use.
	stepFn func(agent.StepInput) (*agent.StepResult, error)
	// steps counts the AgentStep invocations.
	steps int
}

func TestTaskRunStatusSuite(t *testing.T) {
	suite.Run(t, new(TaskRunStatusSuite))
}

func (s *TaskRunStatusSuite) SetupTest() {
	s.logs = &capturingLogger{}
	s.SetLogger(s.logs)
	s.resetEnv()
}

func (s *TaskRunStatusSuite) resetEnv() {
	s.env = s.NewTestWorkflowEnvironment()
	s.store = newFakeTaskRunStore()
	s.auditEvents = &mockAuditActivity{}
	s.stepFn = nil
	s.steps = 0

	s.env.RegisterActivityWithOptions(s.auditEvents.Execute, activity.RegisterOptions{
		Name: AuditRecordActivityName,
	})
	s.env.RegisterActivityWithOptions(func(_ context.Context, in agent.StepInput) (*agent.StepResult, error) {
		s.steps++
		if s.stepFn == nil {
			return nil, errors.New("TaskRunStatusSuite: stepFn must be scripted")
		}
		return s.stepFn(in)
	}, activity.RegisterOptions{Name: AgentStepActivityName})
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.CreateTaskRunInput) (workeract.CreateTaskRunOutput, error) {
		return s.store.create(context.Background(), in)
	}, activity.RegisterOptions{Name: CreateTaskRunActivityName})
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.UpdateTaskRunStatusInput) (workeract.UpdateTaskRunStatusOutput, error) {
		return s.store.update(context.Background(), in)
	}, activity.RegisterOptions{Name: UpdateTaskRunStatusActivityName})
	s.env.RegisterWorkflow(TaskRunWorkflow)
}

// taskRunStatusWorkspace is the tenant of the task lifecycle tests.
var taskRunStatusWorkspace = uuid.MustParse("11111111-1111-4111-8111-111111111111")

// The identifiers of a fully resolvable task run input.
var (
	taskRunStatusTaskRun = uuid.MustParse("44444444-4444-4444-8444-444444444444")
	taskRunStatusStage   = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	taskRunStatusAgent   = uuid.MustParse("33333333-3333-4333-8333-333333333333")
)

// taskInput is a fully resolvable input: every identifier is a UUID, so the row
// is created.
func taskInput() TaskRunInput {
	return TaskRunInput{
		TaskRunID:         taskRunStatusTaskRun.String(),
		WorkspaceID:       taskRunStatusWorkspace,
		StageRunID:        taskRunStatusStage.String(),
		AgentID:           taskRunStatusAgent.String(),
		Profile:           "code-fast",
		TaskDescription:   "implement the feature",
		DefaultMaxCostUSD: 3.0,
		DefaultMaxSteps:   10,
	}
}

func (s *TaskRunStatusSuite) runTask(input TaskRunInput) (*TaskRunResult, error) {
	s.env.ExecuteWorkflow(TaskRunWorkflow, input)
	s.True(s.env.IsWorkflowCompleted())
	var result *TaskRunResult
	if err := s.env.GetWorkflowResult(&result); err != nil {
		return nil, err
	}
	return result, nil
}

// handoffStep returns a step result that ends the ReAct loop with a package.
func handoffStep() func(agent.StepInput) (*agent.StepResult, error) {
	return func(agent.StepInput) (*agent.StepResult, error) {
		return &agent.StepResult{
			Usage: client.LLMUsage{TotalCostUSD: 0.01},
			Handoff: &handoff.HandoffPackage{
				Goal:                 "done",
				ContextRefs:          []string{"sem://p/1"},
				AcceptanceCriteria:   []string{"ok"},
				ExpectedOutputSchema: json.RawMessage(`{"type":"object"}`),
			},
		}, nil
	}
}

// TestTaskRunStatus_CreatesRowAndClosesCompleted pins the happy lifecycle: the
// row is created with the propagated identifiers, moves pending → running
// before the first agent step, and closes completed when the run succeeds.
func (s *TaskRunStatusSuite) TestTaskRunStatus_CreatesRowAndClosesCompleted() {
	s.stepFn = handoffStep()
	input := taskInput()

	result, err := s.runTask(input)
	s.NoError(err)
	s.Require().NotNil(result)
	s.NotNil(result.Handoff)

	// One create, bound to the propagated stage run and the resolved agent.
	s.Require().Len(s.store.created, 1)
	create := s.store.created[0]
	s.Equal(input.WorkspaceID, create.WorkspaceID)
	s.Equal(uuid.MustParse(input.TaskRunID), create.TaskRunID)
	s.Equal(uuid.MustParse(input.StageRunID), create.StageRunID)
	s.Equal(uuid.MustParse(input.AgentID), create.AgentID)
	s.Equal("implement the feature", create.Name)

	// pending → running, then running → completed, both applied.
	s.Require().Len(s.store.updated, 2)
	s.Require().Len(s.store.applied, 2)
	s.Equal(string(runs.TaskStatusPending), s.store.updated[0].From)
	s.Equal(string(runs.TaskStatusRunning), s.store.updated[0].To)
	s.True(s.store.applied[0])
	s.Equal(string(runs.TaskStatusRunning), s.store.updated[1].From)
	s.Equal(string(runs.TaskStatusCompleted), s.store.updated[1].To)
	s.True(s.store.applied[1])
	s.Equal(string(runs.TaskStatusCompleted), s.store.status(uuid.MustParse(input.TaskRunID)))

	// No status is ever written for a row that does not exist yet.
	for i, saw := range s.store.updateSawRow {
		s.Truef(saw, "status update %d must target an already-created row", i)
	}
	s.Equal(1, s.steps, "the ReAct loop must run exactly once")
}

// TestTaskRunStatus_BudgetAbortClosesFailed pins the task-level budget abort:
// the row closes failed and the workflow still returns the budget error.
func (s *TaskRunStatusSuite) TestTaskRunStatus_BudgetAbortClosesFailed() {
	s.stepFn = func(agent.StepInput) (*agent.StepResult, error) {
		return &agent.StepResult{BudgetExceeded: true, BudgetExceededReason: "max_cost_usd"}, nil
	}
	input := taskInput()

	_, err := s.runTask(input)
	s.Require().Error(err)
	s.Contains(err.Error(), "budget exceeded")

	s.Require().Len(s.store.updated, 2)
	s.Equal(string(runs.TaskStatusRunning), s.store.updated[1].From)
	s.Equal(string(runs.TaskStatusFailed), s.store.updated[1].To)
	s.True(s.store.applied[1])
	s.Equal(string(runs.TaskStatusFailed), s.store.status(uuid.MustParse(input.TaskRunID)))
}

// TestTaskRunStatus_StepFailureClosesFailed pins the agent step failure path:
// the row closes failed instead of staying running.
func (s *TaskRunStatusSuite) TestTaskRunStatus_StepFailureClosesFailed() {
	s.stepFn = func(agent.StepInput) (*agent.StepResult, error) {
		return nil, errors.New("llm gateway unavailable")
	}
	input := taskInput()

	_, err := s.runTask(input)
	s.Require().Error(err)
	s.Contains(err.Error(), "agent step 0")

	s.Require().Len(s.store.updated, 2)
	s.Equal(string(runs.TaskStatusFailed), s.store.updated[1].To)
	s.Equal(string(runs.TaskStatusFailed), s.store.status(uuid.MustParse(input.TaskRunID)))
}

// panicOnActivity installs the shared panic interceptor on the test
// environment: the first scheduling of the named activity panics inside the
// workflow coroutine (same mechanism as the RunWorkflowSuite panic tests).
func (s *TaskRunStatusSuite) panicOnActivity(activityName string, value any) {
	s.env.SetWorkerOptions(worker.Options{
		Interceptors: []interceptor.WorkerInterceptor{
			&panicOnActivityInterceptor{activityName: activityName, value: value},
		},
	})
}

// TestTaskRunStatus_PanicClosesFailed pins the panic path of the deferred
// terminal write: a panic inside the workflow body (the first agent step
// panics) unwinds with err == nil and result == nil, so the row must close
// failed — never completed — and the workflow must still fail with the panic
// value. The status writes are deterministic across executions, mirroring the
// RunWorkflowSuite panic precedent (#198).
func (s *TaskRunStatusSuite) TestTaskRunStatus_PanicClosesFailed() {
	panicValue := errors.New("boom: workflow body panic")

	runOnce := func() []workeract.UpdateTaskRunStatusInput {
		s.resetEnv()
		s.panicOnActivity(AgentStepActivityName, panicValue)
		input := taskInput()

		_, err := s.runTask(input)
		s.Require().Error(err, "the re-panic must fail the workflow")
		s.Contains(err.Error(), panicValue.Error(),
			"the panic value must be re-panicked unchanged")
		s.False(temporal.IsCanceledError(err), "a panic is not a cancellation")

		// The defer closes the row failed: the panic unwound without a
		// result, so 'completed' must never be written.
		s.Require().Len(s.store.updated, 2)
		s.Equal(string(runs.TaskStatusRunning), s.store.updated[1].From)
		s.Equal(string(runs.TaskStatusFailed), s.store.updated[1].To)
		s.True(s.store.applied[1])
		s.Equal(string(runs.TaskStatusFailed), s.store.status(uuid.MustParse(input.TaskRunID)))
		return append([]workeract.UpdateTaskRunStatusInput(nil), s.store.updated...)
	}

	firstUpdates := runOnce()
	secondUpdates := runOnce()

	s.Equal(firstUpdates, secondUpdates,
		"the task status writes must be identical across executions")
}

// TestTaskRunStatus_MaxStepsClosesFailed pins the "no handoff" exit: exhausting
// the step budget is a failure of the run and closes the row failed.
func (s *TaskRunStatusSuite) TestTaskRunStatus_MaxStepsClosesFailed() {
	s.stepFn = func(agent.StepInput) (*agent.StepResult, error) {
		return &agent.StepResult{Usage: client.LLMUsage{TotalCostUSD: 0.01}}, nil
	}
	input := taskInput()
	input.DefaultMaxSteps = 2

	_, err := s.runTask(input)
	s.Require().Error(err)
	s.Contains(err.Error(), "max steps")
	s.Equal(string(runs.TaskStatusFailed), s.store.status(uuid.MustParse(input.TaskRunID)))
}

// TestTaskRunStatus_RejectedHandoffClosesCompleted pins the receiver path: a
// returned package is a completed execution (the workflow produced a result
// without an error) and task_runs has no rejected status.
func (s *TaskRunStatusSuite) TestTaskRunStatus_RejectedHandoffClosesCompleted() {
	s.stepFn = func(agent.StepInput) (*agent.StepResult, error) {
		return &agent.StepResult{RejectedMissing: []string{"goal"}}, nil
	}
	input := taskInput()
	input.IncomingHandoff = &handoff.HandoffPackage{
		ContextRefs: []string{"sem://p/1"},
		Metadata:    &handoff.HandoffMetadata{SourceAgentID: "agent-pm"},
	}

	result, err := s.runTask(input)
	s.NoError(err)
	s.Require().NotNil(result)
	s.True(result.Rejected)
	s.Equal(string(runs.TaskStatusCompleted), s.store.status(uuid.MustParse(input.TaskRunID)))
}

// TestTaskRunStatus_UnresolvableIdentifiersSkipCreate covers the skip-create
// rule: an identifier that is not a UUID (or resolves to Nil) must never be
// fabricated. The workflow logs it at info, writes nothing and succeeds.
func (s *TaskRunStatusSuite) TestTaskRunStatus_UnresolvableIdentifiersSkipCreate() {
	tests := []struct {
		name   string
		mutate func(*TaskRunInput)
	}{
		{name: "agent is not a uuid", mutate: func(in *TaskRunInput) { in.AgentID = "agent-dev" }},
		{name: "agent is empty", mutate: func(in *TaskRunInput) { in.AgentID = "" }},
		{name: "stage run is empty", mutate: func(in *TaskRunInput) { in.StageRunID = "" }},
		{name: "stage run is not a uuid", mutate: func(in *TaskRunInput) { in.StageRunID = "stage-1" }},
		{name: "task run is not a uuid", mutate: func(in *TaskRunInput) { in.TaskRunID = "task-run-1" }},
		{name: "task run is nil uuid", mutate: func(in *TaskRunInput) {
			in.TaskRunID = uuid.Nil.String()
		}},
	}
	for _, test := range tests {
		s.Run(test.name, func() {
			s.resetEnv()
			s.stepFn = handoffStep()
			input := taskInput()
			test.mutate(&input)

			result, err := s.runTask(input)
			s.NoError(err, "an unresolvable identifier must not fail the workflow")
			s.Require().NotNil(result)
			s.NotNil(result.Handoff)
			s.Empty(s.store.created, "no task_runs row may be created")
			s.Empty(s.store.updated, "no task status may be written")
			s.True(s.logs.has("info", "task run row not created"),
				"the skipped create must be logged at info")
			s.Equal(1, s.steps, "the agent loop must still run")
		})
	}
}

// TestTaskRunStatus_StatusConflictFailsWorkflow pins the guard contract: a
// stored status that is neither From nor To is an invariant violation
// (StatusConflict, non-retryable) and fails the workflow instead of being
// swallowed.
func (s *TaskRunStatusSuite) TestTaskRunStatus_StatusConflictFailsWorkflow() {
	s.stepFn = handoffStep()
	// Another writer already closed the row before pending → running lands.
	s.store.statusOverride = string(runs.TaskStatusCompleted)
	input := taskInput()

	_, err := s.runTask(input)
	s.Require().Error(err)
	s.Contains(err.Error(), "task run: pending -> running")
	requireNonRetryableWorkflowError(s.T(), err, "StatusConflict")
	s.Equal(string(runs.TaskStatusCompleted), s.store.status(uuid.MustParse(input.TaskRunID)),
		"the conflicting write must not overwrite the stored status")
	s.Equal(0, s.steps, "the run must fail before the agent loop starts")
}

// TestTaskRunStatus_TerminalWriteConflictFailsSuccessfulRun pins the deferred
// terminal write on a successful run: when the guard rejects running →
// completed, the workflow fails with the wrapped write error and the stored
// status is not overwritten.
func (s *TaskRunStatusSuite) TestTaskRunStatus_TerminalWriteConflictFailsSuccessfulRun() {
	s.stepFn = handoffStep()
	conflict := &runs.ConflictError{
		Resource: "task_run",
		ID:       taskRunStatusTaskRun,
		From:     string(runs.TaskStatusRunning),
		To:       string(runs.TaskStatusCompleted),
		Current:  string(runs.TaskStatusRunning),
	}
	// Call 1 is pending → running; call 2 is the terminal write.
	s.store.failUpdateAt = 2
	s.store.failUpdateErr = temporal.NewNonRetryableApplicationError(
		conflict.Error(), "StatusConflict", conflict)
	input := taskInput()

	_, err := s.runTask(input)
	s.Require().Error(err)
	s.Contains(err.Error(), "task run: running -> completed")
	requireNonRetryableWorkflowError(s.T(), err, "StatusConflict")
	s.Equal(string(runs.TaskStatusRunning), s.store.status(uuid.MustParse(input.TaskRunID)),
		"the conflicting terminal write must not overwrite the stored status")
	s.Require().Len(s.store.updated, 2)
	s.Equal(string(runs.TaskStatusCompleted), s.store.updated[1].To)
}

// TestTaskRunStatus_TerminalWriteFailureKeepsOriginalError pins the error
// precedence of the deferred terminal write: when the run already failed, a
// terminal write failure is logged at error and never masks the original run
// error.
func (s *TaskRunStatusSuite) TestTaskRunStatus_TerminalWriteFailureKeepsOriginalError() {
	s.stepFn = func(agent.StepInput) (*agent.StepResult, error) {
		return nil, errors.New("llm gateway unavailable")
	}
	conflict := &runs.ConflictError{
		Resource: "task_run",
		ID:       taskRunStatusTaskRun,
		From:     string(runs.TaskStatusRunning),
		To:       string(runs.TaskStatusFailed),
		Current:  string(runs.TaskStatusRunning),
	}
	// Call 1 is pending → running; call 2 is the terminal write.
	s.store.failUpdateAt = 2
	s.store.failUpdateErr = temporal.NewNonRetryableApplicationError(
		conflict.Error(), "StatusConflict", conflict)
	input := taskInput()

	_, err := s.runTask(input)
	s.Require().Error(err)
	s.Contains(err.Error(), "agent step 0")
	s.Contains(err.Error(), "llm gateway unavailable")
	s.NotContains(err.Error(), "task run: running -> failed",
		"the write failure must not mask the original run error")
	s.True(s.logs.has("error", "task run status write failed"),
		"the terminal write failure must be logged at error")
	s.Equal(string(runs.TaskStatusRunning), s.store.status(uuid.MustParse(input.TaskRunID)),
		"the conflicting terminal write must not overwrite the stored status")
	s.Require().Len(s.store.updated, 2)
	s.Equal(string(runs.TaskStatusFailed), s.store.updated[1].To)
}

// TestTaskRunStatus_RowMissingFailsWorkflow pins the NotFound branch: a status
// write for an absent row is non-retryable and fails the workflow.
func (s *TaskRunStatusSuite) TestTaskRunStatus_RowMissingFailsWorkflow() {
	s.stepFn = handoffStep()
	s.store.rowMissing = true
	input := taskInput()

	_, err := s.runTask(input)
	s.Require().Error(err)
	s.Contains(err.Error(), "task run: pending -> running")
	requireNonRetryableWorkflowError(s.T(), err, "NotFound")
	s.Equal(0, s.steps, "the run must fail before the agent loop starts")
}

// TestTaskRunStatus_CreateRejectionFailsWorkflow pins the other side of the
// skip-create rule: once the identifiers resolve, a store rejection (an unknown
// agent foreign key) is a real invariant violation and fails the workflow.
func (s *TaskRunStatusSuite) TestTaskRunStatus_CreateRejectionFailsWorkflow() {
	s.stepFn = handoffStep()
	s.store.createErr = errors.New("runs: create task run: foreign key violation")
	input := taskInput()

	_, err := s.runTask(input)
	s.Require().Error(err)
	s.Contains(err.Error(), "task run: create")
	s.Empty(s.store.updated, "no status may be written when the create was rejected")
	s.Equal(0, s.steps, "the run must fail before the agent loop starts")
}

// TestTaskRunStatus_IdempotentReplayIsLoggedNotFailed pins the Applied == false
// branch: when the stored status already equals the requested To the write is
// idempotent, logged at info and never a failure.
func (s *TaskRunStatusSuite) TestTaskRunStatus_IdempotentReplayIsLoggedNotFailed() {
	s.stepFn = handoffStep()
	// The row is already running when pending → running lands: the guard
	// reports Applied == false with the stored value.
	s.store.statusOverride = string(runs.TaskStatusRunning)
	input := taskInput()

	result, err := s.runTask(input)
	s.NoError(err, "an idempotent replay (Applied == false, stored == To) must never fail the workflow")
	s.Require().NotNil(result)
	s.True(s.logs.has("info", "task run status not applied"),
		"the idempotent replay must be logged at info")

	s.Require().Len(s.store.updated, 2)
	s.Require().Len(s.store.applied, 2)
	s.False(s.store.applied[0], "the replayed pending → running must report Applied == false")
	s.True(s.store.applied[1], "running → completed must still apply")
	s.Equal(string(runs.TaskStatusCompleted), s.store.status(uuid.MustParse(input.TaskRunID)))
}

// TestTaskRunStatus_KillLeavesTheRowUntouched pins the child boundary of the
// cancellation path: the child does not terminalize its own row on cancel; the
// run-level cleanup (#212 Part 6) closes rows left running by a kill.
func (s *TaskRunStatusSuite) TestTaskRunStatus_KillLeavesTheRowUntouched() {
	release := make(chan struct{})
	defer close(release)
	started := make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	var once sync.Once
	s.stepFn = func(agent.StepInput) (*agent.StepResult, error) {
		once.Do(func() { close(started) })
		<-release
		return &agent.StepResult{}, nil
	}
	input := taskInput()

	// The kill lands while the run is blocked in the agent step, so the row is
	// already created and running when the cancellation arrives. The cancel is
	// issued from a goroutine: a delayed callback of the test environment runs
	// with the environment locker held, so it must never block waiting for the
	// activity to start.
	go func() {
		select {
		case <-started:
			s.env.CancelWorkflow()
		case <-stop:
		}
	}()

	s.env.ExecuteWorkflow(TaskRunWorkflow, input)
	s.True(s.env.IsWorkflowCompleted())
	s.True(temporal.IsCanceledError(s.env.GetWorkflowError()),
		"the workflow must complete as canceled, got %v", s.env.GetWorkflowError())

	// The row was created and moved to running; the kill writes no terminal
	// status and logs no status-write failure.
	s.Require().Len(s.taskStoreCreated(), 1)
	s.Equal(string(runs.TaskStatusRunning), s.store.status(uuid.MustParse(input.TaskRunID)))
	s.Len(s.store.updated, 1, "the kill must not schedule a terminal status write")
	s.False(s.logs.has("error", "task run status write failed"),
		"a canceled run must not report a status write failure")
}

// taskStoreCreated returns the recorded creates of the suite store.
func (s *TaskRunStatusSuite) taskStoreCreated() []workeract.CreateTaskRunInput {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	return append([]workeract.CreateTaskRunInput(nil), s.store.created...)
}

// TestTaskRunStatus_ReplayDeterminism pins that the lifecycle writes are
// deterministic: two fresh executions with the same input schedule the same
// activity calls with identical inputs.
func (s *TaskRunStatusSuite) TestTaskRunStatus_ReplayDeterminism() {
	runOnce := func() ([]workeract.CreateTaskRunInput, []workeract.UpdateTaskRunStatusInput) {
		s.resetEnv()
		s.stepFn = handoffStep()
		input := taskInput()
		result, err := s.runTask(input)
		s.Require().NoError(err)
		s.Require().NotNil(result)
		return append([]workeract.CreateTaskRunInput(nil), s.store.created...),
			append([]workeract.UpdateTaskRunStatusInput(nil), s.store.updated...)
	}

	firstCreate, firstUpdates := runOnce()
	secondCreate, secondUpdates := runOnce()

	s.Require().Len(firstCreate, 1)
	s.Equal(firstCreate, secondCreate, "the task run create must be identical across executions")
	s.Equal(firstUpdates, secondUpdates, "the task status writes must be identical across executions")
	for _, c := range firstCreate {
		s.NotEqual(uuid.Nil, c.TaskRunID, "task_run_id must be deterministic")
		s.NotEqual(uuid.Nil, c.StageRunID, "stage_run_id must be deterministic")
	}
}

// requireNonRetryableWorkflowError asserts that a workflow failure carries a
// non-retryable application error of the wanted type.
//
// errors.As is not enough here: TaskRunWorkflow wraps the activity error before
// returning it, and the test environment converts that wrapper into an
// application error of type "wrapError", which stops the errors.As walk. The
// assertion therefore checks the rendered failure chain, where every nested
// application error carries its own "(type: ..., retryable: ...)" marker.
func requireNonRetryableWorkflowError(t *testing.T, err error, wantType string) {
	t.Helper()
	marker := "(type: " + wantType + ", retryable: false)"
	if !strings.Contains(err.Error(), marker) {
		t.Fatalf("error = %v, want a non-retryable application error %q", err, wantType)
	}
}

// TestTaskRunName pins the label derivation of the created row: the description
// wins, the task id is the fallback, and the value never exceeds the column
// limit or is blank.
func TestTaskRunName(t *testing.T) {
	tests := []struct {
		name  string
		input TaskRunInput
		want  string
	}{
		{name: "description", input: TaskRunInput{TaskDescription: "implement auth"}, want: "implement auth"},
		{name: "description is trimmed", input: TaskRunInput{TaskDescription: "  implement auth  "}, want: "implement auth"},
		{name: "blank description falls back to the task id",
			input: TaskRunInput{TaskDescription: "   ", TaskID: "task-42"}, want: "task-42"},
		{name: "no description and no task id",
			input: TaskRunInput{}, want: "task run"},
		{name: "long description is truncated to the column limit",
			input: TaskRunInput{TaskDescription: strings.Repeat("x", 300)},
			want:  strings.Repeat("x", taskRunNameMaxLen)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := taskRunName(test.input); got != test.want {
				t.Fatalf("taskRunName() = %q, want %q", got, test.want)
			}
		})
	}
}
