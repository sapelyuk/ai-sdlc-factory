package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	workeract "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/agent"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/audit"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/client"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/gates"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/handoff"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/statemachine"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// fullContractPath resolves the canonical SDLC contract file from the repo root.
func fullContractPath() string {
	_, thisFile, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", "..", ".."))
	return filepath.Join(root, "packages", "contracts", "state-machine", "sdlc_transitions.json")
}

// minimalContract is a small contract for fast unit tests (AC1 path).
const minimalContract = `{
	"version": "1.0",
	"states": [
		{"id": "idea", "label": "Idea", "worker": "agent"},
		{"id": "research", "label": "Research", "worker": "agent"},
		{"id": "requirements", "label": "Requirements", "worker": "agent"},
		{"id": "requirements_review", "label": "RequirementsReview", "worker": "human"},
		{"id": "design", "label": "Design", "worker": "agent"}
	],
	"transitions": [
		{"id": "3.1", "from": "idea", "to": "research", "initiator": "run_workflow", "gate": null, "condition": "captured", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}},
		{"id": "3.2", "from": "research", "to": "requirements", "initiator": "run_workflow", "gate": null, "condition": "findings", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}},
		{"id": "3.3", "from": "requirements", "to": "requirements_review", "initiator": "run_workflow", "gate": null, "condition": "prd", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}},
		{"id": "3.4", "from": "requirements_review", "to": "design", "initiator": "human_approval", "gate": "requirements_approved", "condition": "approved", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}}
	]
}`

type RunWorkflowSuite struct {
	suite.Suite
	testsuite.WorkflowTestSuite
	env               *testsuite.TestWorkflowEnvironment
	auditEvents       *mockAuditActivity
	contractJSON      []byte
	contractErr       error
	createRunOut      workeract.CreateRunOutput
	createRunIn       workeract.CreateRunInput
	createRunErr      error
	updateCalls       []workeract.UpdateRunStatusInput
	updateErrOnFirst  bool
	updateErrCount    int
	updateConflictAll bool
	updateHardErr     error
	getRunErr         error
	createStageErr    error
	childErr          error
	childErrFrom      int
	gateErr           error
	getRunStatus      string
	gateApproved      bool
	gateReason        string
	childInputs       []TaskRunInput
	childIDs          []string
	stageRunCalls     []workeract.CreateStageRunInput
	stageRunIDs       map[string]string
	// Stage status lifecycle (#212 Part 2): the fake models the store guard
	// (pending/running/terminal per stage id), records every update call and
	// whether the target stage row already existed when the update ran.
	stageStatusCalls         []workeract.UpdateStageRunStatusInput
	stageStatusApplied       []bool
	stageStatuses            map[string]string
	stageRunIDSet            map[string]bool
	stageStatusCreatedBefore []bool
	// Task run lifecycle (#212 Part 5): the fake task_runs store the child
	// TaskRunWorkflow writes through when realChild is set. The fake models the
	// store guard exactly like the stage fake above.
	taskStore    *fakeTaskRunStore
	outcomeCalls []workeract.UpdateRunOutcomeInput
	// Outcome write control (#190): outcomeApplied models the store guard
	// (false = the run is already closed, Applied == false), outcomeStored is
	// the terminal outcome the guard reports back, and the failure knob
	// injects transient database errors so the activity retry policy is
	// exercised.
	outcomeApplied   bool
	outcomeStored    string
	outcomeFailFirst int
	outcomeAttempts  int
	cleanupCalls     []runs.CleanupRunParams
	cleanupApplied   bool
	cleanupFailFirst int
	cleanupAttempts  int
	// realChild makes the registered TaskRunWorkflow child delegate to the
	// real TaskRunWorkflow so the production agent path (limits, budget code,
	// ReAct loop) is exercised instead of the hand-crafted mock (issue #197).
	realChild bool
	// childResults scripts the TaskRunResult returned by the mock child, in
	// call order (issue #197, PR B). Empty keeps the default result; the last
	// entry repeats for later calls.
	childResults []*TaskRunResult
	// dayCheckOut / dayCheckErr script the BudgetDailyCheck mock and
	// dayCheckCalls counts its invocations (issue #197, PR B).
	dayCheckOut   *workeract.BudgetDailyCheckOutput
	dayCheckErr   error
	dayCheckCalls int
	logs          *capturingLogger
}

// capturingLogger records the workflow log records so a test can assert that a
// guard rejection is logged instead of failing the run.
type capturingLogger struct {
	mu      sync.Mutex
	records []logRecord
}

type logRecord struct {
	level string
	msg   string
}

func (l *capturingLogger) add(level, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, logRecord{level: level, msg: msg})
}

func (l *capturingLogger) Debug(msg string, _ ...any) { l.add("debug", msg) }
func (l *capturingLogger) Info(msg string, _ ...any)  { l.add("info", msg) }
func (l *capturingLogger) Warn(msg string, _ ...any)  { l.add("warn", msg) }
func (l *capturingLogger) Error(msg string, _ ...any) { l.add("error", msg) }

// has reports whether a record with the given level and message was logged.
func (l *capturingLogger) has(level, msg string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.records {
		if r.level == level && r.msg == msg {
			return true
		}
	}
	return false
}

var _ log.Logger = (*capturingLogger)(nil)

func TestRunWorkflowSuite(t *testing.T) {
	suite.Run(t, new(RunWorkflowSuite))
}

// TestAgentStatesInvariant pins the contract-derived agent-state set against
// an explicitly enumerated list. The contract worker field is the single source
// of truth, so widening the set (or renaming a status) must turn into a failing
// test here rather than a silent behaviour change.
func TestAgentStatesInvariant(t *testing.T) {
	data, err := os.ReadFile(fullContractPath())
	if err != nil {
		t.Fatalf("read contract: %v", err)
	}
	contract, err := statemachine.Parse(data)
	if err != nil {
		t.Fatalf("parse contract: %v", err)
	}
	got := make(map[string]bool)
	for _, s := range contract.States {
		if contract.IsAgentState(s.ID) {
			got[s.ID] = true
		}
	}
	want := map[string]bool{
		"idea": true, "research": true, "requirements": true, "design": true,
		"architecture": true, "planning": true, "in_dev": true,
		"code_review": true, "qa": true,
	}
	if len(got) != len(want) {
		t.Errorf("contract agent states has %d entries, want %d: %v", len(got), len(want), got)
	}
	for k := range want {
		if !got[k] {
			t.Errorf("contract agent states must contain %q", k)
		}
	}
	for k := range got {
		if !want[k] {
			t.Errorf("contract agent states must not contain %q", k)
		}
	}
}

// TestWorkerClassificationDrivesAgentChildSpawn proves the spawn decision comes
// from the contract worker field, not from the transition initiator: a
// run_workflow transition out of a human state spawns no agent child.
func (s *RunWorkflowSuite) TestWorkerClassificationDrivesAgentChildSpawn() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"requirements_review","worker":"human"},{"id":"design","worker":"agent"}],
		"transitions":[{"id":"3.4","from":"requirements_review","to":"design","initiator":"run_workflow","gate":null,"condition":"approved","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}]
	}`)
	s.createRunOut.Status = "requirements_review"

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    outcomeWorkspace,
		IdempotencyKey: "worker-classification-spawn-1",
		Name:           "worker classification drives spawn",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("design", result.Status)
	s.Empty(s.childInputs, "a human-worker state must not spawn an agent child")
}

func (s *RunWorkflowSuite) SetupTest() {
	s.logs = &capturingLogger{}
	s.SetLogger(s.logs)
	s.resetEnv()
}

// resetEnv creates a fresh Temporal test environment and resets the mock
// state. The test environment executes a single workflow per instance, so a
// test that drives two workflows calls this between them.
func (s *RunWorkflowSuite) resetEnv() {
	s.env = s.NewTestWorkflowEnvironment()
	s.auditEvents = &mockAuditActivity{}
	s.contractJSON = []byte(minimalContract)
	s.contractErr = nil
	s.updateCalls = nil
	// The CreateRun mock derives RunID with runs.RunID (the store formula) so
	// it matches the workflow's fallback; a test that needs a specific id sets
	// createRunOut.RunID explicitly.
	s.createRunOut = workeract.CreateRunOutput{
		Status: "idea",
	}
	s.createRunErr = nil
	s.getRunStatus = "design"
	s.gateApproved = true
	s.updateErrOnFirst = false
	s.updateErrCount = 0
	s.updateConflictAll = false
	s.updateHardErr = nil
	s.getRunErr = nil
	s.createStageErr = nil
	s.childErr = nil
	s.childErrFrom = 0
	s.gateErr = nil
	s.childInputs = nil
	s.childIDs = nil
	s.stageRunCalls = nil
	s.stageRunIDs = map[string]string{}
	s.stageStatusCalls = nil
	s.stageStatusApplied = nil
	s.stageStatuses = map[string]string{}
	s.stageRunIDSet = map[string]bool{}
	s.stageStatusCreatedBefore = nil
	s.taskStore = newFakeTaskRunStore()
	s.outcomeCalls = nil
	s.outcomeApplied = true
	s.outcomeStored = ""
	s.outcomeFailFirst = 0
	s.outcomeAttempts = 0
	s.cleanupCalls = nil
	s.cleanupApplied = true
	s.cleanupFailFirst = 0
	s.cleanupAttempts = 0
	s.realChild = false
	s.childResults = nil
	s.dayCheckOut = nil
	s.dayCheckErr = nil
	s.dayCheckCalls = 0

	s.registerActivities()
	s.registerChildWorkflow()
	s.env.RegisterWorkflow(RunWorkflow)
}

func (s *RunWorkflowSuite) registerChildWorkflow() {
	s.env.RegisterWorkflowWithOptions(func(ctx workflow.Context, in TaskRunInput) (*TaskRunResult, error) {
		if s.realChild {
			// Delegate to the real TaskRunWorkflow so the production agent
			// path (limit resolution, budget code, ReAct loop) is exercised.
			// The limits come from the workflow input alone (issue #197).
			return TaskRunWorkflow(ctx, in)
		}
		// childErrFrom is the 1-based child call at which the child starts
		// failing (0 disables the failure), so a test can fail the rework child
		// while the per-state children succeed.
		if s.childErr != nil && s.childErrFrom > 0 && len(s.childInputs)+1 >= s.childErrFrom {
			return nil, s.childErr
		}
		s.childInputs = append(s.childInputs, in)
		s.childIDs = append(s.childIDs, workflow.GetInfo(ctx).WorkflowExecution.ID)
		if len(s.childResults) > 0 {
			idx := len(s.childInputs) - 1
			if idx >= len(s.childResults) {
				idx = len(s.childResults) - 1
			}
			return s.childResults[idx], nil
		}
		return &TaskRunResult{
			Handoff: &handoff.HandoffPackage{
				Goal:                 "done",
				ContextRefs:          []string{"sem://p/1"},
				AcceptanceCriteria:   []string{"ok"},
				ExpectedOutputSchema: json.RawMessage(`{"type":"object"}`),
				Metadata:             &handoff.HandoffMetadata{SourceAgentID: "agent-1"},
			},
		}, nil
	}, workflow.RegisterOptions{Name: "TaskRunWorkflow"})
}

func (s *RunWorkflowSuite) registerActivities() {
	s.env.RegisterActivityWithOptions(s.auditEvents.Execute, activity.RegisterOptions{
		Name: AuditRecordActivityName,
	})
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.LoadSDLCContractInput) (workeract.LoadSDLCContractOutput, error) {
		if s.contractErr != nil {
			return workeract.LoadSDLCContractOutput{}, s.contractErr
		}
		return workeract.LoadSDLCContractOutput{ContractJSON: s.contractJSON}, nil
	}, activity.RegisterOptions{Name: LoadSDLCContractActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.CreateRunInput) (workeract.CreateRunOutput, error) {
		if s.createRunErr != nil {
			return workeract.CreateRunOutput{}, s.createRunErr
		}
		s.createRunIn = in
		out := s.createRunOut
		if out.RunID == "" {
			out.RunID = runs.RunID(in.WorkspaceID, in.IdempotencyKey).String()
		}
		if out.Status == "" {
			out.Status = "idea"
		}
		out.SpecsPinned = len(in.SpecsSnapshot) > 0
		return out, nil
	}, activity.RegisterOptions{Name: CreateRunActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.CreateStageRunInput) (workeract.CreateStageRunOutput, error) {
		if s.createStageErr != nil {
			return workeract.CreateStageRunOutput{}, s.createStageErr
		}
		s.stageRunCalls = append(s.stageRunCalls, in)
		key := fmt.Sprintf("stagerun:%s", in.IdempotencyKey)
		id := uuid.NewSHA1(uuid.NameSpaceURL, []byte(key)).String()
		s.stageRunIDs[in.IdempotencyKey] = id
		s.stageRunIDSet[id] = true
		// Idempotent create: a repeated ensureStageRun for the same key returns
		// the existing row without resetting its status.
		status, ok := s.stageStatuses[id]
		if !ok {
			status = string(runs.StageStatusPending)
			s.stageStatuses[id] = status
		}
		return workeract.CreateStageRunOutput{
			StageRunID: id,
			Status:     status,
			Created:    !ok,
		}, nil
	}, activity.RegisterOptions{Name: CreateStageRunActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.UpdateStageRunStatusInput) (workeract.UpdateStageRunStatusOutput, error) {
		s.stageStatusCalls = append(s.stageStatusCalls, in)
		id := in.StageRunID.String()
		s.stageStatusCreatedBefore = append(s.stageStatusCreatedBefore, s.stageRunIDSet[id])
		current, ok := s.stageStatuses[id]
		if !ok {
			// Row missing: the store returns ErrNotFound and the activity mapper
			// turns it into a non-retryable NotFound application error.
			err := runs.ErrNotFound
			return workeract.UpdateStageRunStatusOutput{},
				temporal.NewNonRetryableApplicationError(err.Error(), "NotFound", err)
		}
		if current != in.From {
			if current == in.To {
				// Idempotent replay: the stored status already equals the
				// requested To, so the store reports Applied == false and leaves
				// the row unchanged.
				s.stageStatusApplied = append(s.stageStatusApplied, false)
				return workeract.UpdateStageRunStatusOutput{
					StageRunID: id,
					Status:     current,
					Applied:    false,
				}, nil
			}
			// Any other mismatch is an invariant violation: the store returns
			// *ConflictError and the activity mapper turns it into a
			// non-retryable StatusConflict application error.
			conflict := &runs.ConflictError{
				Resource: "stage_run",
				ID:       in.StageRunID,
				From:     in.From,
				To:       in.To,
				Current:  current,
			}
			return workeract.UpdateStageRunStatusOutput{},
				temporal.NewNonRetryableApplicationError(conflict.Error(), "StatusConflict", conflict)
		}
		s.stageStatuses[id] = in.To
		s.stageStatusApplied = append(s.stageStatusApplied, true)
		return workeract.UpdateStageRunStatusOutput{
			StageRunID: id,
			Status:     in.To,
			Applied:    true,
		}, nil
	}, activity.RegisterOptions{Name: UpdateStageRunStatusActivityName})

	// Task run lifecycle (#212 Part 5): the child TaskRunWorkflow is the writer
	// of the task_runs row of its own execution.
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.CreateTaskRunInput) (workeract.CreateTaskRunOutput, error) {
		return s.taskStore.create(context.Background(), in)
	}, activity.RegisterOptions{Name: CreateTaskRunActivityName})
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.UpdateTaskRunStatusInput) (workeract.UpdateTaskRunStatusOutput, error) {
		return s.taskStore.update(context.Background(), in)
	}, activity.RegisterOptions{Name: UpdateTaskRunStatusActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.UpdateRunStatusInput) (workeract.UpdateRunStatusOutput, error) {
		if s.updateHardErr != nil {
			return workeract.UpdateRunStatusOutput{}, s.updateHardErr
		}
		s.updateCalls = append(s.updateCalls, in)
		s.updateErrCount++
		if s.updateConflictAll {
			return workeract.UpdateRunStatusOutput{}, temporal.NewNonRetryableApplicationError(
				"status conflict", "StatusConflict", nil)
		}
		if s.updateErrOnFirst && s.updateErrCount == 1 {
			return workeract.UpdateRunStatusOutput{}, temporal.NewNonRetryableApplicationError(
				"status conflict", "StatusConflict", nil)
		}
		return workeract.UpdateRunStatusOutput{
			RunID:   in.RunID.String(),
			Status:  in.To,
			Applied: true,
		}, nil
	}, activity.RegisterOptions{Name: UpdateRunStatusActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GetRunInput) (workeract.GetRunOutput, error) {
		if s.getRunErr != nil {
			return workeract.GetRunOutput{}, s.getRunErr
		}
		return workeract.GetRunOutput{RunID: in.RunID.String(), Status: s.getRunStatus}, nil
	}, activity.RegisterOptions{Name: GetRunActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.UpdateRunOutcomeInput) (workeract.UpdateRunOutcomeOutput, error) {
		s.outcomeCalls = append(s.outcomeCalls, in)
		s.outcomeAttempts++
		if s.outcomeAttempts <= s.outcomeFailFirst {
			// A transient database error: retryable by the activity policy.
			return workeract.UpdateRunOutcomeOutput{}, errors.New("connection reset")
		}
		stored := s.outcomeStored
		if stored == "" {
			stored = in.Outcome
		}
		return workeract.UpdateRunOutcomeOutput{
			RunID:   in.RunID.String(),
			Outcome: stored,
			Applied: s.outcomeApplied,
		}, nil
	}, activity.RegisterOptions{Name: UpdateRunOutcomeActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in runs.CleanupRunParams) (runs.CleanupRunResult, error) {
		s.cleanupCalls = append(s.cleanupCalls, in)
		s.cleanupAttempts++
		if s.cleanupAttempts <= s.cleanupFailFirst {
			return runs.CleanupRunResult{}, errors.New("connection reset")
		}
		if !s.cleanupApplied {
			return runs.CleanupRunResult{}, nil
		}
		return runs.CleanupRunResult{StageRuns: 1}, nil
	}, activity.RegisterOptions{Name: CleanupRunActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
		if s.gateErr != nil {
			return workeract.GateCheckOutput{}, s.gateErr
		}
		if in.GateName == "requirements_approved" && !s.gateApproved {
			return workeract.GateCheckOutput{
				Approved: false,
				GateType: string(gates.GateTypeAuto),
				Reason:   s.gateReason,
			}, nil
		}
		return workeract.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.ApprovalCreateInput) (workeract.ApprovalCreateOutput, error) {
		return workeract.ApprovalCreateOutput{ApprovalID: "approval-1"}, nil
	}, activity.RegisterOptions{Name: ApprovalCreateActivityName})
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.ApprovalPollInput) (workeract.ApprovalPollOutput, error) {
		return workeract.ApprovalPollOutput{Status: string(gates.ApprovalApproved)}, nil
	}, activity.RegisterOptions{Name: ApprovalPollActivityName})
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.ApprovalExpireInput) (gates.ExpiredApproval, error) {
		return gates.ExpiredApproval{Expired: false}, nil
	}, activity.RegisterOptions{Name: ApprovalExpireActivityName})
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.ApprovalDecideInput) error { return nil }, activity.RegisterOptions{Name: ApprovalDecideActivityName})
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.BudgetDailyCheckInput) (*workeract.BudgetDailyCheckOutput, error) {
		s.dayCheckCalls++
		if s.dayCheckErr != nil {
			return nil, s.dayCheckErr
		}
		if s.dayCheckOut != nil {
			return s.dayCheckOut, nil
		}
		return &workeract.BudgetDailyCheckOutput{}, nil
	}, activity.RegisterOptions{Name: BudgetDailyCheckActivityName})
}

func (s *RunWorkflowSuite) runWorkflow(input RunInput) (*RunResult, error) {
	s.env.ExecuteWorkflow(RunWorkflow, input)
	if !s.env.IsWorkflowCompleted() {
		return nil, s.env.GetWorkflowError()
	}
	var result *RunResult
	if err := s.env.GetWorkflowResult(&result); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *RunWorkflowSuite) TestAC1_FullPath() {
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "ac1-full-1",
		Name:           "AC1 full path",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("design", result.Status)
	s.Equal(int64(4), result.Transitions)
	s.Len(s.updateCalls, 4)
	s.Equal("idea", s.updateCalls[0].From)
	s.Equal("research", s.updateCalls[0].To)
	s.Equal("requirements_review", s.updateCalls[3].From)
	s.Equal("design", s.updateCalls[3].To)
}

func (s *RunWorkflowSuite) TestAC2_ReturnToSender() {
	call := 0
	// designBeforeSecondPass snapshots how many UpdateRunStatus calls with
	// to=design existed when the gate was evaluated for the second time. A
	// rejected first pass must not have applied the transition (reviewer
	// finding M3 on PR #176).
	designBeforeSecondPass := 0
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
		if in.GateName == "requirements_approved" {
			call++
			if call == 1 {
				return workeract.GateCheckOutput{
					Approved: false,
					GateType: string(gates.GateTypeAuto),
					Reason:   "needs rework",
				}, nil
			}
			if call == 2 {
				for _, c := range s.updateCalls {
					if c.To == "design" {
						designBeforeSecondPass++
					}
				}
			}
		}
		return workeract.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "ac2-rework-1",
		Name:           "AC2 return to sender",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("design", result.Status)

	// The rejected pass applied no transition: the design update exists only
	// from the second gate pass onward.
	s.Equal(0, designBeforeSecondPass,
		"UpdateRunStatus(to=design) must not be called before the second gate pass")
	designUpdates := 0
	for _, c := range s.updateCalls {
		if c.To == "design" {
			designUpdates++
		}
	}
	s.Equal(1, designUpdates, "the design transition must be applied exactly once")
	s.Require().Len(s.cleanupCalls, 1, "a gate rejection is not terminal: cleanup runs once at the run exit")

	found := false
	for _, ev := range s.auditEvents.events {
		if ev.Action == sdkaudit.ActionRunStatusChanged {
			if ev.Details["status"] == "stay_in_state" && ev.Details["reason"] == "needs rework" {
				found = true
			}
		}
	}
	s.True(found, "expected stay_in_state audit for gate rejection")

	// The rework child must actually receive the rejection notes.
	s.True(s.hasReworkChildWithFeedback("needs rework"),
		"rework child workflow must receive the rejection notes in IncomingFeedback")
}

// hasReworkChildWithFeedback reports whether a rework child workflow was
// started with the given note in its IncomingFeedback.
func (s *RunWorkflowSuite) hasReworkChildWithFeedback(note string) bool {
	for _, in := range s.childInputs {
		for _, f := range in.IncomingFeedback {
			if f == note {
				return true
			}
		}
	}
	return false
}

func (s *RunWorkflowSuite) TestTwoRejectionsDistinctChildIDs() {
	// Two rejections of the same review transition must produce two distinct
	// child workflow IDs (rework) and two distinct audit records with
	// different idempotency keys (reviewer finding M1 on PR #176).
	call := 0
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
		if in.GateName == "requirements_approved" {
			call++
			if call <= 2 {
				return workeract.GateCheckOutput{
					Approved: false,
					GateType: string(gates.GateTypeAuto),
					Reason:   fmt.Sprintf("rejection %d", call),
				}, nil
			}
			// Third evaluation must not happen; fail loudly if it does.
			return workeract.GateCheckOutput{}, temporal.NewNonRetryableApplicationError(
				"unexpected third gate evaluation", "ApplicationError", nil)
		}
		return workeract.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})

	_, _ = s.runWorkflow(RunInput{
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "m1-two-rejections-1",
		Name:           "M1 two rejections distinct child IDs",
	})

	// 1) Two distinct rework child workflow IDs.
	reworkIDs := s.reworkChildIDs()
	s.Len(reworkIDs, 2, "two rejections → two rework child workflows")
	s.NotEqual(reworkIDs[0], reworkIDs[1],
		"rework child IDs must be distinct per rejection")

	// 2) Two distinct audit records (not deduped) with status stay_in_state.
	rejectAudits := s.rejectAudits()
	s.Len(rejectAudits, 2, "two rejections → two audit records")
	s.NotEqual(rejectAudits[0].IdempotencyKey, rejectAudits[1].IdempotencyKey,
		"audit idempotency keys must be distinct per rejection")

	// 3) The run stays in review state: no UpdateRunStatus(to=design)
	//    was applied during the rejections.
	for _, c := range s.updateCalls {
		s.NotEqual("design", c.To,
			"UpdateRunStatus(to=design) must not be applied while rejections are in progress")
	}
}

// reworkChildIDs returns the Temporal workflow IDs of children started with
// feedback attached — the return-to-sender (rework) children, as opposed to the
// plain per-state agent children.
func (s *RunWorkflowSuite) reworkChildIDs() []string {
	var ids []string
	for i, in := range s.childInputs {
		if len(in.IncomingFeedback) > 0 && i < len(s.childIDs) {
			ids = append(ids, s.childIDs[i])
		}
	}
	return ids
}

// rejectAudits returns the stay_in_state audit records produced by gate
// rejections (reason prefixed "rejection").
func (s *RunWorkflowSuite) rejectAudits() []audit.Event {
	var audits []audit.Event
	for _, ev := range s.auditEvents.events {
		if ev.Action != sdkaudit.ActionRunStatusChanged {
			continue
		}
		if st, ok := ev.Details["status"].(string); !ok || st != "stay_in_state" {
			continue
		}
		if reason, ok := ev.Details["reason"].(string); ok && strings.HasPrefix(reason, "rejection") {
			audits = append(audits, ev)
		}
	}
	return audits
}

// TestRejectionAuditFullFields asserts the gate-rejection audit record carries
// the full ADR-027 point 4 field set and that stage_run_id is the StageRun of
// the state the run stayed in (reviewer finding M2 on PR #176).
func (s *RunWorkflowSuite) TestRejectionAuditFullFields() {
	call := 0
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
		if in.GateName == "requirements_approved" {
			call++
			if call == 1 {
				return workeract.GateCheckOutput{
					Approved: false,
					GateType: string(gates.GateTypeAuto),
					Reason:   "missing acceptance criteria",
				}, nil
			}
		}
		return workeract.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "m2-audit-1",
		Name:           "M2 rejection audit full details",
	})
	s.NoError(err)
	s.Require().NotNil(result)

	var rejected *audit.Event
	for i := range s.auditEvents.events {
		ev := s.auditEvents.events[i]
		if ev.Action == sdkaudit.ActionRunStatusChanged && ev.Details["reason"] == "missing acceptance criteria" {
			rejected = &ev
		}
	}
	s.Require().NotNil(rejected, "gate rejection must be audited")

	for _, field := range []string{"run_id", "stage_run_id", "from", "to", "actor", "gate", "reason"} {
		v, ok := rejected.Details[field]
		s.Truef(ok, "rejection audit must contain %q", field)
		s.NotEmptyf(v, "rejection audit field %q must not be empty", field)
	}
	s.Equal("requirements_review", rejected.Details["from"])
	s.Equal("design", rejected.Details["to"])
	s.Equal("requirements_approved", rejected.Details["gate"])
	s.Equal("stay_in_state", rejected.Details["status"])

	// stage_run_id must be the StageRun created for requirements_review.
	runID := runs.RunID(uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"), "m2-audit-1")
	key := fmt.Sprintf("%s:%s:%d", runID, "requirements_review", 1)
	s.Equal(s.stageRunIDs[key], rejected.Details["stage_run_id"],
		"stage_run_id must be the StageRun of the state the run stayed in")
}

func (s *RunWorkflowSuite) TestAC3_FeedbackLoop() {
	// monitoring → research → monitoring, both scheduled, so the feedback
	// budget (max one cycle) is the only thing that stops the loop.
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring","worker":"scheduled"},{"id":"research","worker":"agent"}],
		"transitions":[
			{"id":"3.14","from":"monitoring","to":"research","initiator":"scheduled","gate":null,"condition":"feedback task","error":{"status":"stay_in_state","audit":true,"escalation":"none"}},
			{"id":"3.99","from":"research","to":"monitoring","initiator":"scheduled","gate":null,"condition":"report","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}
		]
	}`)
	s.createRunOut.Status = "monitoring"

	// Trigger the monitoring → research feedback cycle.
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To:    "research",
			Actor: "scheduler",
		})
	}, 1*time.Millisecond)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:       uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey:    "ac3-feedback-1",
		Name:              "AC3 feedback loop",
		MaxFeedbackCycles: 1,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	// One feedback cycle applied (monitoring → research), the second scheduled
	// transition is refused by the budget guard, so the run stops in research.
	s.Equal("research", result.Status)
	s.Equal(int64(1), result.Transitions)
	s.Len(s.updateCalls, 1)
	s.Equal("monitoring", s.updateCalls[0].From)
	s.Equal("research", s.updateCalls[0].To)

	// AC3 run identity (reviewer finding M4): the feedback cycle reuses the
	// same run — never a new one. The workflow derives the run UUID from the
	// workspace and idempotency key with runs.RunID, so the expected identity
	// is that UUIDv5.
	wantRunID := runs.RunID(uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"), "ac3-feedback-1").String()
	s.Equal(wantRunID, result.RunID, "the run must keep its identity across the feedback cycle")

	// The feedback budget is not a failure: the run ends normally and records
	// the terminal outcome 'succeeded' (#190).
	s.expectTerminalOutcome("ac3-feedback-1", runs.OutcomeSucceeded)
	for _, c := range s.updateCalls {
		s.Equal(wantRunID, c.RunID.String(),
			"every transition of the feedback cycle must target the same run_id")
	}
	for _, c := range s.stageRunCalls {
		s.Equal(wantRunID, c.RunID.String(),
			"every stage run of the feedback cycle must belong to the same run_id")
	}
}

// TestAC3_SecondCycleResearchStageRun asserts the feedback cycle creates a new
// StageRun for the re-entered Research state under the same run_id, instead of
// reusing the first-cycle row or starting a new run (reviewer finding M4).
func (s *RunWorkflowSuite) TestAC3_SecondCycleResearchStageRun() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring","worker":"scheduled"},{"id":"research","worker":"agent"}],
		"transitions":[
			{"id":"3.14","from":"monitoring","to":"research","initiator":"scheduled","gate":null,"condition":"feedback task","error":{"status":"stay_in_state","audit":true,"escalation":"none"}},
			{"id":"3.99","from":"research","to":"monitoring","initiator":"scheduled","gate":null,"condition":"report","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}
		]
	}`)
	s.createRunOut.Status = "monitoring"

	// Two feedback triggers: monitoring → research, then research → monitoring.
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To: "research", Actor: "scheduler",
		})
	}, 1*time.Millisecond)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To: "monitoring", Actor: "scheduler",
		})
	}, 2*time.Millisecond)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:       uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey:    "ac3-stage-1",
		Name:              "AC3 second cycle stage run",
		MaxFeedbackCycles: 2,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("monitoring", result.Status)
	s.Equal(int64(2), result.Transitions)

	wantRunID := runs.RunID(uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"), "ac3-stage-1")

	// The monitoring stage of the first cycle comes first, then a NEW
	// Research stage run for the re-entered state.
	s.Require().Len(s.stageRunCalls, 2)
	s.Equal("monitoring", s.stageRunCalls[0].Name)
	s.Equal("research", s.stageRunCalls[1].Name)
	s.Equal(wantRunID, s.stageRunCalls[0].RunID)
	s.Equal(wantRunID, s.stageRunCalls[1].RunID,
		"the second-cycle Research stage must belong to the same run_id")
	s.NotEqual(s.stageRunCalls[0].IdempotencyKey, s.stageRunCalls[1].IdempotencyKey,
		"a re-entered state must get a fresh stage run idempotency key")
	s.NotEqual(s.stageRunIDs[s.stageRunCalls[0].IdempotencyKey],
		s.stageRunIDs[s.stageRunCalls[1].IdempotencyKey])
}

func (s *RunWorkflowSuite) TestAC3_FeedbackTimeout() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring","worker":"scheduled"},{"id":"research","worker":"agent"}],
		"transitions":[
			{"id":"3.14","from":"monitoring","to":"research","initiator":"scheduled","gate":null,"condition":"feedback task","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}
		]
	}`)
	s.createRunOut.Status = "monitoring"

	// No signal is sent: the feedback deadline fires and the run stays put.
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:     uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey:  "ac3-timeout-1",
		Name:            "AC3 feedback timeout",
		FeedbackTimeout: 1 * time.Millisecond,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("monitoring", result.Status)
	// The deadline audit consumes one sequence number (ADR-027 §4: incremented
	// before every record), so Transitions is 1 even though no transition was
	// applied.
	s.Equal(int64(1), result.Transitions)
	s.Empty(s.updateCalls)

	// m2 (reviewer finding on PR #176): the expired stage deadline must be
	// audited with the stay_in_state semantics of the contract.
	deadlineCount := 0
	var deadline *audit.Event
	for i := range s.auditEvents.events {
		ev := s.auditEvents.events[i]
		if reason, ok := ev.Details["reason"].(string); ok && reason == "stage deadline exceeded" {
			deadlineCount++
			deadline = &ev
		}
	}
	s.Equal(1, deadlineCount, "exactly one deadline record must be written")
	s.Require().NotNil(deadline, "expired evidence deadline must be audited")
	s.Equal("stay_in_state", deadline.Details["status"])
	s.Equal("monitoring", deadline.Details["from"])
	s.Equal("research", deadline.Details["to"])
	runID := runs.RunID(uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"), "ac3-timeout-1")
	key := fmt.Sprintf("%s:%s:%d", runID, "monitoring", 2)
	s.Equal(s.stageRunIDs[key], deadline.Details["stage_run_id"],
		"the deadline audit must reference the StageRun of the waiting state")
}

func (s *RunWorkflowSuite) TestAC3_FeedbackIllegalThenLegal() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring","worker":"scheduled"},{"id":"research","worker":"agent"}],
		"transitions":[
			{"id":"3.14","from":"monitoring","to":"research","initiator":"scheduled","gate":null,"condition":"feedback task","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}
		]
	}`)
	s.createRunOut.Status = "monitoring"

	// Illegal scheduled command is audited and skipped, then a legal one lands.
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To:    "deploy", // illegal from monitoring
			Actor: "scheduler",
		})
	}, 1*time.Millisecond)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To:    "research",
			Actor: "scheduler",
		})
	}, 2*time.Millisecond)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:     uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey:  "ac3-illegal-1",
		Name:            "AC3 illegal scheduled command",
		FeedbackTimeout: 10 * time.Millisecond,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("research", result.Status)

	rejected := false
	for _, ev := range s.auditEvents.events {
		if ev.Action == sdkaudit.ActionRunStatusChanged &&
			ev.Details["status"] == "stay_in_state" &&
			ev.Details["reason"] == "undocumented transition" {
			rejected = true
		}
	}
	s.True(rejected, "illegal scheduled command must be audited")
}

func (s *RunWorkflowSuite) TestAC5_IllegalCommand() {
	// Contract with an external_evidence transition so we can signal.
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"in_dev","worker":"agent"},{"id":"code_review","worker":"agent"}],
		"transitions":[{"id":"3.9","from":"in_dev","to":"code_review","initiator":"external_evidence","gate":"ci_green","condition":"ci green","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}]
	}`)
	s.createRunOut.Status = "in_dev"

	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To:    "idea", // illegal
			Actor: "user-test",
		})
	}, 1*time.Millisecond)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To:    "code_review",
			Actor: "ci-bot",
			Facts: gates.Facts{"ci_green": true},
		})
	}, 2*time.Millisecond)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "ac5-illegal-1",
		Name:           "AC5 illegal command",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("code_review", result.Status)

	rejected := false
	for _, ev := range s.auditEvents.events {
		if ev.Action == sdkaudit.ActionRunStatusChanged {
			if ev.Details["status"] == "stay_in_state" && ev.Details["reason"] == "undocumented transition" {
				rejected = true
			}
		}
	}
	s.True(rejected, "illegal command must be audited")
}

// TestCmdRejectedDistinctKeysAndFields verifies two MJ-4 findings on PR #176:
//  1. multiple illegal commands in the same wait produce distinct idempotency
//     keys (the sequence is consumed on every audit record, not shared);
//  2. the auditRejectedCommand record carries all 7 ADR-027 fields, and for a
//     no-gate transition the gate field is an empty string (not omitted).
func (s *RunWorkflowSuite) TestCmdRejectedDistinctKeysAndFields() {
	// No-gate external_evidence transition: gate will be "" in the audit record.
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"in_dev","worker":"agent"},{"id":"code_review","worker":"agent"}],
		"transitions":[{"id":"3.9","from":"in_dev","to":"code_review","initiator":"external_evidence","gate":null,"condition":"ci done","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}]
	}`)
	s.createRunOut.Status = "in_dev"

	// Send three illegal commands, then a legal one.
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{To: "idea", Actor: "user-a"})
	}, 1*time.Millisecond)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{To: "deploy", Actor: "user-b"})
	}, 2*time.Millisecond)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{To: "qa", Actor: "user-c"})
	}, 3*time.Millisecond)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To: "code_review", Actor: "ci-bot", Facts: gates.Facts{"ci_done": true},
		})
	}, 4*time.Millisecond)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "mj4-cmd-rej-1",
		Name:           "MJ-4 distinct cmd_rejected keys and field set",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("code_review", result.Status)

	// 1) Exactly three cmd_rejected audit records with DISTINCT idempotency keys.
	var cmdRejections []audit.Event
	for _, ev := range s.auditEvents.events {
		if ev.Action == sdkaudit.ActionRunStatusChanged &&
			ev.Details["status"] == "stay_in_state" &&
			ev.Details["reason"] == "undocumented transition" {
			cmdRejections = append(cmdRejections, ev)
		}
	}
	s.Len(cmdRejections, 3, "three illegal commands → three cmd_rejected records")
	keys := make(map[string]bool)
	for _, ev := range cmdRejections {
		s.False(keys[ev.IdempotencyKey],
			"cmd_rejected keys must be distinct: %s", ev.IdempotencyKey)
		keys[ev.IdempotencyKey] = true
	}

	// 2) Each record carries all 7 ADR-027 fields; for this no-gate transition
	//    gate is "" (empty string is the legitimate value, not absent).
	requiredFields := []string{"run_id", "stage_run_id", "from", "to", "actor", "gate", "reason"}
	for _, ev := range cmdRejections {
		for _, field := range requiredFields {
			v, ok := ev.Details[field]
			s.Truef(ok, "cmd_rejected must contain field %q", field)
			// actor must be non-empty (set by the command sender).
			if field == "actor" {
				s.NotEmptyf(v, "cmd_rejected field %q must not be empty", field)
			}
		}
		s.Equal("stay_in_state", ev.Details["status"])
		s.Equal("in_dev", ev.Details["from"])
		s.Equal("", ev.Details["gate"], "no-gate transition → gate field is empty string")
	}
}

func (s *RunWorkflowSuite) TestConflictReRead() {
	s.updateErrOnFirst = true
	s.getRunStatus = "research"

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "conflict-1",
		Name:           "Conflict re-read",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.GreaterOrEqual(s.updateErrCount, 2)
}

// TestConflictRetriesExhausted pins the bounded re-read loop (m1, reviewer
// finding on PR #176): a conflict that never resolves must fail the workflow
// visibly after maxConflictRetries re-reads, not degrade silently.
func (s *RunWorkflowSuite) TestConflictRetriesExhausted() {
	// A gate-less, agent-less transition keeps the loop on the conflict path
	// without spawning children, so the bound is the only exit.
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"requirements_review","worker":"human"},{"id":"design","worker":"agent"}],
		"transitions":[{"id":"3.4","from":"requirements_review","to":"design","initiator":"run_workflow","gate":null,"condition":"approved","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}]
	}`)
	s.createRunOut.Status = "requirements_review"
	s.updateConflictAll = true
	// The re-read keeps reporting the original status, so the same transition
	// is re-attempted and conflicts again on every pass.
	s.getRunStatus = "requirements_review"

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "conflict-exhaust-1",
		Name:           "Conflict retries exhausted",
	})
	s.Error(err, "an unresolved conflict must fail the workflow")
	s.Nil(result)
	s.Contains(err.Error(), "unresolved after 3 re-reads")
	// Bounded: maxConflictRetries re-reads plus the conflicting attempts.
	s.Equal(maxConflictRetries+1, s.updateErrCount,
		"the workflow must stop after exactly maxConflictRetries re-reads")
	// A run that fails on the bounded re-read loop records the terminal
	// outcome 'failed' (#190).
	s.expectTerminalOutcome("conflict-exhaust-1", runs.OutcomeFailed)
}

func (s *RunWorkflowSuite) TestSnapshotPinning() {
	snapshot := []byte(`{"contract":"1.0","specs":["a","b"]}`)
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "snapshot-1",
		Name:           "Snapshot pinning",
		SpecsSnapshot:  snapshot,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal(string(snapshot), string(s.createRunIn.SpecsSnapshot))
}

func (s *RunWorkflowSuite) TestTableDrivenFromJSON() {
	data, err := os.ReadFile(fullContractPath())
	s.Require().NoError(err)

	c, err := statemachine.Parse(data)
	s.Require().NoError(err)

	s.Equal("1.0", c.Version)
	s.Len(c.States, 15)
	s.Len(c.Transitions, 15)

	expected := []string{
		"idea", "research", "requirements", "requirements_review",
		"design", "architecture", "architecture_review", "planning",
		"in_dev", "code_review", "qa", "build", "release", "deploy",
		"monitoring",
	}
	for i, id := range expected {
		s.Equal(id, c.States[i].ID, "state order mismatch at %d", i)
	}

	for _, st := range c.States {
		tr, ok := c.Next(st.ID)
		s.True(ok, "state %s must have outgoing transition", st.ID)
		s.NotEmpty(tr.ID)
		s.Equal(st.ID, tr.From)
	}

	t31, ok := c.Find("idea", "research")
	s.True(ok)
	s.Equal(statemachine.InitiatorRunWorkflow, t31.Initiator)

	t34, ok := c.Find("requirements_review", "design")
	s.True(ok)
	s.Equal(statemachine.InitiatorHumanApproval, t34.Initiator)
	s.Equal("requirements_approved", t34.Gate)

	t39, ok := c.Find("in_dev", "code_review")
	s.True(ok)
	s.Equal(statemachine.InitiatorExternalEvidence, t39.Initiator)
	s.Equal("ci_green", t39.Gate)

	t314, ok := c.Find("monitoring", "research")
	s.True(ok)
	s.Equal("3.14", t314.ID)
	s.Equal(statemachine.InitiatorScheduled, t314.Initiator)

	_, ok = c.Find("idea", "deploy")
	s.False(ok)
}

// TestRunIDDerivationParity guards issue #163 R0: the workflow fallback (empty
// RunInput.RunID) must resolve the exact same run UUID the store persists via
// runs.RunID(workspace, idempotencyKey). Before the fix the workflow derived a
// UUIDv5 over ("ai-sdlc-factory:run:"+key) in the URL namespace while the store
// used runs.RunID in the OID namespace including the workspace — so every
// guarded UPDATE targeted a row that did not exist.
//
// The CreateRun mock returns the store's derivation (runs.RunID), reproducing
// production behaviour. The test asserts the workflow's reported run id and
// every UpdateRunStatus/CreateStageRun call carry that same store-derived id.
func (s *RunWorkflowSuite) TestRunIDDerivationParity_FallbackMatchesStore() {
	workspace := uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001")
	key := "parity-fallback-1"
	wantRunID := runs.RunID(workspace, key)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    workspace,
		IdempotencyKey: key,
		Name:           "parity fallback",
		// RunID intentionally left Nil to exercise the fallback.
	})
	s.NoError(err)
	s.Require().NotNil(result)

	// The workflow's own reported id equals the store derivation (not the old
	// URL-namespace formula).
	s.Equal(wantRunID.String(), result.RunID,
		"workflow fallback must equal runs.RunID(workspace, key)")

	// Every guarded write targets the persisted row, not a phantom id.
	s.NotEmpty(s.updateCalls, "the AC1 path must apply transitions")
	for _, c := range s.updateCalls {
		s.Equal(wantRunID, c.RunID,
			"every transition must target the store-derived run_id")
	}
	for _, c := range s.stageRunCalls {
		s.Equal(wantRunID, c.RunID,
			"every stage run must belong to the store-derived run_id")
	}
}

// TestRunIDFailFast_PinnedRunIDMismatch guards issue #163 R0 fail-fast: when
// the caller pins a RunID that disagrees with the store's derivation, the
// workflow must fail with an explicit error instead of silently continuing and
// sending every transition to a non-existent row.
func (s *RunWorkflowSuite) TestRunIDFailFast_PinnedRunIDMismatch() {
	workspace := uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001")
	key := "fail-fast-mismatch-1"
	storeRunID := runs.RunID(workspace, key)

	// The mock derives the store id (createRunOut.RunID is empty by default);
	// the caller pins a different UUID, so the two disagree.
	pinned := uuid.MustParse("11111111-2222-4333-8444-555555555555")
	s.Require().NotEqual(storeRunID, pinned, "test precondition: the pinned id must differ")

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    workspace,
		RunID:          pinned,
		IdempotencyKey: key,
		Name:           "fail-fast mismatch",
	})
	s.Error(err, "a pinned RunID that disagrees with the store must fail the workflow")
	s.Nil(result)
	s.Contains(err.Error(), "run_id mismatch")
	// Fail-fast happens before the state loop: no transition is attempted.
	s.Empty(s.updateCalls, "no transition may be attempted when the run_id disagrees")
	s.Empty(s.stageRunCalls, "no stage run may be created when the run_id disagrees")
	// The fail-fast is a failure of the run: the terminal outcome is 'failed'
	// and it targets the id the workflow was told to use, so the store guard
	// rejects the write against a row that does not exist (#190).
	s.Require().Len(s.outcomeCalls, 1, "the run must write its terminal outcome exactly once")
	s.Equal(pinned, s.outcomeCalls[0].RunID)
	s.Equal(string(runs.OutcomeFailed), s.outcomeCalls[0].Outcome)
}

// TestRunIDFailFast_AcceptsMatchingPinnedRunID is the positive companion: when
// the caller pins a RunID that matches the store derivation, the workflow runs
// normally (backward compatibility for callers that pass an explicit RunID).
func (s *RunWorkflowSuite) TestRunIDFailFast_AcceptsMatchingPinnedRunID() {
	workspace := uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001")
	key := "fail-fast-match-1"
	storeRunID := runs.RunID(workspace, key)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    workspace,
		RunID:          storeRunID, // pinned to the exact store derivation
		IdempotencyKey: key,
		Name:           "fail-fast match",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal(storeRunID.String(), result.RunID)
	s.NotEmpty(s.updateCalls)
}

// ── Cancellation handler (ADR-028 §5, #137 Phase 2) ───────────────

// TestCancelWhileRunningWritesOutcome kills the run while it is blocked waiting
// for external evidence. The cancellation handler must record
// runs.outcome='cancelled' through UpdateRunOutcome and must not touch the SDLC
// status (no UpdateRunStatus is applied after the cancel).
func (s *RunWorkflowSuite) TestCancelWhileRunningWritesOutcome() {
	// A blocking external_evidence transition so the run parks on the signal
	// channel and never completes on its own.
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"build","worker":"external"},{"id":"release","worker":"human"}],
		"transitions":[{"id":"3.12","from":"build","to":"release","initiator":"external_evidence","gate":"ci_green","condition":"ci green","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}]
	}`)
	s.createRunOut.Status = "build"

	workspace := uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001")
	key := "cancel-running-1"
	wantRunID := runs.RunID(workspace, key)

	s.env.RegisterDelayedCallback(func() {
		s.env.CancelWorkflow()
	}, 1*time.Millisecond)

	_, err := s.runWorkflow(RunInput{
		WorkspaceID:    workspace,
		IdempotencyKey: key,
		Name:           "cancel while running",
	})
	s.Error(err, "a cancelled workflow completes with a cancellation error")
	s.True(temporal.IsCanceledError(err), "the workflow must finish as canceled, got %v", err)

	s.Require().Len(s.outcomeCalls, 1, "cancellation must write the outcome exactly once")
	s.Equal(wantRunID, s.outcomeCalls[0].RunID)
	s.Equal("cancelled", s.outcomeCalls[0].Outcome)
	s.Empty(s.updateCalls, "the SDLC status must not change after a cancel")
	s.expectCleanup(runs.StageStatusCancelled, runs.TaskStatusCancelled)
}

// TestCancelDuringWaitGateWritesOutcome kills the run while it is blocked in a
// human_approval gate. The gate selector does not watch ctx.Done(), so this
// pins that the main-coroutine cancellation handler still records the outcome.
func (s *RunWorkflowSuite) TestCancelDuringWaitGateWritesOutcome() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"requirements_review","worker":"human"},{"id":"design","worker":"agent"}],
		"transitions":[{"id":"3.4","from":"requirements_review","to":"design","initiator":"human_approval","gate":"requirements_approved","condition":"approved","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}]
	}`)
	s.createRunOut.Status = "requirements_review"
	// Force the gate to open an approval and block on the decision: a pending
	// human_approval check proceeds to create the approval request.
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
		return workeract.GateCheckOutput{Approved: false, GateType: string(gates.GateTypeHumanApproval)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})
	// The approval poll never resolves, so the gate stays open.
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.ApprovalPollInput) (workeract.ApprovalPollOutput, error) {
		return workeract.ApprovalPollOutput{Status: string(gates.ApprovalPending)}, nil
	}, activity.RegisterOptions{Name: ApprovalPollActivityName})

	workspace := uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001")
	key := "cancel-gate-1"
	wantRunID := runs.RunID(workspace, key)

	s.env.RegisterDelayedCallback(func() {
		s.env.CancelWorkflow()
	}, 5*time.Millisecond)

	_, err := s.runWorkflow(RunInput{
		WorkspaceID:    workspace,
		IdempotencyKey: key,
		Name:           "cancel during wait gate",
	})
	s.Error(err)
	s.True(temporal.IsCanceledError(err), "the workflow must finish as canceled, got %v", err)

	s.Require().Len(s.outcomeCalls, 1, "cancellation during a gate must write the outcome")
	s.Equal(wantRunID, s.outcomeCalls[0].RunID)
	s.Equal("cancelled", s.outcomeCalls[0].Outcome)
	s.Empty(s.updateCalls, "a cancel during the gate must not apply a transition")
	s.expectCleanup(runs.StageStatusCancelled, runs.TaskStatusCancelled)
}

// ── Terminal outcome (ADR-027 point 3, #190) ──────────────────────

// outcomeWorkspace is the tenant used by the terminal-outcome tests.
var outcomeWorkspace = uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001")

// expectTerminalOutcome asserts the #190 contract for one run: the outcome was
// written exactly once, for the store-derived run id, with the expected value.
// UpdateRunOutcomeInput carries no status field, so the write cannot touch the
// SDLC state (ADR-027 point 1); the store guard is asserted in the runs package
// and in the DB integration tests.
func (s *RunWorkflowSuite) expectTerminalOutcome(key string, want runs.RunOutcome) {
	s.Require().Len(s.outcomeCalls, 1, "the run must write its terminal outcome exactly once")
	s.Equal(runs.RunID(outcomeWorkspace, key), s.outcomeCalls[0].RunID)
	s.Equal(string(want), s.outcomeCalls[0].Outcome)
}

// expectFailedRun asserts that the run failed and recorded outcome='failed'.
func (s *RunWorkflowSuite) expectFailedRun(err error, key string) {
	s.Error(err, "the failure path must return an error")
	s.expectTerminalOutcome(key, runs.OutcomeFailed)
	s.expectCleanup(runs.StageStatusFailed, runs.TaskStatusFailed)
}

func (s *RunWorkflowSuite) expectCleanup(stage runs.StageStatus, task runs.TaskStatus) {
	s.Require().Len(s.cleanupCalls, 1, "the terminal exit must clean up exactly once")
	s.Equal(s.outcomeCalls[0].RunID, s.cleanupCalls[0].RunID)
	s.Equal(stage, s.cleanupCalls[0].StageStatus)
	s.Equal(task, s.cleanupCalls[0].TaskStatus)
}

// TestCompletedRunWritesSucceededOutcome pins the #190 happy path: a run that
// completes normally writes runs.outcome='succeeded' exactly once, after the
// last transition and without rewriting runs.status.
func (s *RunWorkflowSuite) TestCompletedRunWritesSucceededOutcome() {
	key := "completed-succeeded-1"
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    outcomeWorkspace,
		IdempotencyKey: key,
		Name:           "completed writes succeeded outcome",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("design", result.Status)

	s.expectTerminalOutcome(key, runs.OutcomeSucceeded)
	s.expectCleanup(runs.StageStatusApproved, runs.TaskStatusCompleted)
	// The outcome write is not a transition: the transition count is untouched.
	s.Len(s.updateCalls, 4)
}

// TestContractLoadFailureWritesFailedOutcome covers the first failure entry
// point: the SDLC contract cannot be loaded, so the body fails before CreateRun.
func (s *RunWorkflowSuite) TestContractLoadFailureWritesFailedOutcome() {
	key := "fail-contract-1"
	s.contractErr = errors.New("contract unavailable")

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "contract failure",
	})
	s.expectFailedRun(err, key)
	s.Empty(s.updateCalls)
}

// TestCreateRunFailureWritesFailedOutcome covers the CreateRun activity failure
// (retries exhausted): the run is attributed to the store-derived id and ends as
// failed.
func (s *RunWorkflowSuite) TestCreateRunFailureWritesFailedOutcome() {
	key := "fail-create-1"
	s.createRunErr = errors.New("database unavailable")

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "create failure",
	})
	s.expectFailedRun(err, key)
	s.Empty(s.stageRunCalls)
}

// TestCreateStageRunFailureWritesFailedOutcome covers the StageRun creation
// failure inside the state loop.
func (s *RunWorkflowSuite) TestCreateStageRunFailureWritesFailedOutcome() {
	key := "fail-stage-run-1"
	s.createStageErr = errors.New("database unavailable")

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "stage run failure",
	})
	s.expectFailedRun(err, key)
	s.Empty(s.updateCalls)
}

// TestAgentChildFailureWritesFailedOutcome covers an agent child workflow
// failure (activity failures inside the child after its retries are exhausted).
func (s *RunWorkflowSuite) TestAgentChildFailureWritesFailedOutcome() {
	key := "fail-agent-child-1"
	s.childErr = errors.New("agent step failed")
	s.childErrFrom = 1

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "agent child failure",
	})
	s.expectFailedRun(err, key)
	s.Contains(err.Error(), "run: agent idea")
}

// TestBudgetAbortWritesFailedOutcome exercises both budget-abort boundaries
// that RunWorkflow observes. RunWorkflow's direct child is TaskRunWorkflow
// (run_workflow.go, not ChainWorkflow), so:
//
//  1. a task/step budget abort from #138 produced by the real TaskRunWorkflow
//     (task_run_workflow.go) surfaces at the child-workflow boundary and is
//     wrapped at the run loop. The run is a failure and records
//     outcome='failed';
//  2. the run-level abort (issue #197, PR B) originates inside RunWorkflow
//     itself: the accumulator crosses MaxCostUSD between children and the
//     state loop returns an error before the next child starts. It is audited
//     with level=run (the task-level guard of case 1 is level=task) and also
//     records outcome='failed'.
func (s *RunWorkflowSuite) TestBudgetAbortWritesFailedOutcome() {
	key := "fail-budget-1"
	s.realChild = true
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ agent.StepInput) (*agent.StepResult, error) {
		return &agent.StepResult{BudgetExceeded: true, BudgetExceededReason: "max_cost_usd"}, nil
	}, activity.RegisterOptions{Name: AgentStepActivityName})

	// The limits are carried by the workflow input alone: the fixture no
	// longer patches DefaultMaxSteps inside the child (issue #197).
	_, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key,
		Name:              "budget abort",
		DefaultMaxCostUSD: 1.0,
		DefaultMaxSteps:   5,
	})
	s.expectFailedRun(err, key)
	s.Contains(err.Error(), "run: agent idea",
		"the task-level abort must surface at the RunWorkflow child boundary")
	s.Contains(err.Error(), "budget exceeded",
		"the error must be the real TaskRunWorkflow budget abort")

	// Case 2: run-level abort inside RunWorkflow (issue #197, PR B). A fresh
	// environment drives the run-level accumulator past MaxCostUSD.
	s.resetEnv()
	s.childResults = []*TaskRunResult{
		{TotalCostUSD: 60, Steps: 1},
		{TotalCostUSD: 50, Steps: 1},
	}
	key2 := "fail-budget-run-1"
	_, err2 := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key2,
		Name:              "run-level budget abort",
		MaxCostUSD:        100,
		DefaultMaxCostUSD: 1.0,
		DefaultMaxSteps:   5,
	})
	s.Require().Error(err2)
	s.Contains(err2.Error(), "run: budget exceeded (cost 110.0000 >= 100.0000)",
		"the abort must originate inside RunWorkflow (run-level accumulator)")
	s.Len(s.childInputs, 2, "no third child may start after the run-level breach")
	s.Require().Len(s.outcomeCalls, 1)
	s.Equal(string(runs.OutcomeFailed), s.outcomeCalls[0].Outcome)
	s.Equal(runs.RunID(outcomeWorkspace, key2), s.outcomeCalls[0].RunID)
	s.expectCleanup(runs.StageStatusFailed, runs.TaskStatusFailed)

	var runLevel *audit.Event
	for i := range s.auditEvents.events {
		ev := s.auditEvents.events[i]
		if ev.Action == sdkaudit.ActionBudgetExceeded && ev.Details["level"] == "run" {
			runLevel = &ev
		}
	}
	s.Require().NotNil(runLevel, "the run-level abort must be audited with level=run")
	s.Equal(float64(110), runLevel.Details["current"])
	s.Equal("usd", runLevel.Details["unit"])
}

// TestRunAgentChild_PassesEffectiveLimits verifies that RunWorkflow forwards
// the task-level budget pair and nothing else: the run/day limits of RunInput
// are aggregate-only and must not reach a child as a per-task override
// (SYSTEM_DESIGN.md §11.4, issue #197).
func (s *RunWorkflowSuite) TestRunAgentChild_PassesEffectiveLimits() {
	call := 0
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
		if in.GateName == "requirements_approved" {
			call++
			if call == 1 {
				return workeract.GateCheckOutput{
					Approved: false,
					GateType: string(gates.GateTypeAuto),
					Reason:   "needs rework",
				}, nil
			}
		}
		return workeract.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    "agent-child-limits-1",
		Name:              "agent child limits",
		MaxCostUSD:        10.0,
		MaxSteps:          100,
		DayMaxCostUSD:     200.0,
		DefaultMaxCostUSD: 3.0,
		DefaultMaxSteps:   60,
	})
	s.NoError(err)
	s.Require().NotNil(result)

	s.Require().NotEmpty(s.childInputs, "agent children must be started")
	reworkSeen := false
	for _, in := range s.childInputs {
		// Task-level overrides stay unset: resolution falls back to the
		// forwarded defaults, so a child never inherits the run budget.
		s.Equal(0.0, in.MaxCostUSD, "run-level cost must not become a task override")
		s.Equal(0, in.MaxSteps, "run-level steps must not become a task override")
		s.Equal(3.0, in.DefaultMaxCostUSD, "default cost must be forwarded")
		s.Equal(60, in.DefaultMaxSteps, "default steps must be forwarded")
		if len(in.IncomingFeedback) > 0 {
			reworkSeen = true
		}
	}
	s.True(reworkSeen, "the rework child must receive the same limits")
}

// TestRunWorkflow_RealChildReachesAgentStep drives RunWorkflow with a REAL
// TaskRunWorkflow child and a mocked AgentStep activity. It kills the
// "max steps 0 reached" production failure: the limits arrive from the
// RunInput and the agent step loop executes at least once (issue #197).
func (s *RunWorkflowSuite) TestRunWorkflow_RealChildReachesAgentStep() {
	s.contractJSON = []byte(`{"version":"1.0","states":[{"id":"idea","label":"Idea","worker":"agent"},{"id":"research","label":"Research","worker":"agent"}],"transitions":[{"id":"3.1","from":"idea","to":"research","initiator":"run_workflow","gate":null,"condition":"captured","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}]}`)
	s.realChild = true
	var steps atomic.Int32
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ agent.StepInput) (*agent.StepResult, error) {
		steps.Add(1)
		return &agent.StepResult{
			Usage:   client.LLMUsage{TotalCostUSD: 0.01},
			Handoff: &handoff.HandoffPackage{Goal: "done", ContextRefs: []string{"sem://p/1"}, AcceptanceCriteria: []string{"ok"}, ExpectedOutputSchema: json.RawMessage(`{"type":"object"}`)},
		}, nil
	}, activity.RegisterOptions{Name: AgentStepActivityName})

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    "real-child-agent-step-1",
		Name:              "real child reaches agent step",
		DefaultMaxCostUSD: 3.0,
		DefaultMaxSteps:   60,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("research", result.Status)
	s.GreaterOrEqual(steps.Load(), int32(1), "at least one agent step must execute")
}

// TestGateFailureWritesFailedOutcome covers a gate activity failure (retries
// exhausted inside WaitGate). A rejected gate is not a failure — it returns to
// sender — but an infrastructure failure is.
func (s *RunWorkflowSuite) TestGateFailureWritesFailedOutcome() {
	key := "fail-gate-1"
	s.gateErr = errors.New("gate check unavailable")

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "gate failure",
	})
	s.expectFailedRun(err, key)
	s.Contains(err.Error(), "run: gate requirements_approved")
}

// TestReworkChildFailureWritesFailedOutcome covers the return-to-sender path: a
// gate rejection starts a rework child, and a failing rework child fails the run.
func (s *RunWorkflowSuite) TestReworkChildFailureWritesFailedOutcome() {
	key := "fail-rework-child-1"
	s.gateApproved = false
	s.gateReason = "needs rework"
	// Children: idea, research, requirements (agent states) then the rework
	// child of the rejected requirements_review gate.
	s.childErr = errors.New("rework child failed")
	s.childErrFrom = 4

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "rework child failure",
	})
	s.expectFailedRun(err, key)
	s.Contains(err.Error(), "return to sender")
}

// TestTransitionFailureWritesFailedOutcome covers an UpdateRunStatus activity
// failure that is not a status conflict.
func (s *RunWorkflowSuite) TestTransitionFailureWritesFailedOutcome() {
	key := "fail-transition-1"
	s.updateHardErr = errors.New("database unavailable")

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "transition failure",
	})
	s.expectFailedRun(err, key)
	s.Contains(err.Error(), "run: apply idea->research")
}

// TestConflictRereadFailureWritesFailedOutcome covers a GetRun failure while
// resolving a status conflict (ADR-027 point 2).
func (s *RunWorkflowSuite) TestConflictRereadFailureWritesFailedOutcome() {
	key := "fail-conflict-reread-1"
	s.updateErrOnFirst = true
	s.getRunErr = errors.New("database unavailable")

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "conflict re-read failure",
	})
	s.expectFailedRun(err, key)
	s.Contains(err.Error(), "run: conflict re-read")
}

// TestFeedbackDeadlineWritesSucceededOutcome pins the non-error exit of the
// scheduled wait: the run stops waiting for a feedback trigger, stays in the
// scheduled state (SDLC_STATE_MACHINE.md §7) and completes normally.
//
// Assumption (owner question in the PR): a run that stops waiting is a normal
// completion, not a failure, so the outcome is 'succeeded'. If the owner decides
// otherwise this is a one-line change in RunWorkflow.
func (s *RunWorkflowSuite) TestFeedbackDeadlineWritesSucceededOutcome() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring","worker":"scheduled"},{"id":"research","worker":"agent"}],
		"transitions":[
			{"id":"3.14","from":"monitoring","to":"research","initiator":"scheduled","gate":null,"condition":"feedback task","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}
		]
	}`)
	s.createRunOut.Status = "monitoring"
	key := "deadline-outcome-1"

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:     outcomeWorkspace,
		IdempotencyKey:  key,
		Name:            "feedback deadline",
		FeedbackTimeout: 1 * time.Millisecond,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("monitoring", result.Status)
	s.expectTerminalOutcome(key, runs.OutcomeSucceeded)
	s.expectCleanup(runs.StageStatusApproved, runs.TaskStatusCompleted)
}

// ── Cancel / completion race (first writer wins) ──────────────────

// TestCancelDuringOutcomeWriteKeepsSucceededOutcome covers interleaving (a) of
// the race: the kill arrives while the completion path is writing the outcome.
// The write runs on a disconnected context, so it is not canceled and lands
// first; nothing overwrites it and the run completes normally.
func (s *RunWorkflowSuite) TestCancelDuringOutcomeWriteKeepsSucceededOutcome() {
	key := "race-cancel-during-write-1"
	inFlight := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	// Park the outcome write so the kill deterministically lands while it is in
	// flight.
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.UpdateRunOutcomeInput) (workeract.UpdateRunOutcomeOutput, error) {
		s.outcomeCalls = append(s.outcomeCalls, in)
		s.outcomeAttempts++
		once.Do(func() { close(inFlight) })
		<-release
		return workeract.UpdateRunOutcomeOutput{
			RunID:   in.RunID.String(),
			Outcome: in.Outcome,
			Applied: true,
		}, nil
	}, activity.RegisterOptions{Name: UpdateRunOutcomeActivityName})

	// The kill is requested only once the completion path is already writing the
	// outcome, so the two writers overlap.
	go func() {
		<-inFlight
		s.env.CancelWorkflow()
		close(release)
	}()

	result, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "cancel during outcome write",
	})
	s.NoError(err, "the write is not canceled, so the run completes normally")
	s.Require().NotNil(result)
	s.expectTerminalOutcome(key, runs.OutcomeSucceeded)
}

// TestCancelAfterSuccessIsGuardRejected covers interleaving (b) of the race: the
// terminal outcome already landed, so the cancellation writer loses the guard.
// The kill is still honored (the workflow completes as canceled), the stored
// outcome is not overwritten, the rejection is logged at info and the write is
// not retried (the store guard is the only authority).
func (s *RunWorkflowSuite) TestCancelAfterSuccessIsGuardRejected() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"build","worker":"external"},{"id":"release","worker":"human"}],
		"transitions":[{"id":"3.12","from":"build","to":"release","initiator":"external_evidence","gate":"ci_green","condition":"ci green","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}]
	}`)
	s.createRunOut.Status = "build"
	// The store reports a run that is already closed with 'succeeded'.
	s.outcomeApplied = false
	s.outcomeStored = string(runs.OutcomeSucceeded)
	s.cleanupApplied = false

	key := "race-success-first-1"
	s.env.RegisterDelayedCallback(func() {
		s.env.CancelWorkflow()
	}, 1*time.Millisecond)

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "success wins",
	})
	s.Error(err)
	s.True(temporal.IsCanceledError(err), "the kill still closes the workflow as canceled, got %v", err)

	s.Require().Len(s.outcomeCalls, 1, "the losing writer must not retry")
	s.Equal(string(runs.OutcomeCancelled), s.outcomeCalls[0].Outcome)
	s.True(s.logs.has("info", "run outcome not applied"),
		"a guard rejection must be logged at info, not raised as an error")
	s.False(s.logs.has("error", "record run outcome failed"))
	s.Require().Len(s.cleanupCalls, 1, "the losing cleanup must not retry")
	s.True(s.logs.has("info", "run cleanup not applied"),
		"a cleanup guard rejection must be logged at info")
}

// TestOutcomeWriteIdempotentOnSecondAttempt pins the idempotency contract: the
// store guard reports Applied == false for a repeated write, and the workflow
// neither retries nor fails because of it.
func (s *RunWorkflowSuite) TestOutcomeWriteIdempotentOnSecondAttempt() {
	key := "outcome-idempotent-1"
	s.outcomeApplied = false
	s.outcomeStored = string(runs.OutcomeSucceeded)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "idempotent outcome",
	})
	s.NoError(err, "a guard rejection must never fail the run")
	s.Require().NotNil(result)
	s.expectTerminalOutcome(key, runs.OutcomeSucceeded)
	s.True(s.logs.has("info", "run outcome not applied"))
}

func (s *RunWorkflowSuite) TestCleanupFailureIsLoggedAndDoesNotFailTheRun() {
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ runs.CleanupRunParams) (runs.CleanupRunResult, error) {
		return runs.CleanupRunResult{}, temporal.NewNonRetryableApplicationError("cleanup rejected", "InvalidInput", nil)
	}, activity.RegisterOptions{Name: CleanupRunActivityName})
	_, err := s.runWorkflow(RunInput{WorkspaceID: outcomeWorkspace, IdempotencyKey: "cleanup-failure-1", Name: "cleanup failure"})
	s.NoError(err)
	s.True(s.logs.has("error", "cleanup run rows failed"))
}

// ── Outcome write retry policy (#190 invariant) ───────────────────

// TestOutcomeWriteTransientErrorIsRetried proves a transient database error on
// the outcome write is retried by the activity policy and converges.
func (s *RunWorkflowSuite) TestOutcomeWriteTransientErrorIsRetried() {
	key := "outcome-transient-1"
	s.outcomeFailFirst = 2
	s.cleanupFailFirst = 2

	result, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "transient outcome error",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal(3, s.outcomeAttempts, "two transient errors then the successful third attempt")
	s.Require().Len(s.outcomeCalls, 3)
	s.Equal(string(runs.OutcomeSucceeded), s.outcomeCalls[2].Outcome)
	s.False(s.logs.has("error", "record run outcome failed"))
	s.Equal(3, s.cleanupAttempts, "the cleanup write shares the uncapped retry policy")
}

// TestOutcomeWriteRetriedUntilAppliedUnderPersistentDBFailure proves the #190
// invariant: RunWorkflow does not close while the terminal outcome has not been
// applied. The outcome write retries are uncapped (MaximumAttempts 0) with a
// bounded backoff, so a persistently failing database keeps the workflow open
// past the old 3-attempt cap; the run completes only after a successful write.
// The failure is healed through the test environment timer, which also proves
// the retries keep firing while the write is unapplied.
func (s *RunWorkflowSuite) TestOutcomeWriteRetriedUntilAppliedUnderPersistentDBFailure() {
	key := "outcome-persistent-failure-1"
	var fail atomic.Bool
	fail.Store(true)
	var attempts atomic.Int32
	var attemptsAtRecovery atomic.Int32
	var completedAtRecovery atomic.Bool

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.UpdateRunOutcomeInput) (workeract.UpdateRunOutcomeOutput, error) {
		attempts.Add(1)
		if fail.Load() {
			// A transient database error: retryable by the activity policy.
			return workeract.UpdateRunOutcomeOutput{}, errors.New("connection reset")
		}
		return workeract.UpdateRunOutcomeOutput{
			RunID:   in.RunID.String(),
			Outcome: in.Outcome,
			Applied: true,
		}, nil
	}, activity.RegisterOptions{Name: UpdateRunOutcomeActivityName})

	// Let the write fail long enough to exceed the old 3-attempt cap, then heal
	// the database. 90s of virtual time covers attempts at 0,1,3,7,15,31,63s;
	// the next retry (after the 1-minute capped interval) lands the write.
	s.env.RegisterDelayedCallback(func() {
		attemptsAtRecovery.Store(attempts.Load())
		completedAtRecovery.Store(s.env.IsWorkflowCompleted())
		fail.Store(false)
	}, 90*time.Second)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "persistent outcome failure",
	})
	s.NoError(err, "the run completes once the outcome write succeeds")
	s.Require().NotNil(result)
	s.False(completedAtRecovery.Load(),
		"the workflow must stay open while the outcome is unapplied")
	s.Greater(attemptsAtRecovery.Load(), int32(3),
		"retries are uncapped: the workflow must keep retrying past the old 3-attempt cap")
	s.Greater(attempts.Load(), attemptsAtRecovery.Load(),
		"the write must be applied on a later attempt, not the recovery attempt")
	s.False(s.logs.has("error", "record run outcome failed"),
		"a retryable database error must not be logged as a lost outcome")
}

// ── Panic path (ADR-027 point 3, #198) ────────────────────────────

// panicOnActivityInterceptor panics inside the workflow coroutine the first
// time the workflow schedules the named activity. It simulates a workflow-code
// panic at a deterministic point without adding a production test hook: the
// panic happens on the body coroutine, exactly like a nil dereference or a bad
// type assertion would.
type panicOnActivityInterceptor struct {
	interceptor.WorkerInterceptorBase
	activityName string
	value        any
	once         atomic.Bool
}

func (i *panicOnActivityInterceptor) InterceptWorkflow(
	_ workflow.Context,
	next interceptor.WorkflowInboundInterceptor,
) interceptor.WorkflowInboundInterceptor {
	return &panicOnActivityInbound{
		WorkflowInboundInterceptorBase: interceptor.WorkflowInboundInterceptorBase{Next: next},
		parent:                         i,
	}
}

type panicOnActivityInbound struct {
	interceptor.WorkflowInboundInterceptorBase
	parent *panicOnActivityInterceptor
}

func (i *panicOnActivityInbound) Init(outbound interceptor.WorkflowOutboundInterceptor) error {
	return i.Next.Init(&panicOnActivityOutbound{
		WorkflowOutboundInterceptorBase: interceptor.WorkflowOutboundInterceptorBase{Next: outbound},
		parent:                          i.parent,
	})
}

type panicOnActivityOutbound struct {
	interceptor.WorkflowOutboundInterceptorBase
	parent *panicOnActivityInterceptor
}

func (i *panicOnActivityOutbound) ExecuteActivity(
	ctx workflow.Context,
	activityType string,
	args ...interface{},
) workflow.Future {
	if activityType == i.parent.activityName && i.parent.once.CompareAndSwap(false, true) {
		panic(i.parent.value)
	}
	return i.Next.ExecuteActivity(ctx, activityType, args...)
}

// panicOnActivity installs the interceptor on the test environment.
func (s *RunWorkflowSuite) panicOnActivity(activityName string, value any) {
	s.env.SetWorkerOptions(worker.Options{
		Interceptors: []interceptor.WorkerInterceptor{
			&panicOnActivityInterceptor{activityName: activityName, value: value},
		},
	})
}

// TestPanicInBodyWritesFailedOutcome pins the #198 panic path: a panic inside
// the RunWorkflow body coroutine records runs.outcome='failed' through the
// existing recordOutcome writer before the workflow task fails, and the panic
// value is re-panicked unchanged.
func (s *RunWorkflowSuite) TestPanicInBodyWritesFailedOutcome() {
	key := "panic-body-1"
	panicValue := errors.New("boom: workflow body panic")
	s.panicOnActivity(UpdateRunStatusActivityName, panicValue)

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "panic path",
	})

	s.Require().True(s.env.IsWorkflowCompleted(), "the workflow task must fail visibly")
	s.Require().Error(err, "the re-panic must fail the workflow")
	s.Contains(err.Error(), panicValue.Error(), "the panic value must be re-panicked unchanged")
	s.False(temporal.IsCanceledError(err), "a panic is not a cancellation")
	s.expectTerminalOutcome(key, runs.OutcomeFailed)
	s.expectCleanup(runs.StageStatusFailed, runs.TaskStatusFailed)
	s.False(s.logs.has("info", "run outcome not applied"))
	s.False(s.logs.has("error", "record run outcome failed"))
}

// TestPanicOutcomeGuardRejectedAfterCancel pins the kill-path interaction from
// #198: the kill already recorded 'cancelled', so the store guard
// (WHERE outcome='running', first writer wins) rejects the panic path's
// 'failed' write. recordOutcome logs Applied=false at info and the re-panic
// proceeds unchanged.
func (s *RunWorkflowSuite) TestPanicOutcomeGuardRejectedAfterCancel() {
	key := "panic-guard-cancelled-1"
	s.outcomeApplied = false
	s.outcomeStored = string(runs.OutcomeCancelled)
	panicValue := errors.New("boom after cancel")
	s.panicOnActivity(UpdateRunStatusActivityName, panicValue)

	_, err := s.runWorkflow(RunInput{
		WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "panic after cancel",
	})

	s.Require().True(s.env.IsWorkflowCompleted(), "the workflow task must fail visibly")
	s.Require().Error(err, "the guard rejection must not swallow the panic")
	s.Contains(err.Error(), panicValue.Error(), "the re-panic must proceed unchanged")
	s.False(temporal.IsCanceledError(err), "a panic is not a cancellation")
	s.Require().Len(s.outcomeCalls, 1, "the panic path must attempt exactly one outcome write")
	s.Equal(runs.RunID(outcomeWorkspace, key), s.outcomeCalls[0].RunID)
	s.Equal(string(runs.OutcomeFailed), s.outcomeCalls[0].Outcome)
	s.True(s.logs.has("info", "run outcome not applied"),
		"a guard rejection must be logged at info")
	s.False(s.logs.has("error", "record run outcome failed"),
		"a guard rejection is not a lost outcome")
}

// TestPanicOutcomeDeterministicAcrossExecutions pins that the panic path adds
// no non-determinism: two fresh executions with the same input derive the same
// run id, schedule the same single outcome write and surface the same panic
// error.
func (s *RunWorkflowSuite) TestPanicOutcomeDeterministicAcrossExecutions() {
	key := "panic-deterministic-1"
	panicValue := errors.New("deterministic boom")

	runOnce := func() (workeract.UpdateRunOutcomeInput, string) {
		s.resetEnv()
		s.panicOnActivity(UpdateRunStatusActivityName, panicValue)
		_, err := s.runWorkflow(RunInput{
			WorkspaceID: outcomeWorkspace, IdempotencyKey: key, Name: "deterministic panic",
		})
		s.Require().Error(err)
		s.Require().Len(s.outcomeCalls, 1)
		return s.outcomeCalls[0], err.Error()
	}

	firstCall, firstErr := runOnce()
	secondCall, secondErr := runOnce()

	s.Equal(firstCall, secondCall, "the outcome write must be identical across executions")
	s.Equal(firstErr, secondErr, "the panic error must be identical across executions")
}

// ── Stage lifecycle wiring (#212 Part 2) ──────────────────────────

// TestStageLifecycle_RunningAndApprovedOnAcceptedTransition pins the normal
// stage lifecycle: ensureStageRun creates the row before pending → running on
// state start, and each accepted transition closes the current stage row as
// approved (agent states and the passed human gate alike).
func (s *RunWorkflowSuite) TestStageLifecycle_RunningAndApprovedOnAcceptedTransition() {
	workspace := uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001")
	key := "stage-lifecycle-normal-1"
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    workspace,
		IdempotencyKey: key,
		Name:           "stage lifecycle normal",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("design", result.Status)

	runID := runs.RunID(workspace, key)
	states := []string{"idea", "research", "requirements", "requirements_review"}
	// One running write and one terminal write per accepted transition.
	s.Require().Len(s.stageStatusCalls, 2*len(states))
	for i, state := range states {
		stageKey := fmt.Sprintf("%s:%s:%d", runID, state, 1)
		stageRunID := s.stageRunIDs[stageKey]
		s.Require().NotEmpty(stageRunID, "stage run for %s must be created", state)

		running := s.stageStatusCalls[2*i]
		s.Equal(workspace, running.WorkspaceID)
		s.Equal(stageRunID, running.StageRunID.String())
		s.Equal(string(runs.StageStatusPending), running.From)
		s.Equal(string(runs.StageStatusRunning), running.To)

		terminal := s.stageStatusCalls[2*i+1]
		s.Equal(stageRunID, terminal.StageRunID.String())
		s.Equal(string(runs.StageStatusRunning), terminal.From)
		s.Equal(string(runs.StageStatusApproved), terminal.To,
			"state %s must close approved on an accepted transition", state)
	}
	// ensureStageRun always precedes the running write: no stage row ever goes
	// running without an existing row.
	for i, created := range s.stageStatusCreatedBefore {
		s.Truef(created, "stage update %d must target an already-created stage row", i)
	}
	for _, id := range s.stageRunIDs {
		s.Equal(string(runs.StageStatusApproved), s.stageStatuses[id],
			"every stage row must end terminal")
	}
}

// TestStageLifecycle_RepeatedCycleNewRowOldStaysTerminal pins the feedback
// loop case: monitoring is actually re-entered in a later cycle, gets a NEW
// stage row (cycle suffix in the key), each monitoring row gets exactly one
// running and one terminal write, and the first row stays terminal approved
// and is never written again.
func (s *RunWorkflowSuite) TestStageLifecycle_RepeatedCycleNewRowOldStaysTerminal() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring","worker":"scheduled"},{"id":"research","worker":"agent"}],
		"transitions":[
			{"id":"3.14","from":"monitoring","to":"research","initiator":"scheduled","gate":null,"condition":"feedback task","error":{"status":"stay_in_state","audit":true,"escalation":"none"}},
			{"id":"3.99","from":"research","to":"monitoring","initiator":"scheduled","gate":null,"condition":"report","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}
		]
	}`)
	s.createRunOut.Status = "monitoring"

	// Three triggers: monitoring → research → monitoring → research, so
	// monitoring is re-entered once in a new cycle.
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To: "research", Actor: "scheduler",
		})
	}, 1*time.Millisecond)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To: "monitoring", Actor: "scheduler",
		})
	}, 2*time.Millisecond)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(TransitionRequestSignalName, TransitionCommand{
			To: "research", Actor: "scheduler",
		})
	}, 3*time.Millisecond)

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:       uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey:    "stage-lifecycle-cycle-1",
		Name:              "stage lifecycle repeated cycle",
		MaxFeedbackCycles: 3,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("research", result.Status)

	// monitoring:2, research:3, monitoring:4 (the cycle counter increments
	// before every scheduled transition).
	s.Require().Len(s.stageRunCalls, 3)
	var monitoringCalls []workeract.CreateStageRunInput
	for _, c := range s.stageRunCalls {
		if strings.Contains(c.IdempotencyKey, ":monitoring:") {
			monitoringCalls = append(monitoringCalls, c)
		}
	}
	s.Require().Len(monitoringCalls, 2, "monitoring must be re-entered in a new cycle")
	s.NotEqual(monitoringCalls[0].IdempotencyKey, monitoringCalls[1].IdempotencyKey,
		"the re-entered state must get a fresh cycle key")
	oldID := s.stageRunIDs[monitoringCalls[0].IdempotencyKey]
	newID := s.stageRunIDs[monitoringCalls[1].IdempotencyKey]
	s.NotEqual(oldID, newID, "the repeated cycle must create a NEW monitoring stage row")

	updatesByID := map[string][]workeract.UpdateStageRunStatusInput{}
	for _, in := range s.stageStatusCalls {
		updatesByID[in.StageRunID.String()] = append(updatesByID[in.StageRunID.String()], in)
	}
	for _, id := range []string{oldID, newID} {
		calls := updatesByID[id]
		s.Require().Len(calls, 2, "each monitoring stage row gets one running and one terminal write")
		s.Equal(string(runs.StageStatusPending), calls[0].From)
		s.Equal(string(runs.StageStatusRunning), calls[0].To)
		s.Equal(string(runs.StageStatusRunning), calls[1].From)
		s.Equal(string(runs.StageStatusApproved), calls[1].To)
	}

	// The first monitoring row closes approved and is never written again.
	firstTerminalIdx := -1
	for i, in := range s.stageStatusCalls {
		if in.StageRunID.String() == oldID &&
			in.From == string(runs.StageStatusRunning) &&
			in.To == string(runs.StageStatusApproved) {
			firstTerminalIdx = i
		}
	}
	s.Require().NotEqual(-1, firstTerminalIdx, "the first monitoring row must close approved")
	for i := firstTerminalIdx + 1; i < len(s.stageStatusCalls); i++ {
		s.NotEqual(oldID, s.stageStatusCalls[i].StageRunID.String(),
			"the first monitoring row must never be written again after it closes")
	}
	s.Equal(string(runs.StageStatusApproved), s.stageStatuses[oldID],
		"the old cycle stage row must stay terminal")
	s.Equal(string(runs.StageStatusApproved), s.stageStatuses[newID])
}

// TestStageLifecycle_GateRejectionIdempotentReplay pins the natural
// gate-rejection continuation: the human gate rejects once (stay_in_state), the
// loop re-enters requirements_review in the same cycle and re-issues
// pending → running on the SAME row that is already running. The store guard
// reports Applied == false (stored status equals the requested To), the
// workflow logs it at info and does not fail, and the accepted second gate pass
// closes the row approved.
func (s *RunWorkflowSuite) TestStageLifecycle_GateRejectionIdempotentReplay() {
	workspace := uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001")
	key := "stage-lifecycle-gate-reject-replay-1"
	gateCalls := 0
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
		if in.GateName == "requirements_approved" {
			gateCalls++
			if gateCalls == 1 {
				return workeract.GateCheckOutput{
					Approved: false,
					GateType: string(gates.GateTypeAuto),
					Reason:   "needs rework",
				}, nil
			}
		}
		return workeract.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})

	result, err := s.runWorkflow(RunInput{
		WorkspaceID:    workspace,
		IdempotencyKey: key,
		Name:           "stage lifecycle gate rejection idempotent replay",
	})
	s.NoError(err, "an idempotent replay (Applied == false, stored == To) must never fail the workflow")
	s.Require().NotNil(result)
	s.Equal("design", result.Status)
	s.True(s.logs.has("info", "stage run status not applied"),
		"the idempotent replay must be logged at info")
	s.expectTerminalOutcome(key, runs.OutcomeSucceeded)

	runID := runs.RunID(workspace, key)
	reviewID := s.stageRunIDs[fmt.Sprintf("%s:%s:%d", runID, "requirements_review", 1)]
	s.Require().NotEmpty(reviewID, "requirements_review stage row must be created")

	// Exact call sequence: running + terminal for idea, research and
	// requirements (6 calls), then THREE writes for requirements_review:
	// pending → running (applied), the re-issued pending → running (idempotent
	// replay, Applied == false), running → approved (applied).
	s.Require().Len(s.stageStatusCalls, 9)
	s.Require().Len(s.stageStatusApplied, 9)

	for i, state := range []string{"idea", "research", "requirements"} {
		stageID := s.stageRunIDs[fmt.Sprintf("%s:%s:%d", runID, state, 1)]
		running := s.stageStatusCalls[2*i]
		s.Equal(stageID, running.StageRunID.String())
		s.Equal(string(runs.StageStatusPending), running.From)
		s.Equal(string(runs.StageStatusRunning), running.To)
		s.True(s.stageStatusApplied[2*i])
		terminal := s.stageStatusCalls[2*i+1]
		s.Equal(stageID, terminal.StageRunID.String())
		s.Equal(string(runs.StageStatusRunning), terminal.From)
		s.Equal(string(runs.StageStatusApproved), terminal.To)
		s.True(s.stageStatusApplied[2*i+1])
	}

	firstRunning := s.stageStatusCalls[6]
	s.Equal(reviewID, firstRunning.StageRunID.String())
	s.Equal(string(runs.StageStatusPending), firstRunning.From)
	s.Equal(string(runs.StageStatusRunning), firstRunning.To)
	s.True(s.stageStatusApplied[6])

	replay := s.stageStatusCalls[7]
	s.Equal(reviewID, replay.StageRunID.String(),
		"the re-issued write must target the same row")
	s.Equal(string(runs.StageStatusPending), replay.From)
	s.Equal(string(runs.StageStatusRunning), replay.To)
	s.False(s.stageStatusApplied[7],
		"the re-issued pending → running on the running row must report Applied == false")

	closing := s.stageStatusCalls[8]
	s.Equal(reviewID, closing.StageRunID.String())
	s.Equal(string(runs.StageStatusRunning), closing.From)
	s.Equal(string(runs.StageStatusApproved), closing.To,
		"the accepted gate pass must close the same row approved")
	s.True(s.stageStatusApplied[8])
	s.Equal(string(runs.StageStatusApproved), s.stageStatuses[reviewID])
}

// TestStageLifecycle_ReplayDeterminism pins that the stage lifecycle writes
// are deterministic: two fresh executions with the same input schedule the
// same sequence of activity calls with identical inputs (stage_run_id,
// workspace, from, to).
func (s *RunWorkflowSuite) TestStageLifecycle_ReplayDeterminism() {
	workspace := uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001")
	key := "stage-lifecycle-replay-1"
	runOnce := func() []workeract.UpdateStageRunStatusInput {
		s.resetEnv()
		result, err := s.runWorkflow(RunInput{
			WorkspaceID:    workspace,
			IdempotencyKey: key,
			Name:           "stage lifecycle replay",
		})
		s.Require().NoError(err)
		s.Require().NotNil(result)
		return append([]workeract.UpdateStageRunStatusInput(nil), s.stageStatusCalls...)
	}

	firstCalls := runOnce()
	secondCalls := runOnce()
	s.Require().Len(firstCalls, 8)
	s.Equal(firstCalls, secondCalls,
		"stage lifecycle writes must be identical across executions")
	for _, c := range firstCalls {
		s.NotEqual(uuid.Nil, c.StageRunID, "stage_run_id must be deterministic")
	}
}

// TestStageTerminalStatus pins the terminal mapping derived from the contract
// worker classification and the gate outcome. The contract defines no skipped
// transition, so skipped is never emitted.
func TestStageTerminalStatus(t *testing.T) {
	data, err := os.ReadFile(fullContractPath())
	if err != nil {
		t.Fatalf("read contract: %v", err)
	}
	contract, err := statemachine.Parse(data)
	if err != nil {
		t.Fatalf("parse contract: %v", err)
	}
	if got := stageTerminalStatus(contract, "idea", true); got != runs.StageStatusApproved {
		t.Errorf("agent state terminal status = %q, want approved", got)
	}
	if got := stageTerminalStatus(contract, "requirements_review", true); got != runs.StageStatusApproved {
		t.Errorf("passed human gate terminal status = %q, want approved", got)
	}
	if got := stageTerminalStatus(contract, "requirements_review", false); got != runs.StageStatusRejected {
		t.Errorf("rejected human gate terminal status = %q, want rejected", got)
	}
}

// ── Task run lifecycle wiring (#212 Part 5) ────────────────────────

// taskRunLifecycleAgent is the agent UUID of the task lifecycle tests: the
// child creates its task_runs row only when every identifier resolves.
var taskRunLifecycleAgent = uuid.MustParse("33333333-3333-4333-8333-333333333333")

// taskRunLifecycleInput drives RunWorkflow with a REAL TaskRunWorkflow child and
// a resolvable agent, so the child writes its own task_runs row.
func (s *RunWorkflowSuite) taskRunLifecycleInput(key string) RunInput {
	return RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key,
		Name:              "task lifecycle",
		AgentID:           taskRunLifecycleAgent.String(),
		DefaultMaxCostUSD: 3.0,
		DefaultMaxSteps:   60,
	}
}

// registerSuccessfulAgentStep scripts the AgentStep activity of the real child:
// every step returns a package, so each child completes on its first step.
func (s *RunWorkflowSuite) registerSuccessfulAgentStep() {
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ agent.StepInput) (*agent.StepResult, error) {
		return &agent.StepResult{
			Usage: client.LLMUsage{TotalCostUSD: 0.01},
			Handoff: &handoff.HandoffPackage{
				Goal:                 "done",
				ContextRefs:          []string{"sem://p/1"},
				AcceptanceCriteria:   []string{"ok"},
				ExpectedOutputSchema: json.RawMessage(`{"type":"object"}`),
			},
		}, nil
	}, activity.RegisterOptions{Name: AgentStepActivityName})
}

// taskRunIDOf applies the deterministic task formula of runAgentChild.
func taskRunIDOf(runID uuid.UUID, state string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceURL,
		[]byte(fmt.Sprintf("ai-sdlc-factory:task:%s:%s", runID, state)))
}

// reworkTaskRunIDOf applies the deterministic rework formula of returnToSender.
func reworkTaskRunIDOf(runID uuid.UUID, state string, sequence int64) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceURL,
		[]byte(fmt.Sprintf("ai-sdlc-factory:rework:%s:%s:%d", runID, state, sequence)))
}

// taskUpdatesByID groups the recorded task status writes by task run id.
func (s *RunWorkflowSuite) taskUpdatesByID() map[string][]workeract.UpdateTaskRunStatusInput {
	byID := map[string][]workeract.UpdateTaskRunStatusInput{}
	for _, in := range s.taskStore.updated {
		id := in.TaskRunID.String()
		byID[id] = append(byID[id], in)
	}
	return byID
}

// TestTaskRunLifecycle_AgentStatesCreateAndCloseCompleted pins the wiring of
// #212 Part 5 at the RunWorkflow boundary: every agent state spawns a child
// that creates its own task_runs row with the deterministic TaskRunID, bound to
// the stage run of the state it executes, and closes it completed.
func (s *RunWorkflowSuite) TestTaskRunLifecycle_AgentStatesCreateAndCloseCompleted() {
	key := "task-lifecycle-agent-1"
	s.realChild = true
	s.registerSuccessfulAgentStep()

	result, err := s.runWorkflow(s.taskRunLifecycleInput(key))
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("design", result.Status)

	runID := runs.RunID(outcomeWorkspace, key)
	// idea, research and requirements are agent states; requirements_review is
	// human, so exactly three children run and create three rows.
	states := []string{"idea", "research", "requirements"}
	s.Require().Len(s.taskStore.created, len(states))

	byID := s.taskUpdatesByID()
	for i, state := range states {
		create := s.taskStore.created[i]
		wantTaskID := taskRunIDOf(runID, state)
		stageKey := fmt.Sprintf("%s:%s:%d", runID, state, 1)
		s.Require().NotEmpty(s.stageRunIDs[stageKey], "stage run for %s must be created", state)

		s.Equal(outcomeWorkspace, create.WorkspaceID)
		s.Equalf(wantTaskID, create.TaskRunID,
			"the %s child must use the deterministic task formula", state)
		s.Equal(s.stageRunIDs[stageKey], create.StageRunID.String(),
			"the %s task row must be bound to the stage run of its state", state)
		s.Equal(taskRunLifecycleAgent, create.AgentID,
			"the task row must carry the agent resolved from the run input")

		updates := byID[wantTaskID.String()]
		s.Require().Lenf(updates, 2, "the %s task row gets one running and one terminal write", state)
		s.Equal(string(runs.TaskStatusPending), updates[0].From)
		s.Equal(string(runs.TaskStatusRunning), updates[0].To)
		s.Equal(string(runs.TaskStatusRunning), updates[1].From)
		s.Equal(string(runs.TaskStatusCompleted), updates[1].To)
		s.Equal(string(runs.TaskStatusCompleted),
			s.taskStore.status(wantTaskID), "the %s task row must end completed", state)
	}
	// No status is written for a row that does not exist.
	for i, saw := range s.taskStore.updateSawRow {
		s.Truef(saw, "task status update %d must target an already-created row", i)
	}
}

// TestTaskRunLifecycle_ReworkChildOwnRow pins the rework branch: a rejected
// review starts a rework child that gets its OWN deterministic row (the rework
// formula), bound to the stage run of the review that rejected the work, and
// closes it completed.
func (s *RunWorkflowSuite) TestTaskRunLifecycle_ReworkChildOwnRow() {
	key := "task-lifecycle-rework-1"
	gateCalls := 0
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
		if in.GateName == "requirements_approved" {
			gateCalls++
			if gateCalls == 1 {
				return workeract.GateCheckOutput{
					Approved: false,
					GateType: string(gates.GateTypeAuto),
					Reason:   "needs rework",
				}, nil
			}
		}
		return workeract.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})
	s.realChild = true
	s.registerSuccessfulAgentStep()

	result, err := s.runWorkflow(s.taskRunLifecycleInput(key))
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("design", result.Status)

	runID := runs.RunID(outcomeWorkspace, key)
	reviewStageID := s.stageRunIDs[fmt.Sprintf("%s:%s:%d", runID, "requirements_review", 1)]
	s.Require().NotEmpty(reviewStageID, "requirements_review stage row must be created")

	// idea, research, requirements and the rework child of requirements.
	s.Require().Len(s.taskStore.created, 4)
	rework := s.taskStore.created[3]
	// The sequence is incremented before every attempt, including the rejected
	// gate pass, so the rework child of the first rejection carries 4.
	wantReworkID := reworkTaskRunIDOf(runID, "requirements", 4)
	s.Equal(wantReworkID, rework.TaskRunID,
		"the rework child must use the deterministic rework formula")
	s.Equal(reviewStageID, rework.StageRunID.String(),
		"the rework task row must be bound to the rejecting review stage run")
	s.NotEqual(taskRunIDOf(runID, "requirements"), rework.TaskRunID,
		"the rework row must be distinct from the producer state row")

	updates := s.taskUpdatesByID()[wantReworkID.String()]
	s.Require().Len(updates, 2)
	s.Equal(string(runs.TaskStatusPending), updates[0].From)
	s.Equal(string(runs.TaskStatusRunning), updates[0].To)
	s.Equal(string(runs.TaskStatusCompleted), updates[1].To)
	s.Equal(string(runs.TaskStatusCompleted), s.taskStore.status(wantReworkID))
}

// TestTaskRunLifecycle_HumanStatesCreateNoRows pins that a human state spawns no
// child and therefore writes no task_runs row: the rows of a run are exactly
// the rows of its agent states.
func (s *RunWorkflowSuite) TestTaskRunLifecycle_HumanStatesCreateNoRows() {
	key := "task-lifecycle-human-1"
	s.realChild = true
	s.registerSuccessfulAgentStep()

	result, err := s.runWorkflow(s.taskRunLifecycleInput(key))
	s.NoError(err)
	s.Require().NotNil(result)

	runID := runs.RunID(outcomeWorkspace, key)
	reviewStageID := s.stageRunIDs[fmt.Sprintf("%s:%s:%d", runID, "requirements_review", 1)]
	s.Require().NotEmpty(reviewStageID, "the human state must still own a stage row")

	agentStates := []string{"idea", "research", "requirements"}
	s.Require().Len(s.taskStore.created, len(agentStates))
	for _, create := range s.taskStore.created {
		s.NotEqual(reviewStageID, create.StageRunID.String(),
			"a human state must not own a task_runs row")
	}
}

// TestTaskRunLifecycle_StageRunIDPropagation pins the RunWorkflow → child
// wiring of the stage run id: every child (agent state and rework alike)
// receives the stage run it belongs to, so the task row it creates is bound to
// the right stage.
func (s *RunWorkflowSuite) TestTaskRunLifecycle_StageRunIDPropagation() {
	key := "task-lifecycle-propagation-1"
	gateCalls := 0
	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
		if in.GateName == "requirements_approved" {
			gateCalls++
			if gateCalls == 1 {
				return workeract.GateCheckOutput{
					Approved: false,
					GateType: string(gates.GateTypeAuto),
					Reason:   "needs rework",
				}, nil
			}
		}
		return workeract.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})

	_, err := s.runWorkflow(RunInput{
		WorkspaceID:    outcomeWorkspace,
		IdempotencyKey: key,
		Name:           "task lifecycle propagation",
	})
	s.NoError(err)

	runID := runs.RunID(outcomeWorkspace, key)
	reviewStageID := s.stageRunIDs[fmt.Sprintf("%s:%s:%d", runID, "requirements_review", 1)]
	s.Require().NotEmpty(reviewStageID)

	// idea, research, requirements (agent states) and the rework child.
	s.Require().Len(s.childInputs, 4)
	var bound []string
	for _, in := range s.childInputs {
		s.NotEmpty(in.StageRunID, "every child must receive the stage run it belongs to")
		s.Truef(s.stageRunIDSet[in.StageRunID],
			"stage_run_id %q must be a stage row created by RunWorkflow", in.StageRunID)
		bound = append(bound, in.StageRunID)
		if len(in.IncomingFeedback) > 0 {
			s.Equal(reviewStageID, in.StageRunID,
				"the rework child must be bound to the rejecting review stage run")
		}
	}
	s.Equal([]string{
		s.stageRunIDs[fmt.Sprintf("%s:%s:%d", runID, "idea", 1)],
		s.stageRunIDs[fmt.Sprintf("%s:%s:%d", runID, "research", 1)],
		s.stageRunIDs[fmt.Sprintf("%s:%s:%d", runID, "requirements", 1)],
		reviewStageID,
	}, bound, "children must be bound to the stage run of the state they execute")
}
