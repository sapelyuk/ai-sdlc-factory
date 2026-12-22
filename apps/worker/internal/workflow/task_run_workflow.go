// Package workflow registers the Temporal workflows for the Agent Runtime.
package workflow

import (
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/google/uuid"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/agent"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/audit"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/client"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/handoff"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// TaskRunInput is the input for TaskRunWorkflow.
type TaskRunInput struct {
	// TaskRunID uniquely identifies this task run instance.
	TaskRunID string `json:"task_run_id"`
	// WorkspaceID is the tenant that owns the run. It is mandatory: the audit
	// log is partitioned and RLS-filtered by workspace (issue #14), and every
	// event of the run must land in that workspace's chain.
	WorkspaceID uuid.UUID `json:"workspace_id"`
	// RunID is the SDLC run that owns this task run (LLM attribution).
	RunID string `json:"run_id,omitempty"`
	// TaskID is the task being executed (LLM attribution).
	TaskID string `json:"task_id,omitempty"`
	// AgentID is the agent executing the task (LLM attribution).
	AgentID string `json:"agent_id,omitempty"`
	// StageRunID is the stage_runs row this task belongs to. RunWorkflow
	// propagates it at both launch sites (agent states and rework children).
	// The task_runs row is created only when it resolves to a UUID: a missing
	// or non-UUID value skips the create instead of inventing a foreign key
	// (issue #212 Part 5).
	StageRunID string `json:"stage_run_id,omitempty"`
	// Profile is the LLM capability profile to use.
	Profile string `json:"profile"`
	// ProjectID is the semantic-layer project scope (optional).
	ProjectID string `json:"project_id,omitempty"`
	// TaskDescription is the natural-language description of the task.
	TaskDescription string `json:"task_description"`
	// Tools is the list of MCP tools available to the agent.
	Tools []client.ToolDef `json:"tools,omitempty"`
	// MaxCostUSD overrides the default cost budget (0 = use default).
	MaxCostUSD float64 `json:"max_cost_usd,omitempty"`
	// MaxSteps overrides the default steps budget (0 = use default).
	MaxSteps int `json:"max_steps,omitempty"`
	// DefaultMaxCostUSD is injected from the worker config.
	DefaultMaxCostUSD float64 `json:"default_max_cost_usd"`
	// DefaultMaxSteps is injected from the worker config.
	DefaultMaxSteps int `json:"default_max_steps"`
	// ChainStep is the 0-based position of this execution in the handoff
	// chain (issue #21). It is stamped into the produced package metadata.
	ChainStep int `json:"chain_step,omitempty"`
	// IncomingHandoff is the package handed over by the previous agent in a
	// chain (issue #21). When set, the receiver validates it first: an
	// incomplete package is returned to its sender without consuming budget
	// (SYSTEM_DESIGN.md §8.4).
	IncomingHandoff *handoff.HandoffPackage `json:"incoming_handoff,omitempty"`
	// IncomingFeedback carries the receiver diagnostics attached when the
	// package was returned to its author for rework.
	IncomingFeedback []string `json:"incoming_feedback,omitempty"`
	// ToolsPolicy describes the role's tool exposure policy: write_capable
	// roles receive incoming handoff through a sanitize phase before the act
	// phase can use their full tool set.
	ToolsPolicy string `json:"tools_policy,omitempty"`
}

// TaskRunResult is the outcome of one agent execution in a handoff chain.
type TaskRunResult struct {
	// Handoff is the package produced by this agent, stamped with the runtime
	// routing metadata. It is nil when the run failed or rejected its input.
	Handoff *handoff.HandoffPackage `json:"handoff,omitempty"`
	// Rejected is true when the incoming package was incomplete: the run
	// returned it to its sender instead of doing work.
	Rejected bool `json:"rejected,omitempty"`
	// Missing lists the incomplete fields reported by the receiver check.
	Missing []string `json:"missing,omitempty"`
	// Steps is the number of ReAct steps the agent executed.
	Steps int `json:"steps,omitempty"`
	// TotalCostUSD is the accumulated LLM cost of this run.
	TotalCostUSD float64 `json:"total_cost_usd,omitempty"`
}

// TaskRunWorkflow runs a full ReAct agent loop for one task.
// It loops over AgentStep activities until a valid handoff is produced
// or the budget is exhausted.
//
// It is also the writer of the task_runs lifecycle of this execution
// (issue #212 Part 5): the row is created at start and closed terminal on
// every non-canceled exit path of the run. See startTaskRun and finishTaskRun
// for the guard contract.
func TaskRunWorkflow(ctx workflow.Context, input TaskRunInput) (result *TaskRunResult, err error) {
	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    2 * time.Minute,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)

	// The audit event is required by the security contract, so a run without a
	// workspace cannot be attributed and must not start.
	if input.WorkspaceID == uuid.Nil {
		return nil, fmt.Errorf("workflow: workspace_id is required")
	}

	// Resolve effective limits.
	maxCost := input.DefaultMaxCostUSD
	if input.MaxCostUSD > 0 {
		maxCost = input.MaxCostUSD
	}
	maxSteps := input.DefaultMaxSteps
	if input.MaxSteps > 0 {
		maxSteps = input.MaxSteps
	}
	// Reject non-positive resolved limits at workflow start (issue #197).
	// Without this guard a zero step limit skips the ReAct loop entirely and
	// fails with the misleading "max steps 0 reached" error. InvalidInput is
	// non-retryable and maps to outcome='failed' through the #190 invariant.
	if maxSteps <= 0 || maxCost <= 0 {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("workflow: resolved budget limits must be positive (max_steps=%d, max_cost_usd=%.4f)",
				maxSteps, maxCost),
			"InvalidInput", nil)
	}

	actor := audit.ActorForRun(input.AgentID)

	// ── task_runs lifecycle (issue #212 Part 5) ───────────────────────
	// The row is created here, before any agent work starts, and closed on
	// every exit path of the run. A run whose identifiers cannot be resolved
	// writes nothing and continues (see startTaskRun).
	taskRunRowID, err := startTaskRun(ctx, input)
	if err != nil {
		return nil, err
	}
	// The terminal write is deferred so no exit path can leave the row
	// running: 'completed' only when the workflow returns a result, 'failed'
	// when it returns an error (task-level budget abort, step failure, ...) or
	// unwinds without one: a panic leaves err == nil and result == nil, which
	// must never close the row completed. A kill cancels the workflow context:
	// the row is left untouched there; the run-level terminal cleanup in
	// RunWorkflow closes it on the kill (#212 Part 6, ADR-027 §8).
	defer func() {
		if isWorkflowCanceled(ctx) {
			return
		}
		to := runs.TaskStatusCompleted
		if err != nil || result == nil {
			to = runs.TaskStatusFailed
		}
		ferr := finishTaskRun(ctx, input.WorkspaceID, taskRunRowID, to)
		if ferr == nil {
			return
		}
		if err != nil {
			// The run already failed: keep the original error visible instead
			// of masking it with the status write failure.
			workflow.GetLogger(ctx).Error("task run status write failed",
				"task_run_id", taskRunRowID,
				"status", string(to),
				"error", ferr)
			return
		}
		err = fmt.Errorf("task run: running -> %s: %w", to, ferr)
	}()

	// Audit events are small writes; they get their own budget and must never
	// stall the run, so a failure is logged and the loop continues.
	auditCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    1 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    10 * time.Second,
			MaximumAttempts:    3,
		},
	})

	runStartedKey, err := auditIdempotencyKey(ctx)
	if err != nil {
		return nil, err
	}
	recordAudit(auditCtx, audit.Event{
		WorkspaceID:    input.WorkspaceID,
		ActorID:        actor,
		Action:         sdkaudit.ActionRunStarted,
		IdempotencyKey: runStartedKey,
		ResourceID:     input.TaskRunID,
		Details: map[string]any{
			"task_run_id": input.TaskRunID,
			"run_id":      input.RunID,
			"task_id":     input.TaskID,
			"agent_id":    input.AgentID,
			"profile":     input.Profile,
		},
	})

	// A chain run that receives a package marks the start of the receiving
	// work explicitly, so the chain is traceable end to end (issue #21).
	if input.IncomingHandoff != nil {
		taskStartedKey, err := auditIdempotencyKey(ctx)
		if err != nil {
			return nil, err
		}
		recordAudit(auditCtx, audit.Event{
			WorkspaceID:    input.WorkspaceID,
			ActorID:        actor,
			Action:         sdkaudit.ActionTaskStarted,
			IdempotencyKey: taskStartedKey,
			ResourceID:     input.TaskRunID,
			Details: map[string]any{
				"task_run_id": input.TaskRunID,
				"agent_id":    input.AgentID,
				"chain_step":  input.ChainStep,
				"source":      input.IncomingHandoff.Metadata.GetSourceAgentID(),
			},
		})
	}

	var effectiveHandoff *handoff.HandoffPackage
	var effectiveTrusted bool
	if input.IncomingHandoff != nil && input.ToolsPolicy == "write_capable" {
		var idKey string
		if err := workflow.SideEffect(ctx, func(workflow.Context) any {
			return uuid.NewString()
		}).Get(&idKey); err != nil {
			return nil, fmt.Errorf("workflow: sanitize side effect: %w", err)
		}
		sanitizeInput := agent.StepInput{
			TaskRunID:              input.TaskRunID,
			RunID:                  input.RunID,
			TaskID:                 input.TaskID,
			AgentID:                input.AgentID,
			StepIndex:              0,
			IdempotencyKey:         idKey,
			Profile:                input.Profile,
			ProjectID:              input.ProjectID,
			TaskDesc:               input.TaskDescription,
			Tools:                  agent.FilterReadOnlyTools(input.Tools),
			BudgetSnapshot:         agent.BudgetSnapshot{},
			MaxCostUSD:             maxCost,
			MaxSteps:               maxSteps,
			IncomingHandoff:        input.IncomingHandoff,
			IncomingFeedback:       input.IncomingFeedback,
			SanitizeMode:           true,
			IncomingHandoffTrusted: false,
			ToolsPolicy:            input.ToolsPolicy,
		}
		var sanitizeResult agent.StepResult
		if err := workflow.ExecuteActivity(ctx, AgentStepActivityName, sanitizeInput).Get(ctx, &sanitizeResult); err != nil {
			return nil, fmt.Errorf("workflow: sanitize handoff: %w", err)
		}
		if sanitizeResult.SanitizedHandoff == nil {
			return nil, fmt.Errorf("workflow: sanitize failed: injection suspected")
		}
		effectiveHandoff = sanitizeResult.SanitizedHandoff
		effectiveTrusted = true
		sanitizedKey, err := auditIdempotencyKey(ctx)
		if err != nil {
			return nil, err
		}
		recordAudit(auditCtx, audit.Event{
			WorkspaceID:    input.WorkspaceID,
			ActorID:        actor,
			Action:         sdkaudit.ActionHandoffSanitized,
			IdempotencyKey: sanitizedKey,
			ResourceID:     input.TaskRunID,
			Details: map[string]any{
				"task_run_id": input.TaskRunID,
				"agent_id":    input.AgentID,
				"source":      input.IncomingHandoff.Metadata.GetSourceAgentID(),
			},
		})
	} else {
		effectiveHandoff = input.IncomingHandoff
		effectiveTrusted = false
	}

	// Idempotency keys are generated per step via SideEffect. Temporal records
	// the result in the workflow history, so an activity retry reuses the same
	// key while every step gets a distinct one.
	var messages []client.ChatMessage
	var recentCalls agent.RecentCallHashes
	budgetSnap := agent.BudgetSnapshot{}

	for stepIndex := 0; stepIndex < maxSteps; stepIndex++ {
		var idempotencyKey string
		if err := workflow.SideEffect(ctx, func(ctx workflow.Context) any {
			return uuid.NewString()
		}).Get(&idempotencyKey); err != nil {
			return nil, fmt.Errorf("workflow: side effect: %w", err)
		}

		activityInput := agent.StepInput{
			TaskRunID:              input.TaskRunID,
			RunID:                  input.RunID,
			TaskID:                 input.TaskID,
			AgentID:                input.AgentID,
			StepIndex:              stepIndex,
			IdempotencyKey:         idempotencyKey,
			Messages:               messages,
			Profile:                input.Profile,
			ProjectID:              input.ProjectID,
			TaskDesc:               input.TaskDescription,
			Tools:                  input.Tools,
			BudgetSnapshot:         budgetSnap,
			MaxCostUSD:             maxCost,
			MaxSteps:               maxSteps,
			RecentCalls:            recentCalls,
			IncomingHandoff:        effectiveHandoff,
			IncomingFeedback:       input.IncomingFeedback,
			IncomingHandoffTrusted: effectiveTrusted,
			ToolsPolicy:            input.ToolsPolicy,
		}

		var result agent.StepResult
		if err := workflow.ExecuteActivity(ctx, AgentStepActivityName, activityInput).Get(ctx, &result); err != nil {
			return nil, fmt.Errorf("workflow: agent step %d: %w", stepIndex, err)
		}

		messages = result.Messages
		recentCalls = result.RecentCalls
		budgetSnap.Steps++
		budgetSnap.TotalCost += result.Usage.TotalCostUSD

		// Budget warning at 80% (NFR-9, issue #23): record it once per
		// threshold and carry the fired flag in the snapshot so the guard
		// rebuilt by the next activity does not warn again.
		if result.BudgetWarning != nil {
			switch result.BudgetWarning.Threshold {
			case "cost_80":
				budgetSnap.WarnedCost = true
			case "steps_80":
				budgetSnap.WarnedSteps = true
			}
			warningKey, err := auditIdempotencyKey(ctx)
			if err != nil {
				return nil, err
			}
			recordAudit(auditCtx, audit.Event{
				WorkspaceID:    input.WorkspaceID,
				ActorID:        actor,
				Action:         sdkaudit.ActionBudgetWarning,
				IdempotencyKey: warningKey,
				ResourceID:     input.TaskRunID,
				Details: map[string]any{
					"task_run_id":   input.TaskRunID,
					"agent_id":      input.AgentID,
					"level":         "task",
					"threshold_pct": 80,
					"current":       result.BudgetWarning.Current,
					"max":           result.BudgetWarning.Max,
					"unit":          result.BudgetWarning.Unit,
				},
			})
		}

		// Hard stop on budget exceeded.
		if result.BudgetExceeded {
			exceededKey, err := auditIdempotencyKey(ctx)
			if err != nil {
				return nil, err
			}
			recordAudit(auditCtx, audit.Event{
				WorkspaceID:    input.WorkspaceID,
				ActorID:        actor,
				Action:         sdkaudit.ActionBudgetExceeded,
				IdempotencyKey: exceededKey,
				ResourceID:     input.TaskRunID,
				Details: map[string]any{
					"task_run_id": input.TaskRunID,
					"agent_id":    input.AgentID,
					"level":       "task",
					"step_index":  stepIndex,
					"reason":      result.BudgetExceededReason,
				},
			})
			return nil, fmt.Errorf("workflow: budget exceeded at step %d: %s", stepIndex, result.BudgetExceededReason)
		}

		// The receiver found the incoming package incomplete: return it to
		// its sender with the diagnostics, without doing any work and
		// without a task_completed event (SYSTEM_DESIGN.md §8.4).
		if len(result.RejectedMissing) > 0 {
			rejectedKey, err := auditIdempotencyKey(ctx)
			if err != nil {
				return nil, err
			}
			recordAudit(auditCtx, audit.Event{
				WorkspaceID:    input.WorkspaceID,
				ActorID:        actor,
				Action:         sdkaudit.ActionHandoffRejected,
				IdempotencyKey: rejectedKey,
				ResourceID:     input.TaskRunID,
				Details: map[string]any{
					"task_run_id": input.TaskRunID,
					"agent_id":    input.AgentID,
					"chain_step":  input.ChainStep,
					"sender":      input.IncomingHandoff.Metadata.GetSourceAgentID(),
					"missing":     result.RejectedMissing,
				},
			})
			return &TaskRunResult{
				Rejected: true,
				Missing:  result.RejectedMissing,
			}, nil
		}

		// Handoff ready.
		if result.Handoff != nil {
			// Stamp the runtime routing header: the source agent identity
			// comes from the trusted workflow input, the next-agent hint the
			// agent proposed is preserved (issue #21).
			handoff.Stamp(result.Handoff, input.AgentID, input.ChainStep)
			handoffKey, err := auditIdempotencyKey(ctx)
			if err != nil {
				return nil, err
			}
			recordAudit(auditCtx, audit.Event{
				WorkspaceID:    input.WorkspaceID,
				ActorID:        actor,
				Action:         sdkaudit.ActionHandoffCreated,
				IdempotencyKey: handoffKey,
				ResourceID:     input.TaskRunID,
				Details:        handoffDetails(input, result.Handoff),
			})
			completedKey, err := auditIdempotencyKey(ctx)
			if err != nil {
				return nil, err
			}
			recordAudit(auditCtx, audit.Event{
				WorkspaceID:    input.WorkspaceID,
				ActorID:        actor,
				Action:         sdkaudit.ActionTaskCompleted,
				IdempotencyKey: completedKey,
				ResourceID:     input.TaskRunID,
				Details: map[string]any{
					"task_run_id":    input.TaskRunID,
					"run_id":         input.RunID,
					"task_id":        input.TaskID,
					"agent_id":       input.AgentID,
					"profile":        input.Profile,
					"steps":          budgetSnap.Steps,
					"total_cost_usd": budgetSnap.TotalCost,
				},
			})
			return &TaskRunResult{
				Handoff:      result.Handoff,
				Steps:        budgetSnap.Steps,
				TotalCostUSD: budgetSnap.TotalCost,
			}, nil
		}
	}

	return nil, fmt.Errorf("workflow: max steps %d reached without handoff", maxSteps)
}

// ── Task run status lifecycle (issue #212 Part 5) ──────────────────

// startTaskRun creates the task_runs row of this execution and moves it from
// pending to running, so the row exists before the first agent step and is
// never running without a row.
//
// The row is created only when all three identifiers resolve to UUIDs:
// TaskRunID (the deterministic value RunWorkflow computed), StageRunID
// (propagated from the parent stage) and AgentID. Anything else — an empty
// value, a non-UUID label such as "agent-dev", or a Nil UUID — skips the
// create: the workflow logs it at info and continues, because a fabricated
// foreign key is worse than a missing row.
//
// Once the identifiers resolve, a store rejection is propagated: an unknown
// agent or a missing stage run is a real invariant violation and fails the
// workflow, the same philosophy as the stage guard contract (#212 Part 2).
func startTaskRun(ctx workflow.Context, input TaskRunInput) (uuid.UUID, error) {
	taskRunID, taskErr := uuid.Parse(input.TaskRunID)
	stageRunID, stageErr := uuid.Parse(input.StageRunID)
	agentID, agentErr := uuid.Parse(input.AgentID)
	if taskErr != nil || stageErr != nil || agentErr != nil ||
		taskRunID == uuid.Nil || stageRunID == uuid.Nil || agentID == uuid.Nil {
		workflow.GetLogger(ctx).Info("task run row not created",
			"task_run_id", input.TaskRunID,
			"stage_run_id", input.StageRunID,
			"agent_id", input.AgentID,
			"reason", "task_run_id, stage_run_id and agent_id must be UUIDs")
		return uuid.Nil, nil
	}

	var out activity.CreateTaskRunOutput
	if err := workflow.ExecuteActivity(ctx, CreateTaskRunActivityName,
		activity.CreateTaskRunInput{
			WorkspaceID: input.WorkspaceID,
			TaskRunID:   taskRunID,
			StageRunID:  stageRunID,
			AgentID:     agentID,
			Name:        taskRunName(input),
		}).Get(ctx, &out); err != nil {
		return uuid.Nil, fmt.Errorf("task run: create: %w", err)
	}

	if err := updateTaskRunStatus(ctx, input.WorkspaceID, taskRunID,
		runs.TaskStatusPending, runs.TaskStatusRunning); err != nil {
		return uuid.Nil, fmt.Errorf("task run: pending -> running: %w", err)
	}
	return taskRunID, nil
}

// finishTaskRun closes the task_runs row of this execution with the terminal
// status. It is a no-op when the row was not created (startTaskRun skipped
// it), so an unattributed run never writes a status.
func finishTaskRun(ctx workflow.Context, workspaceID, taskRunID uuid.UUID, to runs.TaskStatus) error {
	if taskRunID == uuid.Nil {
		return nil
	}
	return updateTaskRunStatus(ctx, workspaceID, taskRunID, runs.TaskStatusRunning, to)
}

// updateTaskRunStatus invokes UpdateTaskRunStatusActivity for one guarded task
// transition. The call is a workflow activity with deterministic inputs, so its
// result is recorded in the history and replay reproduces the same call.
//
// The contract mirrors the stage guard of #212 Part 2 exactly:
//   - Applied == false happens ONLY when the stored status already equals the
//     requested To (idempotent replay). It is logged at info and never fails
//     the workflow: the store guard is the authority for this case.
//   - Any other mismatch (current != To) is a StatusConflict error from the
//     store (non-retryable, mapped by the activity). It is an invariant
//     violation and the error is propagated so the workflow fails.
//   - A missing row is ErrNotFound (non-retryable). It is impossible in the
//     flow because startTaskRun precedes every write; the error is propagated.
func updateTaskRunStatus(
	ctx workflow.Context,
	workspaceID, taskRunID uuid.UUID,
	from, to runs.TaskStatus,
) error {
	var out activity.UpdateTaskRunStatusOutput
	if err := workflow.ExecuteActivity(ctx, UpdateTaskRunStatusActivityName,
		activity.UpdateTaskRunStatusInput{
			WorkspaceID: workspaceID,
			TaskRunID:   taskRunID,
			From:        string(from),
			To:          string(to),
		}).Get(ctx, &out); err != nil {
		return err
	}
	if !out.Applied {
		workflow.GetLogger(ctx).Info("task run status not applied",
			"task_run_id", taskRunID,
			"requested_from", string(from),
			"requested_to", string(to),
			"stored", out.Status)
	}
	return nil
}

// taskRunName derives the task_runs.name label of the row. The task description
// is the human-readable label; when it is absent the task id is used, and a run
// with neither gets a stable fallback so the create never fails on a blank
// name. The value is truncated to the 256 characters the column accepts.
func taskRunName(input TaskRunInput) string {
	name := strings.TrimSpace(input.TaskDescription)
	if name == "" {
		name = strings.TrimSpace(input.TaskID)
	}
	if name == "" {
		name = "task run"
	}
	if runes := []rune(name); len(runes) > taskRunNameMaxLen {
		name = string(runes[:taskRunNameMaxLen])
	}
	return name
}

// taskRunNameMaxLen is the task_runs.name length limit of migration 0002.
const taskRunNameMaxLen = 256

// AgentStepActivityName is the registered name of the AgentStep activity.
const AgentStepActivityName = "AgentStep"

// AuditRecordActivityName is the registered name of the audit activity.
const AuditRecordActivityName = "AuditRecord"

// ── Gate activities (issue #20) ──────────────────────────────────────────

// GateCheckActivityName is the registered name of the gate-check activity.
const GateCheckActivityName = "GateCheck"

// ApprovalCreateActivityName is the registered name of the approval-create
// activity.
const ApprovalCreateActivityName = "ApprovalCreate"

// ApprovalPollActivityName is the registered name of the approval-poll
// activity.
const ApprovalPollActivityName = "ApprovalPoll"

// ApprovalExpireActivityName is the registered name of the approval-expire
// activity.
const ApprovalExpireActivityName = "ApprovalExpire"

// ApprovalDecideActivityName is the registered name of the approval-decide
// activity.
const ApprovalDecideActivityName = "ApprovalDecide"

// BudgetDailyCheckActivityName is the registered name of the day-level budget
// check activity (issue #23).
const BudgetDailyCheckActivityName = "BudgetDailyCheck"

func auditIdempotencyKey(ctx workflow.Context) (string, error) {
	var key string
	if err := workflow.SideEffect(ctx, func(workflow.Context) any {
		return uuid.NewString()
	}).Get(&key); err != nil {
		return "", fmt.Errorf("workflow: create audit idempotency key: %w", err)
	}
	return key, nil
}

// recordAudit appends one event through the audit activity.
//
// A failed append is logged and swallowed: an audit outage must not abort an
// agent run that is already consuming budget. The run stays attributable
// because the remaining events of the same chain are still written.
func recordAudit(ctx workflow.Context, ev audit.Event) {
	if err := workflow.ExecuteActivity(ctx, AuditRecordActivityName, ev).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Warn(
			"audit event was not recorded",
			"action", ev.Action,
			"resource_id", ev.ResourceID,
			"error", err,
		)
	}
}

// handoffDetails renders the handoff summary for the audit log. Only the goal
// and the item counts are stored: the full package is already persisted by the
// caller of the workflow, and the audit chain must stay compact.
func handoffDetails(input TaskRunInput, pkg *handoff.HandoffPackage) map[string]any {
	return map[string]any{
		"task_run_id":         input.TaskRunID,
		"run_id":              input.RunID,
		"task_id":             input.TaskID,
		"agent_id":            input.AgentID,
		"goal":                pkg.Goal,
		"context_refs":        len(pkg.ContextRefs),
		"acceptance_criteria": len(pkg.AcceptanceCriteria),
		"constraints":         len(pkg.Constraints),
		"decisions_made":      len(pkg.DecisionsMade),
		"open_questions":      len(pkg.OpenQuestions),
	}
}
