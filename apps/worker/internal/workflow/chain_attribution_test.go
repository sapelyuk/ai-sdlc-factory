package workflow

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"

	gateact "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/agent"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/audit"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/client"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/gates"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/handoff"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// GatedAttributionSuite runs the full gated path (SDLCWorkflow -> ChainWorkflow
// -> TaskRunWorkflow) with mocked activities, so the end-to-end attribution of
// the caller TaskRunID is verified at the audit level (issue #136 AC3/AC4).
type GatedAttributionSuite struct {
	suite.Suite
	testsuite.WorkflowTestSuite
	env         *testsuite.TestWorkflowEnvironment
	auditEvents *mockAuditActivity
	stepInputs  []agent.StepInput
}

func TestGatedAttributionSuite(t *testing.T) {
	suite.Run(t, new(GatedAttributionSuite))
}

func (s *GatedAttributionSuite) SetupTest() {
	s.env = s.NewTestWorkflowEnvironment()
	s.auditEvents = &mockAuditActivity{}
	s.stepInputs = nil

	s.env.RegisterActivityWithOptions(s.auditEvents.Execute, activity.RegisterOptions{
		Name: AuditRecordActivityName,
	})
	// Mock AgentStep: returns a valid terminal handoff after 1 step.
	s.env.RegisterActivityWithOptions(func(_ context.Context, input agent.StepInput) (*agent.StepResult, error) {
		s.stepInputs = append(s.stepInputs, input)
		return &agent.StepResult{
			Messages: []client.ChatMessage{{Role: "assistant", Content: "done"}},
			Usage:    client.LLMUsage{TotalCostUSD: 0.01},
			Handoff: &handoff.HandoffPackage{
				Goal:                 "Gated output",
				ContextRefs:          []string{"sem://project/1"},
				AcceptanceCriteria:   []string{"criterion"},
				ExpectedOutputSchema: json.RawMessage(`{"type":"object"}`),
				Metadata:             &handoff.HandoffMetadata{SourceAgentID: "agent-dev"},
			},
		}, nil
	}, activity.RegisterOptions{Name: AgentStepActivityName})
	// Auto gate: always passes.
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ gateact.GateCheckInput) (gateact.GateCheckOutput, error) {
		return gateact.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}, nil
	}, activity.RegisterOptions{Name: GateCheckActivityName})

	s.env.RegisterWorkflow(SDLCWorkflow)
	s.env.RegisterWorkflow(ChainWorkflow)
	s.env.RegisterWorkflow(TaskRunWorkflow)
}

func (s *GatedAttributionSuite) AfterTest(suiteName, testName string) {
	s.auditEvents.events = nil
	s.stepInputs = nil
}

// TestGatedPath_AuditRunStartedCarriesCallerTaskRunID verifies issue #136 AC4:
// when SDLCWorkflow has a Gate set, the run_started audit event of the gated
// path carries the caller-tracked TaskRunID.
func (s *GatedAttributionSuite) TestGatedPath_AuditRunStartedCarriesCallerTaskRunID() {
	const expectedTaskRunID = "0190f0e0-0000-7000-8000-0000000000bb"

	input := SDLCInput{
		TaskRunID:         expectedTaskRunID,
		WorkspaceID:       uuid.MustParse("55555555-5555-4555-8555-555555555555"),
		RunID:             "run-attr-1",
		TaskID:            "task-attr-1",
		AgentID:           "agent-dev",
		Profile:           "code-fast",
		TaskDesc:          "implement feature",
		DefaultMaxCostUSD: 10.0,
		DefaultMaxSteps:   50,
		Gate:              &GateSpec{Name: gates.GateCIGreen},
		Team:              sdlcSingleAgentTeam(),
	}

	s.env.ExecuteWorkflow(SDLCWorkflow, input)
	s.True(s.env.IsWorkflowCompleted())
	s.Require().NoError(s.env.GetWorkflowError())

	// AC4: the run_started audit event on the gated path carries the caller
	// TaskRunID in both ResourceID and Details.
	var runStartedEvents []audit.Event
	for _, ev := range s.auditEvents.events {
		if ev.Action == sdkaudit.ActionRunStarted {
			runStartedEvents = append(runStartedEvents, ev)
		}
	}
	s.Require().Len(runStartedEvents, 1,
		"single-agent gated path produces exactly one task run")
	s.Equal(expectedTaskRunID, runStartedEvents[0].ResourceID)
	s.Equal(expectedTaskRunID, runStartedEvents[0].Details["task_run_id"])
}

// TestGatedPath_StepInputCarriesCallerTaskRunID verifies issue #136 AC3:
// the first agent step (source of LLM/tool attribution) on the gated path
// receives the caller-tracked TaskRunID. This is the worker-level check of
// the attribution path that feeds into llm_logical_calls and tool MCP meta.
func (s *GatedAttributionSuite) TestGatedPath_StepInputCarriesCallerTaskRunID() {
	const expectedTaskRunID = "0190f0e0-0000-7000-8000-0000000000cc"

	input := SDLCInput{
		TaskRunID:         expectedTaskRunID,
		WorkspaceID:       uuid.MustParse("66666666-6666-4666-8666-666666666666"),
		RunID:             "run-attr-2",
		TaskID:            "task-attr-2",
		AgentID:           "agent-dev",
		Profile:           "code-fast",
		TaskDesc:          "implement feature",
		DefaultMaxCostUSD: 10.0,
		DefaultMaxSteps:   50,
		Gate:              &GateSpec{Name: gates.GateCIGreen},
		Team:              sdlcSingleAgentTeam(),
	}

	s.env.ExecuteWorkflow(SDLCWorkflow, input)
	s.True(s.env.IsWorkflowCompleted())
	s.Require().NoError(s.env.GetWorkflowError())

	// AC3: the captured StepInput on the first (and only) chain step carries
	// the caller TaskRunID.
	s.Require().NotEmpty(s.stepInputs, "AgentStep must have been called on the gated path")
	s.Equal(expectedTaskRunID, s.stepInputs[0].TaskRunID)
}
