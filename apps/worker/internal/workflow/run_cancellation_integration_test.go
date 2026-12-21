package workflow_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	workeractivity "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/audit"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/gates"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/testutil"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/workflow"
)

// The cancellation handler of RunWorkflow (ADR-028 §5, #137 Phase 2) is proven
// end to end here: the real RunWorkflow, the real UpdateRunOutcome activity and
// the real PostgreSQL store. Every other activity is mocked so the run parks in
// a known state; the assertions read runs.outcome and runs.status from the
// database. Docker availability is the only permitted skip reason (CI fails
// instead of skipping).

// blockedExternalEvidenceContract parks a run in "build" waiting for external
// CI evidence. "build" is not an agent state, so no child workflow is spawned.
const blockedExternalEvidenceContract = `{
	"version": "1.0",
	"states": [{"id": "build", "worker": "external"}, {"id": "release", "worker": "human"}],
	"transitions": [
		{"id": "3.12", "from": "build", "to": "release", "initiator": "external_evidence", "gate": "ci_green", "condition": "ci green", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}}
	]
}`

// blockedGateContract parks a run in "requirements_review" behind a human
// approval gate. "requirements_review" is not an agent state.
const blockedGateContract = `{
	"version": "1.0",
	"states": [{"id": "requirements_review", "worker": "human"}, {"id": "design", "worker": "agent"}],
	"transitions": [
		{"id": "3.4", "from": "requirements_review", "to": "design", "initiator": "human_approval", "gate": "requirements_approved", "condition": "approved", "error": {"status": "stay_in_state", "audit": true, "escalation": "none"}}
	]
}`

func TestRunWorkflowCancellationWritesOutcomeIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}

	pool := testutil.StartPostgres(t, "run_cancel_test", []string{
		"0001_init_squads_and_agents.up.sql",
		"0002_init_tasks_and_sdlc.up.sql",
		"0019_runs_outcome_and_specs_snapshot.up.sql",
		"0020_stage_runs_cancelled_failed.up.sql",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	store := runs.NewPostgresStore(pool)
	ws := uuid.New()
	seedCancellationWorkspace(t, ctx, pool, ws)
	key := "cancel-running-1"
	runID := runs.RunID(ws, key)
	// Seed the run row in a non-terminal SDLC state so the "status unchanged"
	// assertion is meaningful.
	seedRunInStatus(t, ctx, pool, ws, key, runs.RunStatusBuild)
	stageID, taskID := seedOpenStageAndTask(t, ctx, pool, ws, runID)

	env := newCancellationEnv(t, store, blockedExternalEvidenceContract, "build")
	env.RegisterDelayedCallback(func() { env.CancelWorkflow() }, time.Millisecond)
	env.ExecuteWorkflow(workflow.RunWorkflow, workflow.RunInput{
		WorkspaceID:    ws,
		IdempotencyKey: key,
		Name:           "cancel while running",
	})

	require.True(t, env.IsWorkflowCompleted())
	require.True(t, temporal.IsCanceledError(env.GetWorkflowError()),
		"the workflow must complete as canceled, got %v", env.GetWorkflowError())

	run, err := store.GetRun(ctx, ws, runID)
	require.NoError(t, err)
	assert.Equal(t, runs.OutcomeCancelled, run.Outcome, "cancel must record the cancelled outcome")
	assert.Equal(t, runs.RunStatusBuild, run.Status, "cancel must not change the SDLC status")
	assert.Equal(t, "cancelled", rowStatus(t, ctx, pool, ws, "stage_runs", stageID),
		"kill closes the open stage row as cancelled")
	assert.Equal(t, "cancelled", rowStatus(t, ctx, pool, ws, "task_runs", taskID),
		"kill closes the open task row as cancelled")
}

func TestRunWorkflowCancellationDuringGateWritesOutcomeIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}

	pool := testutil.StartPostgres(t, "run_cancel_gate_test", []string{
		"0001_init_squads_and_agents.up.sql",
		"0002_init_tasks_and_sdlc.up.sql",
		"0019_runs_outcome_and_specs_snapshot.up.sql",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	store := runs.NewPostgresStore(pool)
	ws := uuid.New()
	seedCancellationWorkspace(t, ctx, pool, ws)
	key := "cancel-gate-1"
	runID := runs.RunID(ws, key)
	seedRunInStatus(t, ctx, pool, ws, key, runs.RunStatusRequirementsReview)

	env := newCancellationEnv(t, store, blockedGateContract, "requirements_review")
	// Force the human gate to open an approval request and block on the
	// decision; the poll never resolves before the kill lands.
	env.RegisterActivityWithOptions(func(_ context.Context, _ workeractivity.ApprovalPollInput) (workeractivity.ApprovalPollOutput, error) {
		return workeractivity.ApprovalPollOutput{Status: "pending"}, nil
	}, activity.RegisterOptions{Name: workflow.ApprovalPollActivityName})
	env.RegisterDelayedCallback(func() { env.CancelWorkflow() }, 5*time.Millisecond)
	env.ExecuteWorkflow(workflow.RunWorkflow, workflow.RunInput{
		WorkspaceID:    ws,
		IdempotencyKey: key,
		Name:           "cancel during wait gate",
	})

	require.True(t, env.IsWorkflowCompleted())
	require.True(t, temporal.IsCanceledError(env.GetWorkflowError()),
		"the workflow must complete as canceled, got %v", env.GetWorkflowError())

	run, err := store.GetRun(ctx, ws, runID)
	require.NoError(t, err)
	assert.Equal(t, runs.OutcomeCancelled, run.Outcome, "cancel during a gate must record the cancelled outcome")
	assert.Equal(t, runs.RunStatusRequirementsReview, run.Status, "cancel must not change the SDLC status")
}

// TestUpdateRunOutcomeActivityClosedRunIntegration proves the idempotency and
// immutability guarantees at the DB level: a cancel of a closed run is a silent
// no-op and never overwrites a terminal outcome; a cancel of a missing run is
// also a silent no-op (ADR-028 §5).
func TestUpdateRunOutcomeActivityClosedRunIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}

	pool := testutil.StartPostgres(t, "run_cancel_closed_test", []string{
		"0001_init_squads_and_agents.up.sql",
		"0002_init_tasks_and_sdlc.up.sql",
		"0019_runs_outcome_and_specs_snapshot.up.sql",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	store := runs.NewPostgresStore(pool)
	ws := uuid.New()
	seedCancellationWorkspace(t, ctx, pool, ws)
	key := "cancel-closed-1"
	runID := runs.RunID(ws, key)
	seedRunInStatus(t, ctx, pool, ws, key, runs.RunStatusMonitoring)
	// The run already reached a terminal outcome: force it directly so the
	// guard rejection is modeled without depending on a prior store write.
	setRunOutcomeDirect(t, ctx, pool, ws, runID, runs.OutcomeSucceeded)

	act := workeractivity.NewUpdateRunOutcomeActivity(store)
	out, err := act.Execute(ctx, workeractivity.UpdateRunOutcomeInput{
		WorkspaceID: ws, RunID: runID, Outcome: string(runs.OutcomeCancelled),
	})
	require.NoError(t, err, "a cancel of a closed run must not fail")
	assert.False(t, out.Applied)
	assert.Equal(t, string(runs.OutcomeSucceeded), out.Outcome)

	run, err := store.GetRun(ctx, ws, runID)
	require.NoError(t, err)
	assert.Equal(t, runs.OutcomeSucceeded, run.Outcome, "a terminal outcome must not be overwritten")
	assert.Equal(t, runs.RunStatusMonitoring, run.Status, "the SDLC status must be untouched")

	// A missing run is a silent no-op, not an error.
	missing, err := act.Execute(ctx, workeractivity.UpdateRunOutcomeInput{
		WorkspaceID: ws, RunID: uuid.New(), Outcome: string(runs.OutcomeCancelled),
	})
	require.NoError(t, err, "a cancel of a missing run must not fail")
	assert.False(t, missing.Applied)
}

// newCancellationEnv builds a Temporal test environment with RunWorkflow and the
// real UpdateRunOutcome activity (backed by store). Every other activity is
// mocked. createStatus is the status the mocked CreateRun reports.
func newCancellationEnv(t *testing.T, store runs.Store, contractJSON, createStatus string) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflow.RunWorkflow)

	env.RegisterActivityWithOptions(func(_ context.Context, _ workeractivity.LoadSDLCContractInput) (workeractivity.LoadSDLCContractOutput, error) {
		return workeractivity.LoadSDLCContractOutput{ContractJSON: []byte(contractJSON)}, nil
	}, activity.RegisterOptions{Name: workflow.LoadSDLCContractActivityName})

	env.RegisterActivityWithOptions(func(_ context.Context, in workeractivity.CreateRunInput) (workeractivity.CreateRunOutput, error) {
		return workeractivity.CreateRunOutput{
			RunID:   runs.RunID(in.WorkspaceID, in.IdempotencyKey).String(),
			Status:  createStatus,
			Outcome: "running",
			Created: true,
		}, nil
	}, activity.RegisterOptions{Name: workflow.CreateRunActivityName})

	env.RegisterActivityWithOptions(func(_ context.Context, in workeractivity.CreateStageRunInput) (workeractivity.CreateStageRunOutput, error) {
		return workeractivity.CreateStageRunOutput{
			StageRunID: uuid.NewSHA1(uuid.NameSpaceURL, []byte(in.IdempotencyKey)).String(),
			Status:     "pending",
			Created:    true,
		}, nil
	}, activity.RegisterOptions{Name: workflow.CreateStageRunActivityName})

	env.RegisterActivityWithOptions(func(_ context.Context, in workeractivity.UpdateStageRunStatusInput) (workeractivity.UpdateStageRunStatusOutput, error) {
		return workeractivity.UpdateStageRunStatusOutput{
			StageRunID: in.StageRunID.String(),
			Status:     in.To,
			Applied:    true,
		}, nil
	}, activity.RegisterOptions{Name: workflow.UpdateStageRunStatusActivityName})

	env.RegisterActivityWithOptions(func(_ context.Context, in workeractivity.UpdateRunStatusInput) (workeractivity.UpdateRunStatusOutput, error) {
		return workeractivity.UpdateRunStatusOutput{RunID: in.RunID.String(), Status: in.To, Applied: true}, nil
	}, activity.RegisterOptions{Name: workflow.UpdateRunStatusActivityName})

	env.RegisterActivityWithOptions(func(_ context.Context, in workeractivity.GetRunInput) (workeractivity.GetRunOutput, error) {
		return workeractivity.GetRunOutput{RunID: in.RunID.String(), Status: createStatus}, nil
	}, activity.RegisterOptions{Name: workflow.GetRunActivityName})

	env.RegisterActivityWithOptions(func(_ context.Context, _ workeractivity.GateCheckInput) (workeractivity.GateCheckOutput, error) {
		return workeractivity.GateCheckOutput{Approved: false, GateType: "human_approval"}, nil
	}, activity.RegisterOptions{Name: workflow.GateCheckActivityName})
	env.RegisterActivityWithOptions(func(_ context.Context, _ workeractivity.ApprovalCreateInput) (workeractivity.ApprovalCreateOutput, error) {
		return workeractivity.ApprovalCreateOutput{ApprovalID: "approval-1"}, nil
	}, activity.RegisterOptions{Name: workflow.ApprovalCreateActivityName})
	env.RegisterActivityWithOptions(func(_ context.Context, _ workeractivity.ApprovalExpireInput) (gates.ExpiredApproval, error) {
		return gates.ExpiredApproval{Expired: false}, nil
	}, activity.RegisterOptions{Name: workflow.ApprovalExpireActivityName})
	env.RegisterActivityWithOptions(func(_ context.Context, _ workeractivity.ApprovalDecideInput) error { return nil }, activity.RegisterOptions{Name: workflow.ApprovalDecideActivityName})
	env.RegisterActivityWithOptions(func(_ context.Context, _ audit.Event) error { return nil }, activity.RegisterOptions{Name: workflow.AuditRecordActivityName})

	// The real cancellation writers.
	env.RegisterActivityWithOptions(workeractivity.NewUpdateRunOutcomeActivity(store).Execute, activity.RegisterOptions{
		Name: workflow.UpdateRunOutcomeActivityName,
	})
	env.RegisterActivityWithOptions(workeractivity.NewCleanupRunActivity(store).Execute, activity.RegisterOptions{
		Name: workflow.CleanupRunActivityName,
	})
	return env
}

// seedCancellationWorkspace inserts the workspace row required by the runs and
// audit foreign keys.
func seedCancellationWorkspace(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ws uuid.UUID) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO workspaces (id, name, owner_id) VALUES ($1, 'run-cancel', 'human:test')`, ws)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}

// seedRunInStatus inserts a run row (derived from ws+key) and forces its SDLC
// status to the given value. A test fixture only: production status writes go
// through UpdateRunStatus (ADR-027 point 1).
func seedRunInStatus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ws uuid.UUID, key string, status runs.RunStatus) uuid.UUID {
	t.Helper()
	runID := runs.RunID(ws, key)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
		INSERT INTO runs (id, workspace_id, name, status, outcome)
		VALUES ($1, $2, 'run', $3, 'running')`,
		runID, ws, string(status))
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	return runID
}

// seedOpenStageAndTask inserts one running stage_runs row and one running
// task_runs row of the run, so the kill cleanup has open rows to close.
func seedOpenStageAndTask(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ws, runID uuid.UUID) (uuid.UUID, uuid.UUID) {
	squadID, profileID, agentID, stageID, taskID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
		WITH s AS (INSERT INTO squads (id, workspace_id, name) VALUES ($1, $2, 'squad') RETURNING id),
		     p AS (INSERT INTO model_profiles (id, workspace_id, name, provider, model_name, capability)
		           VALUES ($3, $2, 'p', 'test', 'm', 'code-fast') RETURNING id),
		     a AS (INSERT INTO agents (id, squad_id, workspace_id, name, role_version, model_profile_id)
		           SELECT $4, s.id, $2, 'a', 'v1', p.id FROM s, p RETURNING id),
		     st AS (INSERT INTO stage_runs (id, run_id, workspace_id, name, status)
		            VALUES ($5, $6, $2, 'Build', 'running') RETURNING id)
		INSERT INTO task_runs (id, stage_run_id, workspace_id, name, agent_id, status)
		SELECT $7, st.id, $2, 'task', a.id, 'running' FROM st, a`,
		squadID, ws, profileID, agentID, stageID, runID, taskID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	return stageID, taskID
}

// rowStatus reads the status of one row under the workspace RLS scope.
func rowStatus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ws uuid.UUID, table string, id uuid.UUID) string {
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	var status string
	require.NoError(t, tx.QueryRow(ctx, `SELECT status FROM `+table+` WHERE id = $1`, id).Scan(&status))
	return status
}

// setRunOutcomeDirect forces runs.outcome to model a run that already reached a
// terminal outcome.
func setRunOutcomeDirect(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ws, runID uuid.UUID, outcome runs.RunOutcome) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE runs SET outcome = $2 WHERE id = $1`, runID, string(outcome))
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}
