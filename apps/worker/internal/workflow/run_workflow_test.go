package workflow

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	workeract "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/gates"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/handoff"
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
		{"id": "idea", "label": "Idea"},
		{"id": "research", "label": "Research"},
		{"id": "requirements", "label": "Requirements"},
		{"id": "requirements_review", "label": "RequirementsReview"},
		{"id": "design", "label": "Design"}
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
	env              *testsuite.TestWorkflowEnvironment
	auditEvents      *mockAuditActivity
	contractJSON     []byte
	createRunOut     workeract.CreateRunOutput
	createRunIn      workeract.CreateRunInput
	updateCalls      []workeract.UpdateRunStatusInput
	updateErrOnFirst bool
	updateErrCount   int
	getRunStatus     string
	gateApproved     bool
	gateReason       string
}

func TestRunWorkflowSuite(t *testing.T) {
	suite.Run(t, new(RunWorkflowSuite))
}

func (s *RunWorkflowSuite) SetupTest() {
	s.env = s.NewTestWorkflowEnvironment()
	s.auditEvents = &mockAuditActivity{}
	s.contractJSON = []byte(minimalContract)
	s.createRunOut = workeract.CreateRunOutput{
		RunID:  "a1b2c3d4-0000-4000-8000-000000000001",
		Status: "idea",
	}
	s.getRunStatus = "design"
	s.gateApproved = true
	s.updateCalls = nil
	s.updateErrOnFirst = false
	s.updateErrCount = 0

	s.registerActivities()
	s.registerChildWorkflow()
	s.env.RegisterWorkflow(RunWorkflow)
}

func (s *RunWorkflowSuite) registerChildWorkflow() {
	s.env.RegisterWorkflowWithOptions(func(_ workflow.Context, in TaskRunInput) (*TaskRunResult, error) {
		_ = in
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
		return workeract.LoadSDLCContractOutput{ContractJSON: s.contractJSON}, nil
	}, activity.RegisterOptions{Name: LoadSDLCContractActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.CreateRunInput) (workeract.CreateRunOutput, error) {
		s.createRunIn = in
		out := s.createRunOut
		if out.RunID == "" {
			out.RunID = uuid.New().String()
		}
		if out.Status == "" {
			out.Status = "idea"
		}
		out.SpecsPinned = len(in.SpecsSnapshot) > 0
		return out, nil
	}, activity.RegisterOptions{Name: CreateRunActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.CreateStageRunInput) (workeract.CreateStageRunOutput, error) {
		return workeract.CreateStageRunOutput{
			StageRunID: uuid.New().String(),
			Status:     "pending",
			Created:    true,
		}, nil
	}, activity.RegisterOptions{Name: CreateStageRunActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.UpdateRunStatusInput) (workeract.UpdateRunStatusOutput, error) {
		s.updateCalls = append(s.updateCalls, in)
		s.updateErrCount++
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
		return workeract.GetRunOutput{RunID: in.RunID.String(), Status: s.getRunStatus}, nil
	}, activity.RegisterOptions{Name: GetRunActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in workeract.GateCheckInput) (workeract.GateCheckOutput, error) {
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
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.ApprovalExpireInput) error { return nil }, activity.RegisterOptions{Name: ApprovalExpireActivityName})
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ workeract.ApprovalDecideInput) error { return nil }, activity.RegisterOptions{Name: ApprovalDecideActivityName})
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
		WorkspaceID:    uuid.MustParse("a1b2c3d4-0000-4000-8000-000000000001"),
		IdempotencyKey: "ac2-rework-1",
		Name:           "AC2 return to sender",
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("design", result.Status)

	found := false
	for _, ev := range s.auditEvents.events {
		if ev.Action == sdkaudit.ActionRunStatusChanged {
			if ev.Details["status"] == "stay_in_state" && ev.Details["reason"] == "needs rework" {
				found = true
			}
		}
	}
	s.True(found, "expected stay_in_state audit for gate rejection")
}

func (s *RunWorkflowSuite) TestAC3_FeedbackLoop() {
	// monitoring → research → monitoring, both scheduled, so the feedback
	// budget (max one cycle) is the only thing that stops the loop.
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring"},{"id":"research"}],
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
}

func (s *RunWorkflowSuite) TestAC3_FeedbackTimeout() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring"},{"id":"research"}],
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
	s.Equal(int64(0), result.Transitions)
	s.Empty(s.updateCalls)
}

func (s *RunWorkflowSuite) TestAC3_FeedbackIllegalThenLegal() {
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring"},{"id":"research"}],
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
		"states":[{"id":"in_dev"},{"id":"code_review"}],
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
