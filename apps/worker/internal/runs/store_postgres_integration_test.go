package runs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	postgrescontainer "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// TestPostgresStoreRunLifecycle exercises the store against a real PostgreSQL
// container (migrations 0002 + 0019 + 0020). It pins the guarded-update contract:
// a foreign from-status is a conflict and changes nothing, while a replay of
// the same transition is idempotent. Skipped when Docker is unavailable.
func TestPostgresStoreRunLifecycle(t *testing.T) {
	pool := startRunsPostgres(t, "runs_test")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	store := NewPostgresStore(pool)
	ws := uuid.New()
	seedWorkspace(t, ctx, pool, ws, "runs")

	// ── CreateRun is idempotent on the external command key ──
	first, err := store.CreateRun(ctx, CreateRunParams{
		WorkspaceID: ws, IdempotencyKey: "command-1", Name: "Run one",
	})
	require.NoError(t, err)
	require.True(t, first.Created)
	require.Equal(t, RunID(ws, "command-1"), first.Run.ID)
	require.Equal(t, RunStatusIdea, first.Run.Status)
	require.Equal(t, OutcomeRunning, first.Run.Outcome)
	require.Nil(t, first.Run.SpecsSnapshot)

	second, err := store.CreateRun(ctx, CreateRunParams{
		WorkspaceID: ws, IdempotencyKey: "command-1", Name: "Run one (retry)",
	})
	require.NoError(t, err)
	assert.False(t, second.Created, "a repeated key must not insert a duplicate")
	assert.Equal(t, first.Run.ID, second.Run.ID)
	assert.Equal(t, "Run one", second.Run.Name, "the existing row wins over the retry payload")

	var runCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE workspace_id = $1`, ws).Scan(&runCount))
	assert.Equal(t, 1, runCount)

	// ── specs_snapshot is pinned once and never rewritten ──────
	// ADR-027 point 6: the first CreateRun is the only writer of
	// runs.specs_snapshot; a retry with a different snapshot must not
	// change the pinned value (ON CONFLICT (id) DO NOTHING).
	pinned, err := store.CreateRun(ctx, CreateRunParams{
		WorkspaceID: ws, IdempotencyKey: "command-snapshot", Name: "Snapshot run",
		SpecsSnapshot: []byte(`{"contract":"1.0","specs":["a","b"]}`),
	})
	require.NoError(t, err)
	require.True(t, pinned.Created)
	// JSONB normalizes formatting (key order, spacing), so compare semantically.
	require.JSONEq(t, `{"contract":"1.0","specs":["a","b"]}`, string(pinned.Run.SpecsSnapshot))

	retry, err := store.CreateRun(ctx, CreateRunParams{
		WorkspaceID: ws, IdempotencyKey: "command-snapshot", Name: "Snapshot run (retry)",
		SpecsSnapshot: []byte(`{"contract":"2.0","specs":["drifted"]}`),
	})
	require.NoError(t, err)
	assert.False(t, retry.Created, "a repeated key must not insert a duplicate")
	assert.Equal(t, pinned.Run.ID, retry.Run.ID)
	assert.JSONEq(t, `{"contract":"1.0","specs":["a","b"]}`, string(retry.Run.SpecsSnapshot),
		"the retried snapshot must not overwrite the pinned one")

	var storedSnapshot []byte
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT specs_snapshot::text FROM runs WHERE id = $1`, pinned.Run.ID).Scan(&storedSnapshot))
	assert.JSONEq(t, `{"contract":"1.0","specs":["a","b"]}`, string(storedSnapshot),
		"the persisted column must still hold the first pinned snapshot")

	// ── Guarded update: accepted ──────────────────────────────
	accepted, err := store.UpdateRunStatus(ctx, UpdateRunStatusParams{
		WorkspaceID: ws, RunID: first.Run.ID,
		From: RunStatusIdea, To: RunStatusResearch,
	})
	require.NoError(t, err)
	require.True(t, accepted.Applied)
	assert.Equal(t, RunStatusResearch, accepted.Run.Status)

	// ── Guarded update: foreign from-status is a conflict ─────
	_, err = store.UpdateRunStatus(ctx, UpdateRunStatusParams{
		WorkspaceID: ws, RunID: first.Run.ID,
		From: RunStatusIdea, To: RunStatusRequirements,
	})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrConflict)

	var conflict *ConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Equal(t, string(RunStatusResearch), conflict.Current,
		"the conflict must report the observed status")
	assert.Equal(t, string(RunStatusIdea), conflict.From)

	current, err := store.GetRun(ctx, ws, first.Run.ID)
	require.NoError(t, err)
	assert.Equal(t, RunStatusResearch, current.Status, "a rejected transition must not move the run")

	// ── Guarded update: replay of the same transition ────────
	replay, err := store.UpdateRunStatus(ctx, UpdateRunStatusParams{
		WorkspaceID: ws, RunID: first.Run.ID,
		From: RunStatusIdea, To: RunStatusResearch,
	})
	require.NoError(t, err, "a retried activity must not fail after a lost ack")
	assert.False(t, replay.Applied)
	assert.Equal(t, RunStatusResearch, replay.Run.Status)

	// ── UpdateRunOutcome writes outcome only, never status ────
	// The run is currently in research (from the guarded update above).
	cancelled, err := store.UpdateRunOutcome(ctx, UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: first.Run.ID, Outcome: OutcomeCancelled,
	})
	require.NoError(t, err)
	require.True(t, cancelled.Applied)
	assert.Equal(t, OutcomeCancelled, cancelled.Outcome)

	afterCancel, err := store.GetRun(ctx, ws, first.Run.ID)
	require.NoError(t, err)
	assert.Equal(t, OutcomeCancelled, afterCancel.Outcome)
	assert.Equal(t, RunStatusResearch, afterCancel.Status,
		"cancel must record the outcome without changing the SDLC status")

	// A repeated cancel is idempotent.
	replayOutcome, err := store.UpdateRunOutcome(ctx, UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: first.Run.ID, Outcome: OutcomeCancelled,
	})
	require.NoError(t, err)
	assert.False(t, replayOutcome.Applied)
	assert.Equal(t, OutcomeCancelled, replayOutcome.Outcome)

	// A terminal outcome is immutable: a later cancel must not overwrite it.
	setRunOutcome(t, ctx, pool, ws, first.Run.ID, OutcomeSucceeded)
	closed, err := store.UpdateRunOutcome(ctx, UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: first.Run.ID, Outcome: OutcomeCancelled,
	})
	require.NoError(t, err)
	assert.False(t, closed.Applied)
	assert.Equal(t, OutcomeSucceeded, closed.Outcome,
		"a terminal outcome must not be overwritten by a cancel")

	// A missing run is reported as not found (the activity turns it into a
	// silent no-op).
	_, err = store.UpdateRunOutcome(ctx, UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: uuid.New(), Outcome: OutcomeCancelled,
	})
	assert.ErrorIs(t, err, ErrNotFound)

	// ── Stage runs: feedback cycles may repeat a status ──────
	stage1, err := store.CreateStageRun(ctx, CreateStageRunParams{
		WorkspaceID: ws, RunID: first.Run.ID, IdempotencyKey: "research:1",
		Name: "Research", StageOrder: 1,
	})
	require.NoError(t, err)
	require.True(t, stage1.Created)
	assert.Equal(t, StageStatusPending, stage1.StageRun.Status)

	stageRetry, err := store.CreateStageRun(ctx, CreateStageRunParams{
		WorkspaceID: ws, RunID: first.Run.ID, IdempotencyKey: "research:1",
		Name: "Research", StageOrder: 1,
	})
	require.NoError(t, err)
	assert.False(t, stageRetry.Created)
	assert.Equal(t, stage1.StageRun.ID, stageRetry.StageRun.ID)

	// A second Research cycle is a new row with the same (run_id, status).
	stage2, err := store.CreateStageRun(ctx, CreateStageRunParams{
		WorkspaceID: ws, RunID: first.Run.ID, IdempotencyKey: "research:2",
		Name: "Research", StageOrder: 1,
	})
	require.NoError(t, err)
	require.True(t, stage2.Created)
	assert.NotEqual(t, stage1.StageRun.ID, stage2.StageRun.ID)

	var stageCount int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM stage_runs WHERE run_id = $1 AND status = 'pending'`, first.Run.ID).Scan(&stageCount))
	assert.Equal(t, 2, stageCount, "(run_id, status) must not be unique")

	// ── Stage transition stamps started_at/completed_at ──────
	stageRunning, err := store.UpdateStageRunStatus(ctx, UpdateStageRunStatusParams{
		WorkspaceID: ws, StageRunID: stage1.StageRun.ID,
		From: StageStatusPending, To: StageStatusRunning,
	})
	require.NoError(t, err)
	assert.True(t, stageRunning.Applied)
	require.NotNil(t, stageRunning.StageRun.StartedAt)
	assert.Nil(t, stageRunning.StageRun.CompletedAt)

	stageApproved, err := store.UpdateStageRunStatus(ctx, UpdateStageRunStatusParams{
		WorkspaceID: ws, StageRunID: stage1.StageRun.ID,
		From: StageStatusRunning, To: StageStatusApproved,
	})
	require.NoError(t, err)
	require.NotNil(t, stageApproved.StageRun.CompletedAt)

	_, err = store.UpdateStageRunStatus(ctx, UpdateStageRunStatusParams{
		WorkspaceID: ws, StageRunID: stage1.StageRun.ID,
		From: StageStatusPending, To: StageStatusRunning,
	})
	assert.ErrorIs(t, err, ErrConflict)

	// ── 0020: cancelled and failed are terminal ───────────────
	stageCancelled, err := store.UpdateStageRunStatus(ctx, UpdateStageRunStatusParams{
		WorkspaceID: ws, StageRunID: stage2.StageRun.ID,
		From: StageStatusPending, To: StageStatusCancelled,
	})
	require.NoError(t, err)
	require.True(t, stageCancelled.Applied)
	assert.Equal(t, StageStatusCancelled, stageCancelled.StageRun.Status)
	require.NotNil(t, stageCancelled.StageRun.CompletedAt)

	stage3, err := store.CreateStageRun(ctx, CreateStageRunParams{
		WorkspaceID: ws, RunID: first.Run.ID, IdempotencyKey: "research:3",
		Name: "Research", StageOrder: 1,
	})
	require.NoError(t, err)
	require.True(t, stage3.Created)
	_, err = store.UpdateStageRunStatus(ctx, UpdateStageRunStatusParams{
		WorkspaceID: ws, StageRunID: stage3.StageRun.ID,
		From: StageStatusPending, To: StageStatusRunning,
	})
	require.NoError(t, err)
	stageFailed, err := store.UpdateStageRunStatus(ctx, UpdateStageRunStatusParams{
		WorkspaceID: ws, StageRunID: stage3.StageRun.ID,
		From: StageStatusRunning, To: StageStatusFailed,
	})
	require.NoError(t, err)
	require.True(t, stageFailed.Applied)
	assert.Equal(t, StageStatusFailed, stageFailed.StageRun.Status)
	require.NotNil(t, stageFailed.StageRun.CompletedAt)

	// ── Task runs: guarded create and status transitions ─────
	agentID := seedAgent(t, ctx, pool, ws)
	taskID := uuid.New()
	taskCreated, err := store.CreateTaskRun(ctx, CreateTaskRunParams{
		WorkspaceID: ws, TaskRunID: taskID, StageRunID: stage1.StageRun.ID,
		Name: "task", AgentID: agentID,
	})
	require.NoError(t, err)
	require.True(t, taskCreated.Created)
	assert.Equal(t, taskID, taskCreated.TaskRun.ID)
	assert.Equal(t, TaskStatusPending, taskCreated.TaskRun.Status)

	// Idempotent create: the deterministic ID returns the existing row.
	taskRetry, err := store.CreateTaskRun(ctx, CreateTaskRunParams{
		WorkspaceID: ws, TaskRunID: taskID, StageRunID: stage1.StageRun.ID,
		Name: "task (retry)", AgentID: agentID,
	})
	require.NoError(t, err)
	assert.False(t, taskRetry.Created)
	assert.Equal(t, taskID, taskRetry.TaskRun.ID)
	assert.Equal(t, "task", taskRetry.TaskRun.Name, "the existing row wins over the retry payload")

	taskRunning, err := store.UpdateTaskRunStatus(ctx, UpdateTaskRunStatusParams{
		WorkspaceID: ws, TaskRunID: taskID,
		From: TaskStatusPending, To: TaskStatusRunning,
	})
	require.NoError(t, err)
	assert.True(t, taskRunning.Applied)
	require.NotNil(t, taskRunning.TaskRun.StartedAt)
	assert.Nil(t, taskRunning.TaskRun.CompletedAt)

	taskDone, err := store.UpdateTaskRunStatus(ctx, UpdateTaskRunStatusParams{
		WorkspaceID: ws, TaskRunID: taskID,
		From: TaskStatusRunning, To: TaskStatusCompleted,
	})
	require.NoError(t, err)
	assert.True(t, taskDone.Applied)
	require.NotNil(t, taskDone.TaskRun.CompletedAt)

	// Replay of the same transition is idempotent (Applied == false).
	taskReplay, err := store.UpdateTaskRunStatus(ctx, UpdateTaskRunStatusParams{
		WorkspaceID: ws, TaskRunID: taskID,
		From: TaskStatusRunning, To: TaskStatusCompleted,
	})
	require.NoError(t, err)
	assert.False(t, taskReplay.Applied)

	// Any other from-status is a conflict and changes nothing.
	_, err = store.UpdateTaskRunStatus(ctx, UpdateTaskRunStatusParams{
		WorkspaceID: ws, TaskRunID: taskID,
		From: TaskStatusPending, To: TaskStatusRunning,
	})
	assert.ErrorIs(t, err, ErrConflict)

	// A failed transition from running stamps completed_at too.
	failedID := uuid.New()
	_, err = store.CreateTaskRun(ctx, CreateTaskRunParams{
		WorkspaceID: ws, TaskRunID: failedID, StageRunID: stage1.StageRun.ID,
		Name: "failed-task", AgentID: agentID,
	})
	require.NoError(t, err)
	_, err = store.UpdateTaskRunStatus(ctx, UpdateTaskRunStatusParams{
		WorkspaceID: ws, TaskRunID: failedID,
		From: TaskStatusPending, To: TaskStatusRunning,
	})
	require.NoError(t, err)
	taskFailed, err := store.UpdateTaskRunStatus(ctx, UpdateTaskRunStatusParams{
		WorkspaceID: ws, TaskRunID: failedID,
		From: TaskStatusRunning, To: TaskStatusFailed,
	})
	require.NoError(t, err)
	assert.Equal(t, TaskStatusFailed, taskFailed.TaskRun.Status)
	require.NotNil(t, taskFailed.TaskRun.CompletedAt)

	// A missing agent violates the NOT NULL FK: the guarded insert fails.
	_, err = store.CreateTaskRun(ctx, CreateTaskRunParams{
		WorkspaceID: ws, TaskRunID: uuid.New(), StageRunID: stage1.StageRun.ID,
		Name: "orphan", AgentID: uuid.New(),
	})
	require.Error(t, err, "an unresolvable agent FK must fail the insert")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "23503", pgErr.Code, "the insert must fail on the foreign key violation")

	// A missing row is reported as not found, not as a conflict.
	_, err = store.UpdateTaskRunStatus(ctx, UpdateTaskRunStatusParams{
		WorkspaceID: ws, TaskRunID: uuid.New(),
		From: TaskStatusPending, To: TaskStatusRunning,
	})
	assert.True(t, errors.Is(err, ErrNotFound), "error = %v", err)
}

// TestPostgresStoreRunTerminalOutcome covers the #190 outcome values: the store
// accepts 'succeeded' and 'failed' from RunWorkflow, never touches runs.status,
// and keeps the first writer wins guard for every terminal value. Skipped when
// Docker is unavailable.
func TestPostgresStoreRunTerminalOutcome(t *testing.T) {
	pool := startRunsPostgres(t, "runs_outcome_test")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	store := NewPostgresStore(pool)
	ws := uuid.New()
	seedWorkspace(t, ctx, pool, ws, "runs-outcome")

	newRun := func(t *testing.T, key string) uuid.UUID {
		t.Helper()
		res, err := store.CreateRun(ctx, CreateRunParams{
			WorkspaceID: ws, IdempotencyKey: key, Name: "Run " + key,
		})
		require.NoError(t, err)
		require.Equal(t, OutcomeRunning, res.Run.Outcome)
		return res.Run.ID
	}

	// ── succeeded ─────────────────────────────────────────────
	succeededID := newRun(t, "command-succeeded")
	succeeded, err := store.UpdateRunOutcome(ctx, UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: succeededID, Outcome: OutcomeSucceeded,
	})
	require.NoError(t, err)
	require.True(t, succeeded.Applied)
	assert.Equal(t, OutcomeSucceeded, succeeded.Outcome)

	afterSucceeded, err := store.GetRun(ctx, ws, succeededID)
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, afterSucceeded.Outcome)
	assert.Equal(t, RunStatusIdea, afterSucceeded.Status,
		"the outcome write must not change the SDLC status (ADR-027 point 1)")

	// A replay of the same terminal outcome is idempotent.
	replay, err := store.UpdateRunOutcome(ctx, UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: succeededID, Outcome: OutcomeSucceeded,
	})
	require.NoError(t, err)
	assert.False(t, replay.Applied)
	assert.Equal(t, OutcomeSucceeded, replay.Outcome)

	// First writer wins: a later cancel must not overwrite 'succeeded'.
	cancelled, err := store.UpdateRunOutcome(ctx, UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: succeededID, Outcome: OutcomeCancelled,
	})
	require.NoError(t, err)
	assert.False(t, cancelled.Applied)
	assert.Equal(t, OutcomeSucceeded, cancelled.Outcome)

	// ── failed ────────────────────────────────────────────────
	failedID := newRun(t, "command-failed")
	// Move the run away from the initial status first, so the assertion below
	// proves the outcome write leaves a non-default status alone as well.
	_, err = store.UpdateRunStatus(ctx, UpdateRunStatusParams{
		WorkspaceID: ws, RunID: failedID, From: RunStatusIdea, To: RunStatusResearch,
	})
	require.NoError(t, err)

	failed, err := store.UpdateRunOutcome(ctx, UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: failedID, Outcome: OutcomeFailed,
	})
	require.NoError(t, err)
	require.True(t, failed.Applied)
	assert.Equal(t, OutcomeFailed, failed.Outcome)

	afterFailed, err := store.GetRun(ctx, ws, failedID)
	require.NoError(t, err)
	assert.Equal(t, OutcomeFailed, afterFailed.Outcome)
	assert.Equal(t, RunStatusResearch, afterFailed.Status,
		"the outcome write must not change the SDLC status (ADR-027 point 1)")

	// A later success must not overwrite a failed run.
	overwritten, err := store.UpdateRunOutcome(ctx, UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: failedID, Outcome: OutcomeSucceeded,
	})
	require.NoError(t, err)
	assert.False(t, overwritten.Applied)
	assert.Equal(t, OutcomeFailed, overwritten.Outcome,
		"a terminal outcome must not be overwritten (first writer wins)")
}

// TestPostgresStoreCleanupRun pins the #212 Part 6 cleanup at the DB level:
// open stage/task rows close, terminal rows stay immutable, a replay is a no-op.
func TestPostgresStoreCleanupRun(t *testing.T) {
	pool := startRunsPostgres(t, "runs_cleanup_test")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	store := NewPostgresStore(pool)
	ws, runID := uuid.New(), uuid.New()
	seedWorkspace(t, ctx, pool, ws, "cleanup")
	agentID := seedAgent(t, ctx, pool, ws)
	stageIDs, taskIDs := [3]uuid.UUID{uuid.New(), uuid.New(), uuid.New()}, [3]uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO runs (id, workspace_id, name, status, outcome) VALUES ($1, $2, 'cleanup', 'research', 'running')`, runID, ws)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
		INSERT INTO stage_runs (id, run_id, workspace_id, name, status)
		SELECT id, $2, $3, 'stage', status FROM unnest($1::uuid[], $4::text[]) AS t(id, status)`,
		stageIDs[:], runID, ws, []string{"pending", "running", "approved"})
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
		INSERT INTO task_runs (id, stage_run_id, workspace_id, name, agent_id, status)
		SELECT id, stage_id, $2, 'task', $3, status FROM unnest($1::uuid[], $4::uuid[], $5::text[]) AS t(id, stage_id, status)`,
		taskIDs[:], ws, agentID, stageIDs[:], []string{"pending", "running", "completed"})
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	res, err := store.CleanupRun(ctx, CleanupRunParams{
		WorkspaceID: ws, RunID: runID, StageStatus: StageStatusCancelled, TaskStatus: TaskStatusCancelled,
	})
	require.NoError(t, err)
	assert.Equal(t, CleanupRunResult{StageRuns: 2, TaskRuns: 2}, res, "pending and running rows are closed")
	replay, err := store.CleanupRun(ctx, CleanupRunParams{
		WorkspaceID: ws, RunID: runID, StageStatus: StageStatusFailed, TaskStatus: TaskStatusFailed,
	})
	require.NoError(t, err)
	assert.Equal(t, CleanupRunResult{}, replay, "a replay is a no-op")

	assert.Equal(t, "cancelled", rowStatus(t, ctx, pool, ws, "stage_runs", stageIDs[0]))
	assert.Equal(t, "approved", rowStatus(t, ctx, pool, ws, "stage_runs", stageIDs[2]))
	assert.Equal(t, "cancelled", rowStatus(t, ctx, pool, ws, "task_runs", taskIDs[0]))
	assert.Equal(t, "completed", rowStatus(t, ctx, pool, ws, "task_runs", taskIDs[2]))
}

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

func seedWorkspace(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ws uuid.UUID, name string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO workspaces (id, name, owner_id) VALUES ($1, $2, 'human:test')`, ws, name)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}

// setRunOutcome forces runs.outcome directly so a test can simulate a run whose
// outcome was already terminal before the write under test (the store guard
// refuses every later write, including a terminal-to-terminal overwrite).
func setRunOutcome(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ws, runID uuid.UUID, outcome RunOutcome) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE runs SET outcome = $2 WHERE id = $1`, runID, string(outcome))
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}

func seedAgent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ws uuid.UUID) uuid.UUID {
	t.Helper()
	squadID, profileID, agentID := uuid.New(), uuid.New(), uuid.New()

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO squads (id, workspace_id, name) VALUES ($1, $2, 'squad')`, squadID, ws)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
		INSERT INTO model_profiles (id, workspace_id, name, provider, model_name, capability)
		VALUES ($1, $2, 'profile', 'test', 'test-model', 'code-fast')`, profileID, ws)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
		INSERT INTO agents (id, squad_id, workspace_id, name, role_version, model_profile_id)
		VALUES ($1, $2, $3, 'agent', 'v1', $4)`, agentID, squadID, ws, profileID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	return agentID
}

// startRunsPostgres starts a PostgreSQL container, applies migrations 0001,
// 0002, 0019 and 0020, and returns the connection pool.
//
// Docker availability is the only permitted skip reason, and never on CI: a
// container that cannot start in CI fails the build instead of silently
// dropping integration coverage to zero.
func startRunsPostgres(t *testing.T, dbName string) *pgxpool.Pool {
	t.Helper()

	if output, err := exec.CommandContext(t.Context(), "docker", "info").CombinedOutput(); err != nil {
		if ci := os.Getenv("CI"); ci != "" && ci != "false" {
			t.Fatalf("Docker required for integration test: %s", strings.TrimSpace(string(output)))
		}
		t.Skipf("Docker unavailable; skipping: %s", strings.TrimSpace(string(output)))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	container, err := postgrescontainer.Run(ctx, "pgvector/pgvector:pg18",
		postgrescontainer.WithDatabase(dbName),
		postgrescontainer.WithUsername(dbName),
		postgrescontainer.WithPassword(dbName),
		postgrescontainer.BasicWaitStrategies(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(ctx) })

	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	for _, name := range []string{
		"0001_init_squads_and_agents.up.sql",
		"0002_init_tasks_and_sdlc.up.sql",
		"0019_runs_outcome_and_specs_snapshot.up.sql",
		"0020_stage_runs_cancelled_failed.up.sql",
	} {
		contents, err := os.ReadFile(filepath.Join(repoRoot(t), "migrations", "postgres", name))
		require.NoError(t, err, "read migration %s", name)
		if _, err := pool.Exec(ctx, string(contents)); err != nil {
			t.Fatalf("apply migration %s: %v", name, err)
		}
	}
	return pool
}

// repoRoot walks up the directory tree to find the repository root.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "migrations", "postgres", "0001_init_squads_and_agents.up.sql")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root")
		}
		dir = parent
	}
}
