package workflow

import (
	"fmt"

	"go.temporal.io/sdk/workflow"

	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/statemachine"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// runBudget is the run-level budget accumulator of RunWorkflow (issue #197,
// PR B). It folds the cost and steps of every completed child (agent states
// and rework children) into run totals and enforces the run/day limits before
// the next child starts.
//
// It is pure workflow state: nothing is persisted and a replay rebuilds the
// totals from the child results in the history, so it is replay-safe by
// construction.
type runBudget struct {
	cost  float64
	steps int
	// 80% warning dedup: each threshold fires once per run (#138).
	costWarned  bool
	stepsWarned bool
	dayWarned   bool
}

// add folds one completed child result into the accumulator.
func (b *runBudget) add(result *TaskRunResult) {
	if result == nil {
		return
	}
	b.cost += result.TotalCostUSD
	b.steps += result.Steps
}

// checkBeforeChild enforces the run-level hard stop and the day-level budget
// before a child (agent state or rework) is started (issue #197, PR B).
//
// A breach returns an error: the state loop fails the run and the #190
// outcome writer maps it to runs.outcome='failed' (ADR-027 §3). It never
// takes the feedback-deadline break path, which is a designed normal stop.
//
// The audit reuses the chain helpers. The chain_step field keeps its name
// for audit schema stability. In RunWorkflow-sourced budget events it carries
// the 1-based state ordinal (contract.Order, statemachine.go:281-289): for
// budget_exceeded, the ordinal of the BLOCKED state; for warnings, the state
// whose child just completed. Note the base difference from ChainWorkflow's
// 0-based completed-step index (informational; no rename, owner decision
// 2026-12-15).
func (b *runBudget) checkBeforeChild(
	ctx workflow.Context,
	input RunInput,
	contract *statemachine.Contract,
	state string,
) error {
	chainStep := contract.Order(state)
	actor := sdkaudit.SystemActor("run_workflow")

	// Run-level hard stop: the run is out of budget.
	if input.MaxCostUSD > 0 && b.cost >= input.MaxCostUSD {
		recordBudgetExceededAudit(ctx, input.WorkspaceID, actor, budgetExceededAuditInput{
			Level:     "run",
			Current:   b.cost,
			Max:       input.MaxCostUSD,
			Unit:      "usd",
			ChainStep: chainStep,
		})
		return fmt.Errorf("run: budget exceeded (cost %.4f >= %.4f) before state %s",
			b.cost, input.MaxCostUSD, state)
	}
	if input.MaxSteps > 0 && b.steps >= input.MaxSteps {
		recordBudgetExceededAudit(ctx, input.WorkspaceID, actor, budgetExceededAuditInput{
			Level:     "run",
			Current:   float64(b.steps),
			Max:       float64(input.MaxSteps),
			Unit:      "steps",
			ChainStep: chainStep,
		})
		return fmt.Errorf("run: budget exceeded (steps %d >= %d) before state %s",
			b.steps, input.MaxSteps, state)
	}

	// Day-level check before EVERY agent child and rework child (owner
	// cadence decision 2026-12-14): the workspace day spend moves
	// independently of this run, so it is re-read before each child. 0
	// disables the day axis (same semantics as ChainWorkflow).
	if input.DayMaxCostUSD > 0 {
		var dayCheck activity.BudgetDailyCheckOutput
		if err := workflow.ExecuteActivity(ctx, BudgetDailyCheckActivityName,
			activity.BudgetDailyCheckInput{
				WorkspaceID: input.WorkspaceID,
				MaxDailyUSD: input.DayMaxCostUSD,
			}).Get(ctx, &dayCheck); err != nil {
			return fmt.Errorf("run: day budget check: %w", err)
		}
		if dayCheck.Exceeded {
			recordBudgetExceededAudit(ctx, input.WorkspaceID, actor, budgetExceededAuditInput{
				Level:     "day",
				Current:   dayCheck.SpentToday,
				Max:       input.DayMaxCostUSD,
				Unit:      "usd",
				ChainStep: chainStep,
			})
			return fmt.Errorf("run: budget_exceeded_daily: spent %.4f >= day limit %.4f",
				dayCheck.SpentToday, input.DayMaxCostUSD)
		}
		if dayCheck.Warning80 && !b.dayWarned {
			b.dayWarned = true
			recordRunBudgetWarningAudit(ctx, input.WorkspaceID, actor, budgetWarningAuditInput{
				Level:     "day",
				Current:   dayCheck.SpentToday,
				Max:       input.DayMaxCostUSD,
				Unit:      "usd",
				ChainStep: chainStep,
			})
		}
	}
	return nil
}

// warn80 emits the run-level 80% warnings once per run per threshold
// (dedup flags, mirroring #138). Called right after every accumulation. The
// warning is skipped once ANY configured hard limit is reached, matching the
// chain ordering where the hard stop returns before the warning across both
// axes.
func (b *runBudget) warn80(
	ctx workflow.Context,
	input RunInput,
	contract *statemachine.Contract,
	state string,
) {
	// Match the ChainWorkflow ordering across both axes: the hard stop comes
	// first, so no 80% warning is emitted once any configured hard limit is
	// already reached (e.g. steps breached while cost sits in the 80-100%
	// band).
	if (input.MaxCostUSD > 0 && b.cost >= input.MaxCostUSD) ||
		(input.MaxSteps > 0 && b.steps >= input.MaxSteps) {
		return
	}

	chainStep := contract.Order(state)
	actor := sdkaudit.SystemActor("run_workflow")
	if input.MaxCostUSD > 0 && !b.costWarned &&
		b.cost >= 0.8*input.MaxCostUSD && b.cost < input.MaxCostUSD {
		b.costWarned = true
		recordRunBudgetWarningAudit(ctx, input.WorkspaceID, actor, budgetWarningAuditInput{
			Level:     "run",
			Current:   b.cost,
			Max:       input.MaxCostUSD,
			Unit:      "usd",
			ChainStep: chainStep,
		})
	}
	if input.MaxSteps > 0 && !b.stepsWarned &&
		float64(b.steps) >= 0.8*float64(input.MaxSteps) && b.steps < input.MaxSteps {
		b.stepsWarned = true
		recordRunBudgetWarningAudit(ctx, input.WorkspaceID, actor, budgetWarningAuditInput{
			Level:     "run",
			Current:   float64(b.steps),
			Max:       float64(input.MaxSteps),
			Unit:      "steps",
			ChainStep: chainStep,
		})
	}
}
