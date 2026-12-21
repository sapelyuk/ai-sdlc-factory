package runs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The store talks to PostgreSQL through a small pool interface, so the SQL
// paths (tenant context, guarded update, replay/conflict resolution, scanning)
// are covered without a Docker daemon. The testcontainers test still guards the
// real schema and the 0-row semantics.

type fakePool struct {
	tx       pgx.Tx
	beginErr error
}

func (f *fakePool) Begin(context.Context) (pgx.Tx, error) {
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	return f.tx, nil
}

func (f *fakePool) QueryRow(context.Context, string, ...any) pgx.Row {
	return fakeRow{err: errors.New("unexpected pool query")}
}

type fakeTx struct {
	setConfigErr error
	execErr      error
	// execTags are returned by successive non-set_config Exec calls. The last
	// tag is reused when the slice runs out.
	execTags   []string
	rows       []pgx.Row
	rowIndex   int
	committed  bool
	rolledBack bool
	execSQL    []string
}

func (f *fakeTx) Begin(context.Context) (pgx.Tx, error) { return f, nil }
func (f *fakeTx) Commit(context.Context) error          { f.committed = true; return nil }
func (f *fakeTx) Rollback(context.Context) error        { f.rolledBack = true; return nil }
func (f *fakeTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (f *fakeTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return &fakeBatchResults{} }
func (f *fakeTx) LargeObjects() pgx.LargeObjects                         { return pgx.LargeObjects{} }
func (f *fakeTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (f *fakeTx) Conn() *pgx.Conn { return nil }

func (f *fakeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "set_config") {
		if f.setConfigErr != nil {
			return pgconn.CommandTag{}, f.setConfigErr
		}
		return pgconn.NewCommandTag("SELECT 1"), nil
	}
	f.execSQL = append(f.execSQL, sql)
	if f.execErr != nil {
		return pgconn.CommandTag{}, f.execErr
	}
	tag := "UPDATE 1"
	if len(f.execTags) > 0 {
		tag = f.execTags[0]
		if len(f.execTags) > 1 {
			f.execTags = f.execTags[1:]
		}
	}
	return pgconn.NewCommandTag(tag), nil
}

func (f *fakeTx) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return &fakeRows{}, nil
}

func (f *fakeTx) QueryRow(context.Context, string, ...any) pgx.Row {
	if f.rowIndex >= len(f.rows) {
		return fakeRow{err: errors.New("no row configured")}
	}
	row := f.rows[f.rowIndex]
	f.rowIndex++
	return row
}

type fakeRow struct {
	values []any
	err    error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		if i >= len(r.values) || r.values[i] == nil {
			continue
		}
		value := r.values[i]
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = value.(uuid.UUID)
		case *string:
			*d = value.(string)
		case *int:
			*d = value.(int)
		case *float64:
			*d = value.(float64)
		case *time.Time:
			*d = value.(time.Time)
		case **time.Time:
			at := value.(time.Time)
			*d = &at
		case *[]byte:
			*d = value.([]byte)
		default:
			return fmt.Errorf("fakeRow: unsupported destination %T", dest[i])
		}
	}
	return nil
}

type fakeRows struct{}

func (f *fakeRows) Close()                                       {}
func (f *fakeRows) Err() error                                   { return nil }
func (f *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (f *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (f *fakeRows) Next() bool                                   { return false }
func (f *fakeRows) Scan(...any) error                            { return errors.New("no rows") }
func (f *fakeRows) Values() ([]any, error)                       { return nil, nil }
func (f *fakeRows) RawValues() [][]byte                          { return nil }
func (f *fakeRows) Conn() *pgx.Conn                              { return nil }
func (f *fakeRows) TypeMap() *pgtype.Map                         { return nil }

type fakeBatchResults struct{}

func (f *fakeBatchResults) Close() error                     { return nil }
func (f *fakeBatchResults) Query() (pgx.Rows, error)         { return &fakeRows{}, nil }
func (f *fakeBatchResults) QueryRow() pgx.Row                { return fakeRow{} }
func (f *fakeBatchResults) Exec() (pgconn.CommandTag, error) { return pgconn.CommandTag{}, nil }

type commitFailTx struct{ fakeTx }

func (c *commitFailTx) Commit(context.Context) error { return errors.New("connection lost") }

func runRowValues(id, workspaceID uuid.UUID) []any {
	now := time.Now().UTC()
	return []any{
		id, workspaceID, "run", "", "", "", "idea", "running", "", nil, now, now,
	}
}

func stageRowValues(id, runID, workspaceID uuid.UUID) []any {
	now := time.Now().UTC()
	return []any{
		id, runID, workspaceID, "Research", 1, "pending", nil, nil, now, now,
	}
}

func taskRowValues(id, stageRunID, workspaceID, agentID uuid.UUID) []any {
	now := time.Now().UTC()
	return []any{
		id, stageRunID, workspaceID, "task", agentID, "pending", "", "",
		0, 0.0, nil, nil, now, now,
	}
}

// ── CreateRun ──────────────────────────────────────────────

func TestCreateRun_InsertsNewRun(t *testing.T) {
	ws := uuid.New()
	id := RunID(ws, "command-1")
	tx := &fakeTx{execTags: []string{"INSERT 0 1"}, rows: []pgx.Row{fakeRow{values: runRowValues(id, ws)}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.CreateRun(context.Background(), CreateRunParams{
		WorkspaceID: ws, IdempotencyKey: "command-1", Name: "run",
	})
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.Equal(t, id, res.Run.ID)
	assert.Equal(t, RunStatusIdea, res.Run.Status)
	assert.Equal(t, OutcomeRunning, res.Run.Outcome)
	assert.True(t, tx.committed)
}

func TestCreateRun_RepeatedKeyReturnsExistingRow(t *testing.T) {
	ws := uuid.New()
	id := RunID(ws, "command-1")
	tx := &fakeTx{execTags: []string{"INSERT 0 0"}, rows: []pgx.Row{fakeRow{values: runRowValues(id, ws)}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.CreateRun(context.Background(), CreateRunParams{
		WorkspaceID: ws, IdempotencyKey: "command-1", Name: "run",
	})
	require.NoError(t, err)
	assert.False(t, res.Created, "a repeated idempotency key must not insert a duplicate")
	assert.Equal(t, id, res.Run.ID)
}

func TestCreateRun_RejectsInvalidParamsBeforeTouchingThePool(t *testing.T) {
	store := NewPostgresStore(nil)
	_, err := store.CreateRun(context.Background(), CreateRunParams{})
	assert.ErrorIs(t, err, ErrInvalidParams,
		"invalid params must be reported before the nil pool guard")
}

func TestCreateRun_RequiresPool(t *testing.T) {
	_, err := NewPostgresStore(nil).CreateRun(context.Background(), CreateRunParams{
		WorkspaceID: uuid.New(), IdempotencyKey: "cmd", Name: "run",
	})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInvalidParams)
}

func TestCreateRun_ExecError(t *testing.T) {
	tx := &fakeTx{execErr: errors.New("deadlock")}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	_, err := store.CreateRun(context.Background(), CreateRunParams{
		WorkspaceID: uuid.New(), IdempotencyKey: "cmd", Name: "run",
	})
	require.Error(t, err)
	assert.True(t, tx.rolledBack)
}

func TestCreateRun_SelectNoRows(t *testing.T) {
	ws := uuid.New()
	tx := &fakeTx{execTags: []string{"INSERT 0 1"}, rows: []pgx.Row{fakeRow{err: pgx.ErrNoRows}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	_, err := store.CreateRun(context.Background(), CreateRunParams{
		WorkspaceID: ws, IdempotencyKey: "cmd", Name: "run",
	})
	assert.ErrorIs(t, err, ErrNotFound)
}

// ── GetRun ─────────────────────────────────────────────────

func TestGetRun_HappyPath(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	tx := &fakeTx{rows: []pgx.Row{fakeRow{values: runRowValues(id, ws)}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	run, err := store.GetRun(context.Background(), ws, id)
	require.NoError(t, err)
	assert.Equal(t, id, run.ID)
	assert.True(t, tx.committed)
}

func TestGetRun_NotFound(t *testing.T) {
	tx := &fakeTx{rows: []pgx.Row{fakeRow{err: pgx.ErrNoRows}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	_, err := store.GetRun(context.Background(), uuid.New(), uuid.New())
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestGetRun_InvalidIDs(t *testing.T) {
	store := NewPostgresStore(nil)
	_, err := store.GetRun(context.Background(), uuid.Nil, uuid.New())
	assert.ErrorIs(t, err, ErrInvalidParams)
	_, err = store.GetRun(context.Background(), uuid.New(), uuid.Nil)
	assert.ErrorIs(t, err, ErrInvalidParams)
}

// ── UpdateRunStatus ────────────────────────────────────────

func TestUpdateRunStatus_Applied(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	row := runRowValues(id, ws)
	row[6] = "research"
	tx := &fakeTx{execTags: []string{"UPDATE 1"}, rows: []pgx.Row{fakeRow{values: row}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateRunStatus(context.Background(), UpdateRunStatusParams{
		WorkspaceID: ws, RunID: id, From: RunStatusIdea, To: RunStatusResearch,
	})
	require.NoError(t, err)
	assert.True(t, res.Applied)
	assert.Equal(t, RunStatusResearch, res.Run.Status)
	assert.Contains(t, tx.execSQL[0], "WHERE id = $1 AND status = $3",
		"the status update must be guarded by the expected current status")
}

func TestUpdateRunStatus_ConflictOnForeignFromStatus(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	tx := &fakeTx{
		execTags: []string{"UPDATE 0"},
		rows:     []pgx.Row{fakeRow{values: []any{"design"}}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateRunStatus(context.Background(), UpdateRunStatusParams{
		WorkspaceID: ws, RunID: id, From: RunStatusIdea, To: RunStatusResearch,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrConflict)

	var conflict *ConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Equal(t, "design", conflict.Current)
	assert.Equal(t, id, conflict.ID)
	assert.False(t, res.Applied)
	assert.True(t, tx.rolledBack, "a conflict must not commit anything")
}

func TestUpdateRunStatus_ReplayOfTheSameTransition(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	row := runRowValues(id, ws)
	row[6] = "research"
	tx := &fakeTx{
		execTags: []string{"UPDATE 0"},
		rows: []pgx.Row{
			fakeRow{values: []any{"research"}},
			fakeRow{values: row},
		},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateRunStatus(context.Background(), UpdateRunStatusParams{
		WorkspaceID: ws, RunID: id, From: RunStatusIdea, To: RunStatusResearch,
	})
	require.NoError(t, err, "a retried activity must not fail when the transition is already applied")
	assert.False(t, res.Applied)
	assert.Equal(t, RunStatusResearch, res.Run.Status)
}

func TestUpdateRunStatus_NotFound(t *testing.T) {
	tx := &fakeTx{
		execTags: []string{"UPDATE 0"},
		rows:     []pgx.Row{fakeRow{err: pgx.ErrNoRows}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	_, err := store.UpdateRunStatus(context.Background(), UpdateRunStatusParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(), From: RunStatusIdea, To: RunStatusResearch,
	})
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestUpdateRunStatus_InvalidTransition(t *testing.T) {
	store := NewPostgresStore(nil)
	_, err := store.UpdateRunStatus(context.Background(), UpdateRunStatusParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(), From: "done", To: RunStatusResearch,
	})
	assert.ErrorIs(t, err, ErrInvalidParams)

	_, err = store.UpdateRunStatus(context.Background(), UpdateRunStatusParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(), From: RunStatusIdea, To: "done",
	})
	assert.ErrorIs(t, err, ErrInvalidParams)
}

func TestUpdateRunStatus_ExecError(t *testing.T) {
	tx := &fakeTx{execErr: errors.New("deadlock")}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	_, err := store.UpdateRunStatus(context.Background(), UpdateRunStatusParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(), From: RunStatusIdea, To: RunStatusResearch,
	})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrConflict)
}

// ── UpdateRunOutcome ───────────────────────────────────────

func TestUpdateRunOutcome_Applied(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	tx := &fakeTx{execTags: []string{"UPDATE 1"}, rows: []pgx.Row{fakeRow{values: []any{"cancelled"}}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateRunOutcome(context.Background(), UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: id, Outcome: OutcomeCancelled,
	})
	require.NoError(t, err)
	assert.True(t, res.Applied)
	assert.Equal(t, OutcomeCancelled, res.Outcome)
	assert.True(t, tx.committed)

	// The SQL writes only the outcome column; the SDLC state column is never
	// referenced (ADR-027 point 1, ADR-028 §5).
	require.Len(t, tx.execSQL, 1)
	sql := tx.execSQL[0]
	assert.Contains(t, sql, "SET outcome")
	assert.NotContains(t, sql, "status", "the outcome write must never touch the SDLC state column")
	assert.Contains(t, sql, "WHERE id = $1")
}

func TestUpdateRunOutcome_AlreadyClosedNotOverwritten(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	tx := &fakeTx{execTags: []string{"UPDATE 0"}, rows: []pgx.Row{fakeRow{values: []any{"succeeded"}}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateRunOutcome(context.Background(), UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: id, Outcome: OutcomeCancelled,
	})
	require.NoError(t, err, "a cancel of an already-closed run must not fail")
	assert.False(t, res.Applied)
	assert.Equal(t, OutcomeSucceeded, res.Outcome, "a terminal outcome must not be overwritten")
}

func TestUpdateRunOutcome_ReplayIdempotent(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	tx := &fakeTx{execTags: []string{"UPDATE 0"}, rows: []pgx.Row{fakeRow{values: []any{"cancelled"}}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateRunOutcome(context.Background(), UpdateRunOutcomeParams{
		WorkspaceID: ws, RunID: id, Outcome: OutcomeCancelled,
	})
	require.NoError(t, err)
	assert.False(t, res.Applied)
	assert.Equal(t, OutcomeCancelled, res.Outcome)
}

func TestUpdateRunOutcome_NotFound(t *testing.T) {
	tx := &fakeTx{execTags: []string{"UPDATE 0"}, rows: []pgx.Row{fakeRow{err: pgx.ErrNoRows}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	_, err := store.UpdateRunOutcome(context.Background(), UpdateRunOutcomeParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(), Outcome: OutcomeCancelled,
	})
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestUpdateRunOutcome_Invalid(t *testing.T) {
	store := NewPostgresStore(nil)

	_, err := store.UpdateRunOutcome(context.Background(), UpdateRunOutcomeParams{
		WorkspaceID: uuid.Nil, RunID: uuid.New(), Outcome: OutcomeCancelled,
	})
	assert.ErrorIs(t, err, ErrInvalidParams)

	_, err = store.UpdateRunOutcome(context.Background(), UpdateRunOutcomeParams{
		WorkspaceID: uuid.New(), RunID: uuid.Nil, Outcome: OutcomeCancelled,
	})
	assert.ErrorIs(t, err, ErrInvalidParams)

	_, err = store.UpdateRunOutcome(context.Background(), UpdateRunOutcomeParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(), Outcome: "done",
	})
	assert.ErrorIs(t, err, ErrInvalidParams)
}

func TestUpdateRunOutcome_ExecError(t *testing.T) {
	tx := &fakeTx{execErr: errors.New("deadlock")}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	_, err := store.UpdateRunOutcome(context.Background(), UpdateRunOutcomeParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(), Outcome: OutcomeCancelled,
	})
	require.Error(t, err)
	assert.True(t, tx.rolledBack)
}

// ── CreateStageRun ─────────────────────────────────────────

func TestCreateStageRun_InsertsPendingStage(t *testing.T) {
	ws, runID := uuid.New(), uuid.New()
	id := StageRunID(runID, "research:1")
	tx := &fakeTx{
		execTags: []string{"INSERT 0 1"},
		rows:     []pgx.Row{fakeRow{values: stageRowValues(id, runID, ws)}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.CreateStageRun(context.Background(), CreateStageRunParams{
		WorkspaceID: ws, RunID: runID, IdempotencyKey: "research:1",
		Name: "Research", StageOrder: 1,
	})
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.Equal(t, id, res.StageRun.ID)
	assert.Equal(t, StageStatusPending, res.StageRun.Status)
}

func TestCreateStageRun_RepeatedKeyReturnsExistingRow(t *testing.T) {
	ws, runID := uuid.New(), uuid.New()
	id := StageRunID(runID, "research:1")
	tx := &fakeTx{
		execTags: []string{"INSERT 0 0"},
		rows:     []pgx.Row{fakeRow{values: stageRowValues(id, runID, ws)}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.CreateStageRun(context.Background(), CreateStageRunParams{
		WorkspaceID: ws, RunID: runID, IdempotencyKey: "research:1",
		Name: "Research", StageOrder: 1,
	})
	require.NoError(t, err)
	assert.False(t, res.Created)
}

func TestCreateStageRun_Invalid(t *testing.T) {
	store := NewPostgresStore(nil)
	_, err := store.CreateStageRun(context.Background(), CreateStageRunParams{})
	assert.ErrorIs(t, err, ErrInvalidParams)
}

func TestCreateStageRun_ExecError(t *testing.T) {
	tx := &fakeTx{execErr: errors.New("foreign key violation")}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	_, err := store.CreateStageRun(context.Background(), CreateStageRunParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(), IdempotencyKey: "k", Name: "Research",
	})
	require.Error(t, err)
}

// ── UpdateStageRunStatus ───────────────────────────────────

func TestUpdateStageRunStatus_Applied(t *testing.T) {
	ws, runID, id := uuid.New(), uuid.New(), uuid.New()
	row := stageRowValues(id, runID, ws)
	row[5] = "running"
	tx := &fakeTx{execTags: []string{"UPDATE 1"}, rows: []pgx.Row{fakeRow{values: row}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateStageRunStatus(context.Background(), UpdateStageRunStatusParams{
		WorkspaceID: ws, StageRunID: id, From: StageStatusPending, To: StageStatusRunning,
	})
	require.NoError(t, err)
	assert.True(t, res.Applied)
	assert.Equal(t, StageStatusRunning, res.StageRun.Status)
	assert.Contains(t, tx.execSQL[0], "started_at")
}

func TestUpdateStageRunStatus_Conflict(t *testing.T) {
	tx := &fakeTx{
		execTags: []string{"UPDATE 0"},
		rows:     []pgx.Row{fakeRow{values: []any{"approved"}}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	_, err := store.UpdateStageRunStatus(context.Background(), UpdateStageRunStatusParams{
		WorkspaceID: uuid.New(), StageRunID: uuid.New(),
		From: StageStatusPending, To: StageStatusRunning,
	})
	assert.ErrorIs(t, err, ErrConflict)
}

func TestUpdateStageRunStatus_Replay(t *testing.T) {
	ws, runID, id := uuid.New(), uuid.New(), uuid.New()
	row := stageRowValues(id, runID, ws)
	row[5] = "running"
	tx := &fakeTx{
		execTags: []string{"UPDATE 0"},
		rows: []pgx.Row{
			fakeRow{values: []any{"running"}},
			fakeRow{values: row},
		},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateStageRunStatus(context.Background(), UpdateStageRunStatusParams{
		WorkspaceID: ws, StageRunID: id, From: StageStatusPending, To: StageStatusRunning,
	})
	require.NoError(t, err)
	assert.False(t, res.Applied)
}

func TestUpdateStageRunStatus_StampsCompletedAtForCancelledAndFailed(t *testing.T) {
	for _, to := range []StageStatus{StageStatusCancelled, StageStatusFailed} {
		t.Run(string(to), func(t *testing.T) {
			ws, runID, id := uuid.New(), uuid.New(), uuid.New()
			row := stageRowValues(id, runID, ws)
			row[5] = string(to)
			tx := &fakeTx{execTags: []string{"UPDATE 1"}, rows: []pgx.Row{fakeRow{values: row}}}
			store := &PostgresStore{pool: &fakePool{tx: tx}}

			res, err := store.UpdateStageRunStatus(context.Background(), UpdateStageRunStatusParams{
				WorkspaceID: ws, StageRunID: id, From: StageStatusRunning, To: to,
			})
			require.NoError(t, err)
			assert.True(t, res.Applied)
			assert.Equal(t, to, res.StageRun.Status)
			require.Len(t, tx.execSQL, 1)
			assert.Contains(t, tx.execSQL[0], "'cancelled', 'failed'",
				"cancelled and failed must stamp completed_at")
		})
	}
}

func TestUpdateStageRunStatus_NotFoundAndInvalid(t *testing.T) {
	tx := &fakeTx{
		execTags: []string{"UPDATE 0"},
		rows:     []pgx.Row{fakeRow{err: pgx.ErrNoRows}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	_, err := store.UpdateStageRunStatus(context.Background(), UpdateStageRunStatusParams{
		WorkspaceID: uuid.New(), StageRunID: uuid.New(),
		From: StageStatusPending, To: StageStatusRunning,
	})
	assert.ErrorIs(t, err, ErrNotFound)

	_, err = store.UpdateStageRunStatus(context.Background(), UpdateStageRunStatusParams{
		WorkspaceID: uuid.New(), StageRunID: uuid.New(), From: "idea", To: StageStatusRunning,
	})
	assert.ErrorIs(t, err, ErrInvalidParams)
}

// ── CreateTaskRun ──────────────────────────────────────────

func TestCreateTaskRun_InsertsPendingTask(t *testing.T) {
	ws, stageID, taskID, agentID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tx := &fakeTx{
		execTags: []string{"INSERT 0 1"},
		rows:     []pgx.Row{fakeRow{values: taskRowValues(taskID, stageID, ws, agentID)}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.CreateTaskRun(context.Background(), CreateTaskRunParams{
		WorkspaceID: ws, TaskRunID: taskID, StageRunID: stageID, Name: "task", AgentID: agentID,
	})
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.Equal(t, taskID, res.TaskRun.ID)
	assert.Equal(t, TaskStatusPending, res.TaskRun.Status)
	assert.True(t, tx.committed)
	require.Len(t, tx.execSQL, 1)
	assert.Contains(t, tx.execSQL[0], "INSERT INTO task_runs")
	assert.Contains(t, tx.execSQL[0], "ON CONFLICT (id) DO NOTHING",
		"the create must be guarded by the deterministic primary key")
}

func TestCreateTaskRun_RepeatedIDReturnsExistingRow(t *testing.T) {
	ws, stageID, taskID, agentID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	row := taskRowValues(taskID, stageID, ws, agentID)
	row[5] = "completed"
	tx := &fakeTx{
		execTags: []string{"INSERT 0 0"},
		rows:     []pgx.Row{fakeRow{values: row}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.CreateTaskRun(context.Background(), CreateTaskRunParams{
		WorkspaceID: ws, TaskRunID: taskID, StageRunID: stageID, Name: "task", AgentID: agentID,
	})
	require.NoError(t, err)
	assert.False(t, res.Created, "a repeated deterministic ID must not insert a duplicate")
	assert.Equal(t, TaskStatusCompleted, res.TaskRun.Status,
		"the existing row is returned unchanged")
}

func TestCreateTaskRun_RejectsInvalidParamsBeforeTouchingThePool(t *testing.T) {
	store := NewPostgresStore(nil)
	valid := CreateTaskRunParams{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(), StageRunID: uuid.New(),
		Name: "task", AgentID: uuid.New(),
	}
	tests := []struct {
		name   string
		mutate func(*CreateTaskRunParams)
	}{
		{name: "workspace", mutate: func(p *CreateTaskRunParams) { p.WorkspaceID = uuid.Nil }},
		{name: "task run", mutate: func(p *CreateTaskRunParams) { p.TaskRunID = uuid.Nil }},
		{name: "stage run", mutate: func(p *CreateTaskRunParams) { p.StageRunID = uuid.Nil }},
		{name: "agent", mutate: func(p *CreateTaskRunParams) { p.AgentID = uuid.Nil }},
		{name: "name", mutate: func(p *CreateTaskRunParams) { p.Name = " " }},
		{name: "name too long", mutate: func(p *CreateTaskRunParams) { p.Name = strings.Repeat("x", 257) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			params := valid
			test.mutate(&params)
			_, err := store.CreateTaskRun(context.Background(), params)
			assert.ErrorIs(t, err, ErrInvalidParams,
				"invalid params must be reported before the nil pool guard")
		})
	}
}

func TestCreateTaskRun_RequiresPool(t *testing.T) {
	_, err := NewPostgresStore(nil).CreateTaskRun(context.Background(), CreateTaskRunParams{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(), StageRunID: uuid.New(),
		Name: "task", AgentID: uuid.New(),
	})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInvalidParams)
}

func TestCreateTaskRun_ExecError(t *testing.T) {
	tx := &fakeTx{execErr: errors.New("foreign key violation")}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	_, err := store.CreateTaskRun(context.Background(), CreateTaskRunParams{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(), StageRunID: uuid.New(),
		Name: "task", AgentID: uuid.New(),
	})
	require.Error(t, err)
	assert.True(t, tx.rolledBack)
}

func TestCreateTaskRun_SelectNoRows(t *testing.T) {
	tx := &fakeTx{
		execTags: []string{"INSERT 0 0"},
		rows:     []pgx.Row{fakeRow{err: pgx.ErrNoRows}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	_, err := store.CreateTaskRun(context.Background(), CreateTaskRunParams{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(), StageRunID: uuid.New(),
		Name: "task", AgentID: uuid.New(),
	})
	assert.ErrorIs(t, err, ErrNotFound)
}

// ── UpdateTaskRunStatus ────────────────────────────────────

func TestUpdateTaskRunStatus_Applied(t *testing.T) {
	ws, stageID, id, agentID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	row := taskRowValues(id, stageID, ws, agentID)
	row[5] = "running"
	tx := &fakeTx{execTags: []string{"UPDATE 1"}, rows: []pgx.Row{fakeRow{values: row}}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateTaskRunStatus(context.Background(), UpdateTaskRunStatusParams{
		WorkspaceID: ws, TaskRunID: id, From: TaskStatusPending, To: TaskStatusRunning,
	})
	require.NoError(t, err)
	assert.True(t, res.Applied)
	assert.Equal(t, TaskStatusRunning, res.TaskRun.Status)
	assert.Contains(t, tx.execSQL[0], "task_runs")
}

func TestUpdateTaskRunStatus_Conflict(t *testing.T) {
	tx := &fakeTx{
		execTags: []string{"UPDATE 0"},
		rows:     []pgx.Row{fakeRow{values: []any{"completed"}}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	_, err := store.UpdateTaskRunStatus(context.Background(), UpdateTaskRunStatusParams{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(),
		From: TaskStatusPending, To: TaskStatusRunning,
	})
	assert.ErrorIs(t, err, ErrConflict)
}

func TestUpdateTaskRunStatus_Replay(t *testing.T) {
	ws, stageID, id, agentID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	row := taskRowValues(id, stageID, ws, agentID)
	row[5] = "running"
	tx := &fakeTx{
		execTags: []string{"UPDATE 0"},
		rows: []pgx.Row{
			fakeRow{values: []any{"running"}},
			fakeRow{values: row},
		},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}

	res, err := store.UpdateTaskRunStatus(context.Background(), UpdateTaskRunStatusParams{
		WorkspaceID: ws, TaskRunID: id, From: TaskStatusPending, To: TaskStatusRunning,
	})
	require.NoError(t, err)
	assert.False(t, res.Applied)
}

func TestUpdateTaskRunStatus_NotFoundAndInvalid(t *testing.T) {
	tx := &fakeTx{
		execTags: []string{"UPDATE 0"},
		rows:     []pgx.Row{fakeRow{err: pgx.ErrNoRows}},
	}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	_, err := store.UpdateTaskRunStatus(context.Background(), UpdateTaskRunStatusParams{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(),
		From: TaskStatusPending, To: TaskStatusRunning,
	})
	assert.ErrorIs(t, err, ErrNotFound)

	_, err = store.UpdateTaskRunStatus(context.Background(), UpdateTaskRunStatusParams{
		WorkspaceID: uuid.New(), TaskRunID: uuid.New(), From: "idea", To: TaskStatusRunning,
	})
	assert.ErrorIs(t, err, ErrInvalidParams)
}

// ── CleanupRun ─────────────────────────────────────────────

func TestCleanupRun_ClosesOpenStageAndTaskRows(t *testing.T) {
	tx := &fakeTx{execTags: []string{"UPDATE 2", "UPDATE 1"}}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	res, err := store.CleanupRun(context.Background(), CleanupRunParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(),
		StageStatus: StageStatusCancelled, TaskStatus: TaskStatusCancelled,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), res.StageRuns)
	assert.Equal(t, int64(1), res.TaskRuns)
	require.Len(t, tx.execSQL, 2)
	assert.Contains(t, tx.execSQL[0], "WHERE run_id = $1 AND status IN ('pending', 'running')")
	assert.Contains(t, tx.execSQL[1], "UPDATE task_runs")
	assert.Contains(t, tx.execSQL[1], "SELECT id FROM stage_runs WHERE run_id = $1")
	assert.Contains(t, tx.execSQL[1], "status IN ('pending', 'running')")
}

func TestCleanupRun_RejectsInvalidTargetsAndReportsExecError(t *testing.T) {
	for _, params := range []CleanupRunParams{
		{RunID: uuid.New(), StageStatus: StageStatusCancelled, TaskStatus: TaskStatusCancelled},
		{WorkspaceID: uuid.New(), StageStatus: StageStatusCancelled, TaskStatus: TaskStatusCancelled},
		{WorkspaceID: uuid.New(), RunID: uuid.New(), StageStatus: StageStatusRunning, TaskStatus: TaskStatusCancelled},
		{WorkspaceID: uuid.New(), RunID: uuid.New(), StageStatus: StageStatusCancelled, TaskStatus: TaskStatusRunning},
	} {
		_, err := (&PostgresStore{pool: &fakePool{tx: &fakeTx{}}}).CleanupRun(context.Background(), params)
		assert.ErrorIs(t, err, ErrInvalidParams)
	}
	_, err := (&PostgresStore{pool: &fakePool{tx: &fakeTx{execErr: errors.New("boom")}}}).CleanupRun(context.Background(), CleanupRunParams{
		WorkspaceID: uuid.New(), RunID: uuid.New(), StageStatus: StageStatusFailed, TaskStatus: TaskStatusFailed,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cleanup run")
}

// ── transaction plumbing ───────────────────────────────────

func TestInTenant_BeginError(t *testing.T) {
	store := &PostgresStore{pool: &fakePool{beginErr: errors.New("pool exhausted")}}
	err := store.inTenant(context.Background(), uuid.New(), func(pgx.Tx) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "begin transaction")
}

func TestInTenant_SetConfigError(t *testing.T) {
	tx := &fakeTx{setConfigErr: errors.New("permission denied")}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	err := store.inTenant(context.Background(), uuid.New(), func(pgx.Tx) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "set tenant context")
}

func TestInTenant_CommitError(t *testing.T) {
	store := &PostgresStore{pool: &fakePool{tx: &commitFailTx{}}}
	err := store.inTenant(context.Background(), uuid.New(), func(pgx.Tx) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "commit transaction")
}

func TestInTenant_RollsBackOnError(t *testing.T) {
	tx := &fakeTx{}
	store := &PostgresStore{pool: &fakePool{tx: tx}}
	sentinel := errors.New("boom")
	err := store.inTenant(context.Background(), uuid.New(), func(pgx.Tx) error { return sentinel })
	assert.ErrorIs(t, err, sentinel)
	assert.True(t, tx.rolledBack)
}
