// RunWorkflow drives the SDLC state machine for one run (issue #169, Stage 3;
// ADR-027 point 1). It is the single writer of runs.status: every transition
// goes through the contract guard, gate evaluation, and UpdateRunStatus
// activity. No other component may execute UPDATE runs SET status = ....
//
// The workflow loads the authoritative transition table via an activity (the
// filesystem is not reachable from deterministic workflow code), parses it with
// the pure statemachine.Parse, and loops through states until a terminal state
// or the feedback budget is exhausted.
package workflow

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/audit"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/gates"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/statemachine"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// TransitionRequestSignalName is the signal that delivers a transition command
// to a RunWorkflow waiting for external evidence or a scheduled trigger
// (issue #169, Stage 3).
const TransitionRequestSignalName = "transition_request"

// TransitionCommand is the payload of TransitionRequestSignalName. External
// systems (CI, deploy monitors) send this signal to unblock a gated transition.
type TransitionCommand struct {
	// To is the target SDLC status the command requests.
	To string `json:"to"`
	// Actor is who sent the command (for the audit record).
	Actor string `json:"actor,omitempty"`
	// Reason explains the transition (rejection notes, evidence summary).
	Reason string `json:"reason,omitempty"`
	// Facts are the evidence the gate is evaluated against. Only used for
	// external_evidence transitions.
	Facts gates.Facts `json:"facts,omitempty"`
}

// RunInput is the input of RunWorkflow.
type RunInput struct {
	// WorkspaceID is the tenant that owns the run. Mandatory.
	WorkspaceID uuid.UUID `json:"workspace_id"`
	// RunID optionally pins the run UUID. When Nil the workflow derives it
	// with runs.RunID(WorkspaceID, IdempotencyKey) — the same function the
	// store uses — so every guarded UPDATE targets the persisted row. A
	// pinned value that disagrees with the store derivation fails the workflow
	// (see RunWorkflow step 2).
	RunID uuid.UUID `json:"run_id,omitempty"`
	// IdempotencyKey is the external command identifier for CreateRun.
	IdempotencyKey string `json:"idempotency_key"`
	// Name is a human-readable label for the run.
	Name string `json:"name"`
	// Goal is the task description passed to agent child workflows.
	Goal string `json:"goal,omitempty"`
	// ProjectID is the semantic-layer project scope (optional).
	ProjectID string `json:"project_id,omitempty"`
	// RequestedBy is the human owner for approval gates.
	RequestedBy uuid.UUID `json:"requested_by,omitempty"`
	// AgentID is the agent that executes task runs (optional).
	AgentID string `json:"agent_id,omitempty"`
	// Profile is the LLM profile for agent child workflows.
	Profile string `json:"profile,omitempty"`
	// SpecsSnapshot pins the resolved contract/spec versions at run start
	// (ADR-027 point 6). Written once; retries preserve the original.
	SpecsSnapshot []byte `json:"specs_snapshot,omitempty"`
	// ContractPath overrides the default SDLC transition table path.
	ContractPath string `json:"contract_path,omitempty"`
	// MaxFeedbackCycles bounds the Monitoring → Research loop. 0 uses default.
	MaxFeedbackCycles int `json:"max_feedback_cycles,omitempty"`
	// FeedbackTimeout bounds how long the workflow waits for a scheduled
	// feedback trigger. 0 uses default.
	FeedbackTimeout time.Duration `json:"feedback_timeout,omitempty"`
	// Budget limits projected from the team budget (issue #197). MaxCostUSD,
	// MaxSteps and DayMaxCostUSD are the run/day limits enforced by
	// RunWorkflow across all children of the run (issue #197); 0 disables the
	// respective axis. DefaultMaxCostUSD and DefaultMaxSteps are the
	// task-level pair forwarded to every agent child.
	MaxCostUSD        float64 `json:"max_cost_usd,omitempty"`
	MaxSteps          int     `json:"max_steps,omitempty"`
	DayMaxCostUSD     float64 `json:"day_max_cost_usd,omitempty"`
	DefaultMaxCostUSD float64 `json:"default_max_cost_usd"`
	DefaultMaxSteps   int     `json:"default_max_steps"`
}

// RunResult is the output of RunWorkflow.
type RunResult struct {
	RunID  string `json:"run_id"`
	Status string `json:"status"`
	// Transitions is the final value of the audit sequence counter: it counts
	// all transition attempts (applied and rejected), one-based.
	Transitions int64 `json:"transitions"`
}

const (
	defaultFeedbackTimeout = 24 * time.Hour
	defaultMaxFeedback     = 1
	maxConflictRetries     = 3 // bounded re-read/reeval on StatusConflict (ADR-027 point 2)
)

// runActivityOptions is the default activity options for RunWorkflow.
var runActivityOptions = workflow.ActivityOptions{
	StartToCloseTimeout: 30 * time.Second,
	RetryPolicy: &temporal.RetryPolicy{
		InitialInterval:    time.Second,
		BackoffCoefficient: 2.0,
		MaximumInterval:    30 * time.Second,
		MaximumAttempts:    3,
	},
}

// outcomeActivityOptions is the activity policy of the terminal-outcome writer.
// Retries are uncapped (MaximumAttempts 0) with a bounded backoff: RunWorkflow
// must not close while the terminal outcome has not been applied, so a
// transient database error is retried until it succeeds (ADR-027 §3). A
// validation error is non-retryable (InvalidInput) and never reaches this loop.
// The bounded MaximumInterval keeps the retry cadence sane under a long outage.
var outcomeActivityOptions = workflow.ActivityOptions{
	StartToCloseTimeout: 30 * time.Second,
	RetryPolicy: &temporal.RetryPolicy{
		InitialInterval:    time.Second,
		BackoffCoefficient: 2.0,
		MaximumInterval:    time.Minute,
		MaximumAttempts:    0,
	},
}

// RunWorkflow is the single writer of runs.status (ADR-027 point 1). It loads
// the authoritative SDLC transition table, creates or resumes a run, and loops
// through states until a terminal state or the feedback budget is exhausted.
//
// The whole body runs in a child coroutine while the main coroutine selects on
// cancellation. Temporal's Receive/Select/Future primitives do not watch
// ctx.Done(), so a kill (CancelWorkflow) would otherwise stay pending until the
// workflow happens to return to a cancellation-aware call. Selecting on
// ctx.Done() here makes the kill take effect even while the run is blocked on a
// signal, a gate selector, or an activity. On cancellation the outcome is
// recorded through a disconnected context (ADR-028 §5).
//
// The terminal outcome of the run is written here as well (ADR-027 point 3):
// 'succeeded' when the body completes, 'failed' when it returns an error or
// panics (the body coroutine records 'failed' via a deferred recover before
// re-panicking), 'cancelled' when the run is killed. The write never touches
// runs.status.
func RunWorkflow(ctx workflow.Context, input RunInput) (*RunResult, error) {
	ctx = workflow.WithActivityOptions(ctx, runActivityOptions)

	// The run UUID is derived deterministically up front so the cancellation
	// handler can target the persisted row even when the kill arrives during
	// setup (before CreateRun returns). It is the same formula the store uses
	// (runs.RunID, issue #163 R0).
	runID := input.RunID
	if runID == uuid.Nil {
		runID = runs.RunID(input.WorkspaceID, input.IdempotencyKey)
	}

	bodyDone := workflow.NewBufferedChannel(ctx, 1)
	workflow.Go(ctx, func(gctx workflow.Context) {
		// Panic guard (issue #198): a panic anywhere in the body would
		// otherwise propagate to Temporal with runs.outcome still 'running'.
		// Record 'failed' through the same recordOutcome writer before the
		// re-panic. recordOutcome uses a disconnected context and awaits the
		// activity, so the write survives the unwinding and lands while the
		// execution is still open in the history; replay matches the same
		// activity call deterministically (no time/rand/uuid.New*). The panic
		// value is re-panicked unchanged, preserving Temporal panic semantics.
		defer func() {
			if r := recover(); r != nil {
				recordOutcome(gctx, input.WorkspaceID, runID, runs.OutcomeFailed)
				cleanupRun(gctx, input.WorkspaceID, runID, runs.StageStatusFailed, runs.TaskStatusFailed)
				panic(r)
			}
		}()
		result, err := runWorkflowBody(gctx, input, runID)
		bodyDone.Send(gctx, runLoopResult{result: result, err: err})
	})

	var body runLoopResult
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(bodyDone, func(c workflow.ReceiveChannel, _ bool) {
		c.Receive(ctx, &body)
	})
	sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
	sel.Select(ctx)

	if isWorkflowCanceled(ctx) {
		// The run was killed: write runs.outcome='cancelled' (never runs.status)
		// and let the workflow complete as canceled. A missing or already-closed
		// run is a silent no-op inside the activity (ADR-028 §5).
		recordOutcome(ctx, input.WorkspaceID, runID, runs.OutcomeCancelled)
		cleanupRun(ctx, input.WorkspaceID, runID, runs.StageStatusCancelled, runs.TaskStatusCancelled)
		return nil, workflow.ErrCanceled
	}

	// Terminal outcome (ADR-027 point 3). The write is awaited before
	// RunWorkflow returns, so the outcome is persisted while the execution is
	// still open in the Temporal history: the kill endpoint pre-check
	// (outcome != 'running' → 409, ADR-028 §5) cannot observe a stale
	// 'running' after the run has ended. Retries are uncapped with bounded
	// backoff, so RunWorkflow does not close while the outcome is unapplied.
	outcome := runs.OutcomeSucceeded
	stageStatus, taskStatus := runs.StageStatusApproved, runs.TaskStatusCompleted
	if body.err != nil {
		outcome = runs.OutcomeFailed
		stageStatus, taskStatus = runs.StageStatusFailed, runs.TaskStatusFailed
	}
	recordOutcome(ctx, input.WorkspaceID, runID, outcome)
	cleanupRun(ctx, input.WorkspaceID, runID, stageStatus, taskStatus)
	return body.result, body.err
}

// runWorkflowBody loads the contract, creates or resumes the run, and drives the
// state machine. It is the body wrapped by the cancellation handler in
// RunWorkflow.
func runWorkflowBody(ctx workflow.Context, input RunInput, runID uuid.UUID) (*RunResult, error) {
	// ── 1. Load the SDLC transition table ──────────────────────────
	contract, err := loadContract(ctx, input.ContractPath)
	if err != nil {
		return nil, err
	}

	// ── 2. Create or resume the run ────────────────────────────────
	var createOut activity.CreateRunOutput
	if err := workflow.ExecuteActivity(ctx, CreateRunActivityName,
		activity.CreateRunInput{
			WorkspaceID:    input.WorkspaceID,
			IdempotencyKey: input.IdempotencyKey,
			Name:           input.Name,
			SpecsSnapshot:  input.SpecsSnapshot,
		}).Get(ctx, &createOut); err != nil {
		return nil, fmt.Errorf("run: create: %w", err)
	}

	// The persisted run ID is authoritative: CreateRun derives it from the
	// workspace and idempotency key with runs.RunID. When the caller pinned a
	// RunID that disagrees with that derivation (or the workflow derivation
	// ever drifts from the store), every guarded UPDATE would target a row that
	// does not exist. Fail fast with an explicit error instead of continuing
	// with a phantom id (issue #163 R0).
	persistedID, err := uuid.Parse(createOut.RunID)
	if err != nil {
		return nil, fmt.Errorf("run: create: invalid run_id %q: %w", createOut.RunID, err)
	}
	if persistedID != runID {
		return nil, fmt.Errorf(
			"run: create: run_id mismatch: workflow resolved %s, store persisted %s",
			runID, persistedID)
	}

	// ── 3. State-machine loop ──────────────────────────────────────
	return runStateLoop(ctx, input, runID, contract, createOut.Status)
}

// runLoopResult is the value the state-machine coroutine hands back to the main
// workflow coroutine.
type runLoopResult struct {
	result *RunResult
	err    error
}

// isWorkflowCanceled reports whether the workflow context was canceled, i.e.
// the run was killed via CancelWorkflow (ADR-028 §5).
func isWorkflowCanceled(ctx workflow.Context) bool {
	err := ctx.Err()
	return temporal.IsCanceledError(err) || errors.Is(err, workflow.ErrCanceled)
}

// recordOutcome writes the terminal runs.outcome of a run: 'cancelled' after a
// kill (ADR-028 §5), 'succeeded' on normal completion, 'failed' when the body
// returned an error or panicked (ADR-027 point 3). It is the only outcome
// writer and it always goes through the guarded UpdateRunOutcome activity, so:
//   - runs.status is never touched (ADR-027 point 1);
//   - the first terminal outcome wins: the store guard is
//     WHERE outcome = 'running', so a losing writer affects 0 rows and the
//     activity reports Applied == false with the stored value;
//   - a missing or already-closed run is a silent no-op.
//
// The write runs on a disconnected context on every path. On the cancellation
// path that is required so the activity is not canceled together with the
// workflow (ADR-028 §5); on the completion paths it keeps the write alive when
// a kill arrives while it is in flight — a plain awaited activity would be
// canceled and leave the row at outcome='running' on a closed execution.
//
// The write is awaited, not best-effort: retries are uncapped with bounded
// backoff, so a transient database error blocks the workflow (and the kill
// path) until the outcome lands. A guard rejection is a no-op; only a
// non-retryable error (invalid input — a programming error) is logged and
// returned from, because it can never be applied.
func recordOutcome(ctx workflow.Context, workspaceID, runID uuid.UUID, outcome runs.RunOutcome) {
	dctx, cancel := workflow.NewDisconnectedContext(ctx)
	defer cancel()
	dctx = workflow.WithActivityOptions(dctx, outcomeActivityOptions)
	var out activity.UpdateRunOutcomeOutput
	if err := workflow.ExecuteActivity(dctx, UpdateRunOutcomeActivityName,
		activity.UpdateRunOutcomeInput{
			WorkspaceID: workspaceID,
			RunID:       runID,
			Outcome:     string(outcome),
		}).Get(dctx, &out); err != nil {
		// Only a non-retryable error reaches here: outcomeActivityOptions
		// retries database errors forever, so the write cannot be applied. Keep
		// the bug visible without masking the run result.
		workflow.GetLogger(ctx).Error("record run outcome failed",
			"run_id", runID, "outcome", string(outcome), "error", err)
		return
	}
	if !out.Applied {
		// The guard rejected the write: the run is already closed (or absent).
		// First writer wins — log it and move on, never retry and never
		// overwrite the stored outcome.
		workflow.GetLogger(ctx).Info("run outcome not applied",
			"run_id", runID, "requested", string(outcome), "stored", out.Outcome)
	}
}

// cleanupRun closes the open rows of a run at a terminal exit (#212 Part 6,
// ADR-027 point 8), mirroring recordOutcome on a disconnected context.
func cleanupRun(ctx workflow.Context, workspaceID, runID uuid.UUID, stage runs.StageStatus, task runs.TaskStatus) {
	dctx, cancel := workflow.NewDisconnectedContext(ctx)
	defer cancel()
	var out runs.CleanupRunResult
	err := workflow.ExecuteActivity(workflow.WithActivityOptions(dctx, outcomeActivityOptions), CleanupRunActivityName,
		runs.CleanupRunParams{WorkspaceID: workspaceID, RunID: runID, StageStatus: stage, TaskStatus: task},
	).Get(dctx, &out)
	if err != nil {
		workflow.GetLogger(ctx).Error("cleanup run rows failed", "run_id", runID, "error", err)
		return
	}
	if out.StageRuns == 0 && out.TaskRuns == 0 {
		workflow.GetLogger(ctx).Info("run cleanup not applied", "run_id", runID)
	}
}

// runStateLoop drives the SDLC state machine from startStatus to a terminal
// state or until the feedback budget is exhausted. It is the single writer of
// runs.status (ADR-027 point 1).
func runStateLoop(
	ctx workflow.Context,
	input RunInput,
	runID uuid.UUID,
	contract *statemachine.Contract,
	startStatus string,
) (*RunResult, error) {
	current := startStatus
	var sequence int64
	var retries int
	cycle := 1
	feedbackCycles := 0
	maxFeedback := input.MaxFeedbackCycles
	if maxFeedback <= 0 {
		maxFeedback = defaultMaxFeedback
	}
	feedbackTimeout := input.FeedbackTimeout
	if feedbackTimeout <= 0 {
		feedbackTimeout = defaultFeedbackTimeout
	}

	var gateSignals ApprovalSignalBuffer
	sigCh := workflow.GetSignalChannel(ctx, TransitionRequestSignalName)

	// Run-level budget accumulator (issue #197, PR B): pure workflow state,
	// rebuilt from child results on replay.
	var budget runBudget

	// ── 5. State-machine loop ──────────────────────────────────────
stateLoop:
	for {
		t, ok := contract.Next(current)
		if !ok {
			break
		}

		// Feedback budget guard (monitoring → research, transition 3.14).
		if t.Initiator == statemachine.InitiatorScheduled {
			feedbackCycles++
			if feedbackCycles > maxFeedback {
				break
			}
			cycle++
		}

		// Create StageRun for the current state. The row is always created
		// (or returned idempotently) before the running write below, both on
		// the initial entry and on a repeated cycle, so a stage row never goes
		// running without an existing row.
		stageRunID, err := ensureStageRun(ctx, input, runID, current, contract, cycle)
		if err != nil {
			return nil, fmt.Errorf("run: stage %s: %w", current, err)
		}

		// pending → running when the state begins execution. One activity call
		// per state entry: the row is created pending by ensureStageRun and
		// moves to running before the agent child, the gate, or the evidence
		// wait starts.
		if err := updateStageRunStatus(ctx, input.WorkspaceID, stageRunID,
			runs.StageStatusPending, runs.StageStatusRunning); err != nil {
			return nil, fmt.Errorf("run: stage %s: %w", current, err)
		}

		// Run agent child for agent states (contract worker field, SDLC_STATE_MACHINE.md §2).
		if contract.IsAgentState(current) {
			// Budget gate before the child (issue #197, PR B): run-level
			// hard stop and the day-level check. A breach returns an error —
			// never the feedback-deadline break path — so the run maps to
			// runs.outcome='failed' (ADR-027 §3).
			if err := budget.checkBeforeChild(ctx, input, contract, current); err != nil {
				return nil, err
			}
			result, err := runAgentChild(ctx, input, runID, current, stageRunID)
			if err != nil {
				return nil, fmt.Errorf("run: agent %s: %w", current, err)
			}
			budget.add(result)
			budget.warn80(ctx, input, contract, current)
		}

		// Wait for external evidence or scheduled trigger.
		var facts gates.Facts
		switch t.Initiator {
		case statemachine.InitiatorExternalEvidence:
			facts = waitForEvidence(ctx, sigCh, contract, current, t,
				input, runID, stageRunID, &sequence)
		case statemachine.InitiatorScheduled:
			ev, got := waitForEvidenceWithTimeout(ctx, sigCh, contract, current, t,
				input, runID, stageRunID, &sequence, feedbackTimeout)
			if !got {
				// No feedback trigger before the deadline: the run stays in
				// the scheduled state and the loop ends (SDLC_STATE_MACHINE.md
				// §7: no feedback task, no new cycle). The deadline audit is
				// written inside waitForEvidenceWithTimeout.
				break stateLoop
			}
			facts = ev
		}

		// Every attempt — accepted or rejected — consumes a sequence number,
		// so the monotonic counter stays honest and each rejection gets its
		// own child workflow ID and audit idempotency key (reviewer finding
		// M1 on PR #176).
		sequence++

		// Evaluate gate (all types: auto, agent_review, human_approval).
		// gatePassed tracks the gate outcome for the terminal stage write
		// below; a gate-less transition is accepted without a gate.
		gatePassed := true
		if t.Gate != "" {
			outcome, gateErr := WaitGate(ctx, WaitGateInput{
				WorkspaceID: input.WorkspaceID,
				Name:        t.Gate,
				Facts:       facts,
				RequestedBy: input.RequestedBy,
				WorkflowID:  workflow.GetInfo(ctx).WorkflowExecution.ID,
				StageRunID:  &stageRunID,
				RunID:       &runID,
				Signals:     &gateSignals,
			})
			if gateErr != nil {
				return nil, fmt.Errorf("run: gate %s: %w", t.Gate, gateErr)
			}
			gatePassed = outcome.IsPassed()
			if !outcome.IsPassed() {
				auditRejected(ctx, input, runID, stageRunID, current, t,
					resolveActor(t, input), outcome.Reason, sequence)
				if outcome.Rejected && t.Error.Escalation == statemachine.EscalationNone {
					if err := returnToSender(ctx, input, runID, current, contract,
						outcome.Reason, sequence, stageRunID, &budget); err != nil {
						return nil, fmt.Errorf("run: return to sender %s: %w", current, err)
					}
				}
				continue
			}
		}

		// Apply the transition.
		actor := resolveActor(t, input)
		applied, applyErr := applyTransition(ctx, input, runID, stageRunID,
			current, t.To, t.Gate, actor, t.Condition, sequence)
		if applyErr != nil {
			return nil, fmt.Errorf("run: apply %s->%s: %w", current, t.To, applyErr)
		}
		if !applied {
			// Conflict: re-read current status and re-evaluate (ADR-027
			// point 2). The re-read loop is bounded: after maxConflictRetries
			// unresolved conflicts the workflow fails visibly rather than
			// degrading silently. A human escalation for this case belongs to
			// the escalation infrastructure (#40), not to Stage 3.
			retries++
			if retries > maxConflictRetries {
				return nil, fmt.Errorf(
					"run: conflict on %s->%s unresolved after %d re-reads (escalation pending #40)",
					current, t.To, maxConflictRetries)
			}
			actual, readErr := readRunStatus(ctx, input, runID)
			if readErr != nil {
				return nil, fmt.Errorf("run: conflict re-read: %w", readErr)
			}
			current = actual
			continue
		}
		retries = 0
		// running → terminal on the accepted transition: the current stage
		// row closes before the run moves to the next state.
		terminal := stageTerminalStatus(contract, current, gatePassed)
		if err := updateStageRunStatus(ctx, input.WorkspaceID, stageRunID,
			runs.StageStatusRunning, terminal); err != nil {
			return nil, fmt.Errorf("run: stage %s: %w", current, err)
		}
		current = t.To
	}

	return &RunResult{
		RunID:       runID.String(),
		Status:      current,
		Transitions: sequence,
	}, nil
}

// ── Contract loading ─────────────────────────────────────────────

// loadContract reads and parses the SDLC transition table via an activity.
func loadContract(ctx workflow.Context, path string) (*statemachine.Contract, error) {
	var out activity.LoadSDLCContractOutput
	if err := workflow.ExecuteActivity(ctx, LoadSDLCContractActivityName,
		activity.LoadSDLCContractInput{Path: path}).Get(ctx, &out); err != nil {
		return nil, fmt.Errorf("run: load contract: %w", err)
	}
	return statemachine.Parse(out.ContractJSON)
}

// ── Stage run ────────────────────────────────────────────────────

// ensureStageRun creates (or returns) the StageRun for a state in a cycle.
func ensureStageRun(
	ctx workflow.Context,
	input RunInput,
	runID uuid.UUID,
	state string,
	contract *statemachine.Contract,
	cycle int,
) (uuid.UUID, error) {
	order := contract.Order(state)
	var out activity.CreateStageRunOutput
	key := fmt.Sprintf("%s:%s:%d", runID, state, cycle)
	if err := workflow.ExecuteActivity(ctx, CreateStageRunActivityName,
		activity.CreateStageRunInput{
			WorkspaceID:    input.WorkspaceID,
			RunID:          runID,
			IdempotencyKey: key,
			Name:           stateLabel(contract, state),
			StageOrder:     order,
		}).Get(ctx, &out); err != nil {
		return uuid.Nil, fmt.Errorf("create stage run %s: %w", state, err)
	}
	stageRunID, err := uuid.Parse(out.StageRunID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("parse stage run id %q: %w", out.StageRunID, err)
	}
	return stageRunID, nil
}

// ── Stage run status ─────────────────────────────────────────────

// updateStageRunStatus invokes UpdateStageRunStatusActivity for one guarded
// stage transition (pending → running at state start, running → terminal on an
// accepted transition). The call is a workflow activity with deterministic
// inputs, so its result is recorded in the history and replay reproduces the
// same call.
//
// The contract has three outcomes:
//   - Applied == false happens ONLY when the stored status already equals the
//     requested To (idempotent replay, e.g. the gate-rejection continuation
//     re-requesting pending → running on a row that is already running). This
//     is logged at info and never fails the workflow: the store guard is the
//     authority for this case.
//   - Any other mismatch (current != To) is a StatusConflict error from the
//     store (non-retryable, mapped by the activity to "StatusConflict"). It is
//     an invariant violation and the error is propagated so the workflow fails.
//   - A missing row is ErrNotFound (non-retryable). It is impossible in the
//     flow because ensureStageRun precedes every write; the error is
//     propagated.
func updateStageRunStatus(
	ctx workflow.Context,
	workspaceID, stageRunID uuid.UUID,
	from, to runs.StageStatus,
) error {
	var out activity.UpdateStageRunStatusOutput
	if err := workflow.ExecuteActivity(ctx, UpdateStageRunStatusActivityName,
		activity.UpdateStageRunStatusInput{
			WorkspaceID: workspaceID,
			StageRunID:  stageRunID,
			From:        string(from),
			To:          string(to),
		}).Get(ctx, &out); err != nil {
		return err
	}
	if !out.Applied {
		workflow.GetLogger(ctx).Info("stage run status not applied",
			"stage_run_id", stageRunID,
			"requested_from", string(from),
			"requested_to", string(to),
			"stored", out.Status)
	}
	return nil
}

// stageTerminalStatus derives the terminal stage_runs.status of an accepted
// transition from the state's worker classification and the gate outcome.
// Non-human workers (agent, external, scheduled) close approved; a human gate
// closes approved or rejected per the gate outcome.
//
// The rejected branch is defensive: the terminal write is reached only with
// gatePassed == true (a gate rejection continues with stay_in_state). The
// rejected mapping is kept defensively; the terminal cleanup matrix (ADR-027
// §8) does not terminalize a gate rejection. The contract defines no skipped
// transition, so this writer never emits StageStatusSkipped (derived from
// sdlc_transitions.json, not invented).
func stageTerminalStatus(contract *statemachine.Contract, state string, gatePassed bool) runs.StageStatus {
	if contract.Worker(state) == statemachine.WorkerHuman && !gatePassed {
		return runs.StageStatusRejected
	}
	return runs.StageStatusApproved
}

// ── Agent child ──────────────────────────────────────────────────

// runAgentChild starts a child TaskRunWorkflow for an agent state and returns
// its result so the caller can fold its cost and steps into the run-level
// accumulator (issue #197, PR B).
func runAgentChild(
	ctx workflow.Context,
	input RunInput,
	runID uuid.UUID,
	state string,
	stageRunID uuid.UUID,
) (*TaskRunResult, error) {
	taskRunID := uuid.NewSHA1(uuid.NameSpaceURL,
		[]byte(fmt.Sprintf("ai-sdlc-factory:task:%s:%s", runID, state)))

	childCtx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID: fmt.Sprintf("task-run-%s", taskRunID),
	})
	// A kill propagates to this child through the context scope (not
	// ParentClosePolicy). RunWorkflow writes the stage_runs lifecycle around
	// this child; the child writes its own task_runs row, bound to the stage
	// run of the state it executes (#212 Part 5). Any row left open when the run
	// terminalizes is closed by the RunWorkflow terminal cleanup (#212 Part 6).
	// Only the task-level pair is forwarded: the run/day limits of RunInput
	// stay aggregate-only, so a child must never see the run budget as its own
	// per-task override. The task-level pair is defined by SYSTEM_DESIGN.md §7
	// (max_cost_usd / max_steps, task level) and
	// packages/contracts/schemas/team.schema.json; the run/day enforcement is
	// in RunWorkflow (SYSTEM_DESIGN.md §11.4).
	var result *TaskRunResult
	if err := workflow.ExecuteChildWorkflow(childCtx, TaskRunWorkflow, TaskRunInput{
		TaskRunID:         taskRunID.String(),
		WorkspaceID:       input.WorkspaceID,
		RunID:             runID.String(),
		StageRunID:        stageRunID.String(),
		AgentID:           input.AgentID,
		Profile:           input.Profile,
		ProjectID:         input.ProjectID,
		TaskDescription:   input.Goal,
		DefaultMaxCostUSD: input.DefaultMaxCostUSD,
		DefaultMaxSteps:   input.DefaultMaxSteps,
	}).Get(ctx, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// ── Transition trigger ───────────────────────────────────────────

// waitForEvidence blocks on the transition_request signal channel until a
// command arrives that matches the expected transition. Illegal commands are
// audited and the function keeps waiting.
func waitForEvidence(
	ctx workflow.Context,
	sigCh workflow.ReceiveChannel,
	contract *statemachine.Contract,
	current string,
	t statemachine.Transition,
	input RunInput,
	runID uuid.UUID,
	stageRunID uuid.UUID,
	sequence *int64,
) gates.Facts {
	for {
		var cmd TransitionCommand
		sigCh.Receive(ctx, &cmd)
		if !validateCommand(contract, current, cmd.To) {
			// Consume a sequence number before each audit record so two illegal
			// commands in the same wait never share a cmd_rejected key
			// (ADR-027 §4: the sequence is incremented before every record).
			*sequence++
			auditRejectedCommand(ctx, input, runID, stageRunID, current, cmd, t.Gate, *sequence)
			continue
		}
		return cmd.Facts
	}
}

// waitForEvidenceWithTimeout is waitForEvidence with a deadline. On timeout
// it returns (nil, false) so the caller can exit the loop.
func waitForEvidenceWithTimeout(
	ctx workflow.Context,
	sigCh workflow.ReceiveChannel,
	contract *statemachine.Contract,
	current string,
	t statemachine.Transition,
	input RunInput,
	runID uuid.UUID,
	stageRunID uuid.UUID,
	sequence *int64,
	timeout time.Duration,
) (gates.Facts, bool) {
	deadline := workflow.NewTimer(ctx, timeout)
	for {
		var cmd TransitionCommand
		var received bool

		sel := workflow.NewSelector(ctx)
		sel.AddReceive(sigCh, func(c workflow.ReceiveChannel, _ bool) {
			c.Receive(ctx, &cmd)
			received = true
		})
		sel.AddFuture(deadline, func(_ workflow.Future) {})
		sel.Select(ctx)

		if !received {
			// Deadline exceeded: stay in the current state and audit the
			// reason (stay_in_state semantics of the contract). Consume a
			// sequence number before the record (ADR-027 §4).
			*sequence++
			auditDeadlineExceeded(ctx, input, runID, stageRunID, current, t, *sequence)
			return nil, false // timeout
		}
		if !validateCommand(contract, current, cmd.To) {
			// Consume a sequence number before each audit record so two illegal
			// commands in the same wait never share a cmd_rejected key.
			*sequence++
			auditRejectedCommand(ctx, input, runID, stageRunID, current, cmd, t.Gate, *sequence)
			continue
		}
		return cmd.Facts, true
	}
}

// validateCommand checks that the requested target is a legal transition from
// the current state according to the contract.
func validateCommand(contract *statemachine.Contract, current, target string) bool {
	_, ok := contract.Find(current, target)
	return ok
}

// ── Gate helpers ─────────────────────────────────────────────────

// returnToSender re-runs the producer agent with rejection notes (SDLC_STATE_
// MACHINE.md §4: "a rejection returns the notes to the architect/PM").
func returnToSender(
	ctx workflow.Context,
	input RunInput,
	runID uuid.UUID,
	reviewState string,
	contract *statemachine.Contract,
	reason string,
	sequence int64,
	stageRunID uuid.UUID,
	budget *runBudget,
) error {
	producer, ok := producerState(contract, reviewState)
	if !ok || !contract.IsAgentState(producer) {
		return nil
	}
	// Budget gate before the rework child (issue #197, PR B): a rework child
	// counts toward the run budget like any other child. A breach returns an
	// error so the run fails (runs.outcome='failed', ADR-027 §3).
	if err := budget.checkBeforeChild(ctx, input, contract, producer); err != nil {
		return err
	}
	// The sequence makes the rework child unique per rejection, so a second
	// rejection of the same review does not collide with the first child's
	// workflow ID (Temporal rejects a duplicate child workflow ID). Because
	// the workflow increments the sequence before every attempt — including
	// a rejected one — each rejection produces a distinct child ID.
	taskRunID := uuid.NewSHA1(uuid.NameSpaceURL,
		[]byte(fmt.Sprintf("ai-sdlc-factory:rework:%s:%s:%d", runID, producer, sequence)))

	childCtx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID: fmt.Sprintf("task-run-%s", taskRunID),
	})
	// A kill propagates to this rework child through the context scope (not
	// ParentClosePolicy). RunWorkflow writes the stage_runs lifecycle around
	// this child; the child writes its own task_runs row, bound to the stage
	// run of the review that rejected the work (#212 Part 5). The RunWorkflow
	// terminal cleanup closes any row left open at the run exit (#212 Part 6).
	// Same rule as runAgentChild: only the task-level pair is forwarded, the
	// run/day limits stay aggregate-only. The task-level pair is defined by
	// SYSTEM_DESIGN.md §7 (max_cost_usd / max_steps, task level) and
	// packages/contracts/schemas/team.schema.json; the run/day enforcement is
	// in RunWorkflow (SYSTEM_DESIGN.md §11.4).
	var result *TaskRunResult
	if err := workflow.ExecuteChildWorkflow(childCtx, TaskRunWorkflow, TaskRunInput{
		TaskRunID:         taskRunID.String(),
		WorkspaceID:       input.WorkspaceID,
		RunID:             runID.String(),
		StageRunID:        stageRunID.String(),
		AgentID:           input.AgentID,
		Profile:           input.Profile,
		ProjectID:         input.ProjectID,
		TaskDescription:   input.Goal,
		IncomingFeedback:  []string{reason},
		DefaultMaxCostUSD: input.DefaultMaxCostUSD,
		DefaultMaxSteps:   input.DefaultMaxSteps,
	}).Get(ctx, &result); err != nil {
		return fmt.Errorf("rework child %s seq %d: %w", producer, sequence, err)
	}
	// The rework child's cost and steps count toward the run budget.
	budget.add(result)
	budget.warn80(ctx, input, contract, producer)
	return nil
}

// ── Transition application ───────────────────────────────────────

// applyTransition calls the UpdateRunStatus activity. It returns
// applied=false for a StatusConflict (optimistic lock failure) without an
// error, so the caller can re-read and re-evaluate (ADR-027 point 2).
func applyTransition(
	ctx workflow.Context,
	input RunInput,
	runID, stageRunID uuid.UUID,
	from, to, gate, actor, reason string,
	sequence int64,
) (bool, error) {
	var out activity.UpdateRunStatusOutput
	err := workflow.ExecuteActivity(ctx, UpdateRunStatusActivityName,
		activity.UpdateRunStatusInput{
			WorkspaceID: input.WorkspaceID,
			RunID:       runID,
			StageRunID:  &stageRunID,
			From:        from,
			To:          to,
			Actor:       actor,
			Gate:        gate,
			Reason:      reason,
			Sequence:    sequence,
		}).Get(ctx, &out)
	if err != nil {
		var appErr *temporal.ApplicationError
		if errors.As(err, &appErr) && appErr.Type() == "StatusConflict" {
			return false, nil
		}
		return false, err
	}
	return out.Applied, nil
}

// readRunStatus calls GetRun to resolve the actual persisted status after a
// conflict (ADR-027 point 2: re-read, re-evaluate, never retry blindly).
func readRunStatus(ctx workflow.Context, input RunInput, runID uuid.UUID) (string, error) {
	var out activity.GetRunOutput
	if err := workflow.ExecuteActivity(ctx, GetRunActivityName,
		activity.GetRunInput{
			WorkspaceID: input.WorkspaceID,
			RunID:       runID,
		}).Get(ctx, &out); err != nil {
		return "", err
	}
	return out.Status, nil
}

// ── Audit helpers ────────────────────────────────────────────────

// auditRejected writes the audit record for a gate rejection (the run stays in
// its current state; contract error.status = stay_in_state). Details carry the
// full ADR-027 point 4 field set: run_id, stage_run_id, from, to, actor, gate,
// reason.
func auditRejected(
	ctx workflow.Context,
	input RunInput,
	runID uuid.UUID,
	stageRunID uuid.UUID,
	current string,
	t statemachine.Transition,
	actor string,
	reason string,
	sequence int64,
) {
	key := fmt.Sprintf("%s:%d:rejected", runID, sequence)
	recordAudit(ctx, audit.Event{
		WorkspaceID:    input.WorkspaceID,
		ActorID:        sdkaudit.SystemActor("run_workflow"),
		Action:         "run_status_changed",
		IdempotencyKey: key,
		ResourceID:     runID.String(),
		Details: map[string]any{
			"run_id":       runID.String(),
			"stage_run_id": stageRunID.String(),
			"from":         current,
			"to":           t.To,
			"status":       "stay_in_state",
			"actor":        actor,
			"gate":         t.Gate,
			"reason":       reason,
		},
	})
}

// auditRejectedCommand writes the audit record for an illegal transition
// command (undocumented pair rejected by the contract guard). Details carry
// the full ADR-027 point 4 field set, with the actor taken from the command.
func auditRejectedCommand(
	ctx workflow.Context,
	input RunInput,
	runID uuid.UUID,
	stageRunID uuid.UUID,
	current string,
	cmd TransitionCommand,
	gate string,
	sequence int64,
) {
	key := fmt.Sprintf("%s:%d:cmd_rejected", runID, sequence)
	recordAudit(ctx, audit.Event{
		WorkspaceID:    input.WorkspaceID,
		ActorID:        audit.ActorForRun(cmd.Actor),
		Action:         "run_status_changed",
		IdempotencyKey: key,
		ResourceID:     runID.String(),
		Details: map[string]any{
			"run_id":       runID.String(),
			"stage_run_id": stageRunID.String(),
			"from":         current,
			"to":           cmd.To,
			"status":       "stay_in_state",
			"actor":        cmd.Actor,
			"gate":         gate,
			"reason":       "undocumented transition",
		},
	})
}

// auditDeadlineExceeded writes the audit record for a feedback deadline that
// expired without a trigger. The run stays in the scheduled state (contract
// stay_in_state semantics); this is not an escalation policy — escalation is
// tracked in #40.
//
// Convention: the actor is "system:run_workflow" (the single writer of the
// record) in both the envelope and details. The timer expiry is a control
// flow event, not an actor action.
func auditDeadlineExceeded(
	ctx workflow.Context,
	input RunInput,
	runID uuid.UUID,
	stageRunID uuid.UUID,
	current string,
	t statemachine.Transition,
	sequence int64,
) {
	key := fmt.Sprintf("%s:%d:deadline", runID, sequence)
	recordAudit(ctx, audit.Event{
		WorkspaceID:    input.WorkspaceID,
		ActorID:        sdkaudit.SystemActor("run_workflow"),
		Action:         "run_status_changed",
		IdempotencyKey: key,
		ResourceID:     runID.String(),
		Details: map[string]any{
			"run_id":       runID.String(),
			"stage_run_id": stageRunID.String(),
			"from":         current,
			"to":           t.To,
			"status":       "stay_in_state",
			"actor":        sdkaudit.SystemActor("run_workflow"),
			"gate":         t.Gate,
			"reason":       "stage deadline exceeded",
		},
	})
}

// ── Pure helpers ─────────────────────────────────────────────────

// resolveActor maps a transition initiator to the audit actor string.
func resolveActor(t statemachine.Transition, input RunInput) string {
	switch t.Initiator {
	case statemachine.InitiatorHumanApproval:
		if input.RequestedBy != uuid.Nil {
			return sdkaudit.AgentActor(input.RequestedBy)
		}
		return sdkaudit.SystemActor("human_approval")
	case statemachine.InitiatorExternalEvidence:
		return sdkaudit.SystemActor("external_evidence")
	case statemachine.InitiatorScheduled:
		return sdkaudit.SystemActor("scheduled")
	default:
		return sdkaudit.SystemActor("run_workflow")
	}
}

// producerState finds the state whose outgoing transition leads to reviewState.
// It is used for the return-to-sender path (AC2).
//
// Determinism note: the contract guarantees at most one incoming edge per
// review state, so "first matching To" is deterministic. If the contract is
// ever extended with multi-incoming review states, this resolution must be
// revisited (reviewer nit on PR #176).
func producerState(contract *statemachine.Contract, reviewState string) (string, bool) {
	for _, t := range contract.Transitions {
		if t.To == reviewState {
			return t.From, true
		}
	}
	return "", false
}

// stateLabel returns the contract label for a state, falling back to the id.
func stateLabel(contract *statemachine.Contract, state string) string {
	if l := contract.Label(state); l != "" {
		return l
	}
	return state
}
