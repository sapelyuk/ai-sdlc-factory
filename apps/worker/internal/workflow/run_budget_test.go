package workflow

import (
	"context"
	"time"

	"go.temporal.io/sdk/activity"

	workeract "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/audit"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/gates"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// budgetWarningEvents returns the budget_warning events recorded by the run.
func (s *RunWorkflowSuite) budgetWarningEvents() []audit.Event {
	var out []audit.Event
	for _, ev := range s.auditEvents.events {
		if ev.Action == sdkaudit.ActionBudgetWarning {
			out = append(out, ev)
		}
	}
	return out
}

// budgetExceededEvents returns the budget_exceeded events recorded by the run.
func (s *RunWorkflowSuite) budgetExceededEvents() []audit.Event {
	var out []audit.Event
	for _, ev := range s.auditEvents.events {
		if ev.Action == sdkaudit.ActionBudgetExceeded {
			out = append(out, ev)
		}
	}
	return out
}

// budgetTestContract extends minimalContract with one more agent state
// (design → architecture): the state after the gate must still have an
// outgoing transition so the loop reaches its child and the run-level budget
// gate fires before it (the loop breaks at a terminal state before any child).
const budgetTestContract = `{
	"version": "1.0",
	"states": [
		{"id": "idea", "label": "Idea", "worker": "agent"},
		{"id": "research", "label": "Research", "worker": "agent"},
		{"id": "requirements", "label": "Requirements", "worker": "agent"},
		{"id": "requirements_review", "label": "RequirementsReview", "worker": "human"},
		{"id": "design", "label": "Design", "worker": "agent"},
		{"id": "architecture", "label": "Architecture", "worker": "agent"}
	],
	"transitions": [
		{"id": "3.1", "from": "idea", "to": "research", "initiator": "run_workflow", "gate": null, "condition": "captured", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}},
		{"id": "3.2", "from": "research", "to": "requirements", "initiator": "run_workflow", "gate": null, "condition": "findings", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}},
		{"id": "3.3", "from": "requirements", "to": "requirements_review", "initiator": "run_workflow", "gate": null, "condition": "prd", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}},
		{"id": "3.4", "from": "requirements_review", "to": "design", "initiator": "human_approval", "gate": "requirements_approved", "condition": "approved", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}},
		{"id": "3.5", "from": "design", "to": "architecture", "initiator": "run_workflow", "gate": null, "condition": "mockups", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}}
	]
}`

// rejectGateOnce makes the requirements_approved gate reject its first
// evaluation and approve afterwards, so the run starts one rework child.
func (s *RunWorkflowSuite) rejectGateOnce() {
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
}

// TestRunBudgetExceededCost_AbortsRun pins the run-level cost hard stop
// (issue #197, PR B): two agent children cross MaxCostUSD, the run aborts
// before the third child starts, the error names the limit, the run records
// outcome='failed' and the stop is audited as budget_exceeded level=run.
func (s *RunWorkflowSuite) TestRunBudgetExceededCost_AbortsRun() {
	key := "run-budget-cost-1"
	s.childResults = []*TaskRunResult{
		{TotalCostUSD: 60, Steps: 1},
		{TotalCostUSD: 50, Steps: 1},
	}
	_, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key,
		Name:              "run budget cost abort",
		MaxCostUSD:        100,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "run: budget exceeded (cost 110.0000 >= 100.0000)")
	s.Len(s.childInputs, 2, "no third child may start after the breach")
	s.expectFailedRun(err, key)

	exceeded := s.budgetExceededEvents()
	s.Require().Len(exceeded, 1)
	s.Equal("run", exceeded[0].Details["level"])
	s.Equal("usd", exceeded[0].Details["unit"])
	s.Equal(float64(110), exceeded[0].Details["current"])
}

// TestRunBudgetExceededSteps_AbortsRun is the steps counterpart of the cost
// abort test (issue #197, PR B).
func (s *RunWorkflowSuite) TestRunBudgetExceededSteps_AbortsRun() {
	key := "run-budget-steps-1"
	s.childResults = []*TaskRunResult{
		{TotalCostUSD: 0.1, Steps: 6},
		{TotalCostUSD: 0.1, Steps: 6},
	}
	_, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key,
		Name:              "run budget steps abort",
		MaxSteps:          10,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "run: budget exceeded (steps 12 >= 10)")
	s.Len(s.childInputs, 2, "no third child may start after the breach")
	s.expectFailedRun(err, key)

	exceeded := s.budgetExceededEvents()
	s.Require().Len(exceeded, 1)
	s.Equal("run", exceeded[0].Details["level"])
	s.Equal("steps", exceeded[0].Details["unit"])
	s.Equal(float64(12), exceeded[0].Details["current"])
}

// TestRunBudgetWarn80_CrossAxisHardStopSuppressesWarnings pins the cross-axis
// ordering of warn80 (issue #197, review round 1): once any configured hard
// limit is reached, NO 80% warning may fire on either axis — here steps are
// over the hard limit (12 >= 10) while cost (90) sits in the cost 80-100%
// band, so neither the cost warning nor a steps warning is emitted. The next
// checkBeforeChild then aborts with the steps hard stop. The existing
// single-axis dedup behavior is pinned by TestRunBudgetWarning80_OncePerRun.
func (s *RunWorkflowSuite) TestRunBudgetWarn80_CrossAxisHardStopSuppressesWarnings() {
	key := "run-budget-cross-axis-1"
	s.childResults = []*TaskRunResult{
		{TotalCostUSD: 90, Steps: 12},
	}
	_, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key,
		Name:              "run budget cross-axis ordering",
		MaxCostUSD:        100,
		MaxSteps:          10,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "run: budget exceeded (steps 12 >= 10)")
	s.Len(s.childInputs, 1, "no child may start after the steps hard stop")
	s.expectFailedRun(err, key)

	s.Empty(s.budgetWarningEvents(),
		"no 80% warning may fire once a configured hard limit is reached")

	exceeded := s.budgetExceededEvents()
	s.Require().Len(exceeded, 1)
	s.Equal("run", exceeded[0].Details["level"])
	s.Equal("steps", exceeded[0].Details["unit"])
	s.Equal(float64(12), exceeded[0].Details["current"])
}

// TestRunBudgetWarning80_OncePerRun pins the 80% warning dedup (mirroring
// #138): each threshold fires once per run even though several children
// cross it, and the run completes when the hard limit is not reached.
func (s *RunWorkflowSuite) TestRunBudgetWarning80_OncePerRun() {
	key := "run-budget-warn80-1"
	s.childResults = []*TaskRunResult{
		{TotalCostUSD: 85, Steps: 45},
		{TotalCostUSD: 5, Steps: 2},
		{TotalCostUSD: 5, Steps: 2},
		{TotalCostUSD: 0, Steps: 0},
	}
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key,
		Name:              "run budget warning once",
		MaxCostUSD:        100,
		MaxSteps:          50,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.expectTerminalOutcome(key, runs.OutcomeSucceeded)
	s.Empty(s.budgetExceededEvents())

	warnings := s.budgetWarningEvents()
	s.Require().Len(warnings, 2, "one warning per threshold per run")
	var costWarnings, stepsWarnings int
	for _, w := range warnings {
		s.Equal("run", w.Details["level"])
		switch w.Details["unit"] {
		case "usd":
			costWarnings++
		case "steps":
			stepsWarnings++
		}
	}
	s.Equal(1, costWarnings, "the cost 80% warning must fire once per run")
	s.Equal(1, stepsWarnings, "the steps 80% warning must fire once per run")
}

// TestDayBudgetExceeded_AbortsBeforeAgent pins the day-level hard stop
// (issue #197, PR B): an exceeded day budget aborts before the first agent
// child, no child is started, the run records outcome='failed' and the stop
// is audited with level=day.
func (s *RunWorkflowSuite) TestDayBudgetExceeded_AbortsBeforeAgent() {
	key := "day-budget-exceeded-1"
	s.dayCheckOut = &workeract.BudgetDailyCheckOutput{SpentToday: 60, Exceeded: true}
	_, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key,
		Name:              "day budget exceeded",
		DayMaxCostUSD:     50,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "budget_exceeded_daily")
	s.Empty(s.childInputs, "no agent child may start when the day budget is spent")
	s.Equal(1, s.dayCheckCalls)
	s.expectFailedRun(err, key)

	exceeded := s.budgetExceededEvents()
	s.Require().Len(exceeded, 1)
	s.Equal("day", exceeded[0].Details["level"])
	s.Equal("usd", exceeded[0].Details["unit"])
	s.Equal(float64(60), exceeded[0].Details["current"])
}

// TestDayBudgetWarning80 pins the day-level 80% warning (issue #197, PR B):
// the warning is audited once per run and the run continues to completion.
func (s *RunWorkflowSuite) TestDayBudgetWarning80() {
	key := "day-budget-warn80-1"
	s.dayCheckOut = &workeract.BudgetDailyCheckOutput{SpentToday: 45, Warning80: true}
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key,
		Name:              "day budget warning",
		DayMaxCostUSD:     50,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.expectTerminalOutcome(key, runs.OutcomeSucceeded)

	warnings := s.budgetWarningEvents()
	s.Require().Len(warnings, 1, "the day 80% warning must fire once per run")
	s.Equal("day", warnings[0].Details["level"])
	s.Equal("usd", warnings[0].Details["unit"])
	s.Equal(float64(45), warnings[0].Details["current"])
}

// TestDayBudget_RecheckedBeforeEveryChild pins the owner cadence decision
// (2026-12-14): the day check fires before EVERY agent child and rework
// child, not only at run start or cycle boundaries.
func (s *RunWorkflowSuite) TestDayBudget_RecheckedBeforeEveryChild() {
	s.contractJSON = []byte(budgetTestContract)
	s.rejectGateOnce()
	s.dayCheckOut = &workeract.BudgetDailyCheckOutput{SpentToday: 10}
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    "day-budget-every-child-1",
		Name:              "day budget rechecked before every child",
		DayMaxCostUSD:     50,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	// idea, research, requirements, rework(requirements), design = 5 children.
	s.Len(s.childInputs, 5)
	s.Equal(5, s.dayCheckCalls, "the day check must fire before every child, including rework")
	s.True(s.hasReworkChildWithFeedback("needs rework"), "the rework child must have been started")
}

// TestReworkChildCountsTowardRunBudget pins the accumulator across rework
// children (issue #197, PR B): the rework child's cost is folded into the run
// total and aborts the run before the next state's child.
func (s *RunWorkflowSuite) TestReworkChildCountsTowardRunBudget() {
	key := "rework-run-budget-1"
	s.contractJSON = []byte(budgetTestContract)
	s.rejectGateOnce()
	s.childResults = []*TaskRunResult{
		{TotalCostUSD: 10, Steps: 1}, // idea
		{TotalCostUSD: 10, Steps: 1}, // research
		{TotalCostUSD: 10, Steps: 1}, // requirements
		{TotalCostUSD: 80, Steps: 5}, // rework child of requirements
	}
	_, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    key,
		Name:              "rework counts toward run budget",
		MaxCostUSD:        100,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "run: budget exceeded (cost 110.0000 >= 100.0000)")
	// idea, research, requirements, rework — the design child must not start.
	s.Len(s.childInputs, 4)
	s.True(s.hasReworkChildWithFeedback("needs rework"), "the rework child must have been started")
	s.expectFailedRun(err, key)

	exceeded := s.budgetExceededEvents()
	s.Require().Len(exceeded, 1)
	s.Equal("run", exceeded[0].Details["level"])
	s.Equal("usd", exceeded[0].Details["unit"])
	s.Equal(float64(110), exceeded[0].Details["current"],
		"the rework child's cost must be part of the run total")
}

// TestBudgetAbortInteraction_WithFeedbackDeadline pins the interaction between
// the two exits of the state loop (issue #197, PR B):
//   - a budget-abort configuration never produces 'succeeded' — the abort is
//     an error and maps to runs.outcome='failed' (ADR-027 §3);
//   - the feedback-deadline break path remains 'succeeded' even with run
//     budget limits configured, so the designed normal stop is unaffected.
func (s *RunWorkflowSuite) TestBudgetAbortInteraction_WithFeedbackDeadline() {
	// Phase A: budget abort → failed, never succeeded.
	keyA := "budget-abort-interaction-1"
	s.childResults = []*TaskRunResult{
		{TotalCostUSD: 60, Steps: 1},
		{TotalCostUSD: 50, Steps: 1},
	}
	_, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    keyA,
		Name:              "budget abort never succeeded",
		MaxCostUSD:        100,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
	})
	s.Require().Error(err)
	s.Require().Len(s.outcomeCalls, 1)
	s.Equal(string(runs.OutcomeFailed), s.outcomeCalls[0].Outcome)
	for _, c := range s.outcomeCalls {
		s.NotEqual(string(runs.OutcomeSucceeded), c.Outcome,
			"a budget-abort configuration must never produce 'succeeded'")
	}

	// Phase B: feedback deadline with budget limits configured (not
	// exceeded) → still succeeded; the break path is unaffected.
	s.resetEnv()
	s.contractJSON = []byte(`{
		"version":"1.0",
		"states":[{"id":"monitoring","worker":"scheduled"},{"id":"research","worker":"agent"}],
		"transitions":[
			{"id":"3.14","from":"monitoring","to":"research","initiator":"scheduled","gate":null,"condition":"feedback task","error":{"status":"stay_in_state","audit":true,"escalation":"none"}}
		]
	}`)
	s.createRunOut.Status = "monitoring"
	keyB := "budget-deadline-interaction-1"
	result, err := s.runWorkflow(RunInput{
		WorkspaceID:       outcomeWorkspace,
		IdempotencyKey:    keyB,
		Name:              "feedback deadline with budget",
		MaxCostUSD:        100,
		MaxSteps:          50,
		DefaultMaxCostUSD: 3,
		DefaultMaxSteps:   60,
		FeedbackTimeout:   1 * time.Millisecond,
	})
	s.NoError(err)
	s.Require().NotNil(result)
	s.Equal("monitoring", result.Status)
	s.expectTerminalOutcome(keyB, runs.OutcomeSucceeded)
}
