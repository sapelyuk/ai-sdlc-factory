package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgxPool is the minimum interface the store needs from a connection pool.
// *pgxpool.Pool satisfies it automatically.
type pgxPool interface {
	Begin(context.Context) (pgx.Tx, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// PostgresStore persists runs, stage_runs and task_runs.
//
// The three tables are protected by RLS, so every operation opens a
// transaction and sets app.current_workspace_id before touching them, exactly
// like the gates and audit stores do.
type PostgresStore struct {
	pool pgxPool
}

// NewPostgresStore returns a store backed by the given connection pool. A nil
// pool is stored as a nil interface so the per-method guards keep reporting a
// missing pool instead of panicking on a typed-nil.
func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	if pool == nil {
		return &PostgresStore{}
	}
	return &PostgresStore{pool: pool}
}

var _ Store = (*PostgresStore)(nil)

// runColumns lists the columns read by every run query, in scan order.
const runColumns = `id, workspace_id, name, process_version, team_version,
	slp_version, status, outcome, current_stage, specs_snapshot,
	created_at, updated_at`

// stageRunColumns lists the columns read by every stage run query.
const stageRunColumns = `id, run_id, workspace_id, name, stage_order, status,
	started_at, completed_at, created_at, updated_at`

// taskRunColumns lists the columns read by every task run query. cost_usd is
// cast so pgx scans NUMERIC(10,4) into float64 without a pgtype wrapper.
const taskRunColumns = `id, stage_run_id, workspace_id, name, agent_id, status,
	branch_name, pr_url, step_count, cost_usd::float8, started_at,
	completed_at, created_at, updated_at`

// CreateRun inserts a run in status "idea" with outcome "running".
//
// specs_snapshot is written here and nowhere else (ADR-027 point 6): the
// ON CONFLICT (id) DO NOTHING below makes the first create the only writer, so
// a retried or restarted run keeps the snapshot its first attempt pinned.
func (s *PostgresStore) CreateRun(ctx context.Context, params CreateRunParams) (CreateRunResult, error) {
	if err := validateCreateRun(params); err != nil {
		return CreateRunResult{}, err
	}
	id := RunID(params.WorkspaceID, params.IdempotencyKey)
	// A nil argument stores NULL; an empty slice would be rejected by JSONB.
	var specs any
	if len(params.SpecsSnapshot) > 0 {
		specs = params.SpecsSnapshot
	}
	var out CreateRunResult
	err := s.inTenant(ctx, params.WorkspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO runs (id, workspace_id, name, status, outcome, specs_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO NOTHING`,
			id, params.WorkspaceID, params.Name,
			string(RunStatusIdea), string(OutcomeRunning), specs)
		if err != nil {
			return err
		}
		out.Created = tag.RowsAffected() > 0
		run, err := scanRun(tx.QueryRow(ctx,
			`SELECT `+runColumns+` FROM runs WHERE id = $1`, id))
		if err != nil {
			return err
		}
		out.Run = run
		return nil
	})
	if err != nil {
		return CreateRunResult{}, wrap("create run", err)
	}
	return out, nil
}

// GetRun returns one run of the workspace.
func (s *PostgresStore) GetRun(ctx context.Context, workspaceID, runID uuid.UUID) (Run, error) {
	if workspaceID == uuid.Nil || runID == uuid.Nil {
		return Run{}, fmt.Errorf("runs: get run: workspace and run IDs are required: %w", ErrInvalidParams)
	}
	var run Run
	err := s.inTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		var err error
		run, err = scanRun(tx.QueryRow(ctx,
			`SELECT `+runColumns+` FROM runs WHERE id = $1`, runID))
		return err
	})
	if err != nil {
		return Run{}, wrap("get run", err)
	}
	return run, nil
}

// UpdateRunStatus is the only writer of runs.status (ADR-027 point 1).
//
// The update is guarded by the expected current status. When it matches no
// row, the current status is read back:
//   - the target status means the same transition was already applied by an
//     earlier (retried) invocation; the call succeeds with Applied == false
//     and the caller still writes the idempotent audit record and event;
//   - any other status is a *ConflictError. The workflow re-reads the run and
//     re-evaluates the transition; the store never retries the write itself.
func (s *PostgresStore) UpdateRunStatus(ctx context.Context, params UpdateRunStatusParams) (UpdateRunStatusResult, error) {
	if params.WorkspaceID == uuid.Nil || params.RunID == uuid.Nil {
		return UpdateRunStatusResult{}, fmt.Errorf("runs: update run status: IDs are required: %w", ErrInvalidParams)
	}
	if !params.From.Valid() || !params.To.Valid() {
		return UpdateRunStatusResult{}, fmt.Errorf(
			"runs: update run status: invalid transition %q -> %q: %w", params.From, params.To, ErrInvalidParams)
	}

	var out UpdateRunStatusResult
	err := s.inTenant(ctx, params.WorkspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE runs
			SET status = $2, updated_at = now()
			WHERE id = $1 AND status = $3`,
			params.RunID, string(params.To), string(params.From))
		if err != nil {
			return err
		}
		applied := tag.RowsAffected() > 0
		if !applied {
			var current string
			err := tx.QueryRow(ctx,
				`SELECT status FROM runs WHERE id = $1`, params.RunID).Scan(&current)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if current != string(params.To) {
				return &ConflictError{
					Resource: "run",
					ID:       params.RunID,
					From:     string(params.From),
					To:       string(params.To),
					Current:  current,
				}
			}
		}
		run, err := scanRun(tx.QueryRow(ctx,
			`SELECT `+runColumns+` FROM runs WHERE id = $1`, params.RunID))
		if err != nil {
			return err
		}
		out = UpdateRunStatusResult{Run: run, Applied: applied}
		return nil
	})
	if err != nil {
		return UpdateRunStatusResult{}, wrap("update run status", err)
	}
	return out, nil
}

// UpdateRunOutcome records how a run ended. It writes only runs.outcome and
// never touches the SDLC state column, so the last state is preserved
// (ADR-027 point 1). The write is guarded on the outcome still being "running":
// a terminal outcome is immutable, so a cancel of an already-closed run is a
// silent no-op and a repeated cancel is idempotent (ADR-028 §5).
func (s *PostgresStore) UpdateRunOutcome(ctx context.Context, params UpdateRunOutcomeParams) (UpdateRunOutcomeResult, error) {
	if params.WorkspaceID == uuid.Nil || params.RunID == uuid.Nil {
		return UpdateRunOutcomeResult{}, fmt.Errorf("runs: update run outcome: IDs are required: %w", ErrInvalidParams)
	}
	if !params.Outcome.Valid() {
		return UpdateRunOutcomeResult{}, fmt.Errorf(
			"runs: update run outcome: invalid outcome %q: %w", params.Outcome, ErrInvalidParams)
	}

	var out UpdateRunOutcomeResult
	err := s.inTenant(ctx, params.WorkspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE runs
			SET outcome = $2, updated_at = now()
			WHERE id = $1 AND outcome = $3`,
			params.RunID, string(params.Outcome), string(OutcomeRunning))
		if err != nil {
			return err
		}
		applied := tag.RowsAffected() > 0

		var current string
		err = tx.QueryRow(ctx,
			`SELECT outcome FROM runs WHERE id = $1`, params.RunID).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		out = UpdateRunOutcomeResult{
			RunID:   params.RunID,
			Outcome: RunOutcome(current),
			Applied: applied,
		}
		return nil
	})
	if err != nil {
		return UpdateRunOutcomeResult{}, wrap("update run outcome", err)
	}
	return out, nil
}

// CreateStageRun inserts a pending stage run.
func (s *PostgresStore) CreateStageRun(ctx context.Context, params CreateStageRunParams) (CreateStageRunResult, error) {
	if err := validateCreateStageRun(params); err != nil {
		return CreateStageRunResult{}, err
	}
	id := StageRunID(params.RunID, params.IdempotencyKey)
	var out CreateStageRunResult
	err := s.inTenant(ctx, params.WorkspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO stage_runs (id, run_id, workspace_id, name, stage_order, status)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO NOTHING`,
			id, params.RunID, params.WorkspaceID, params.Name,
			params.StageOrder, string(StageStatusPending))
		if err != nil {
			return err
		}
		out.Created = tag.RowsAffected() > 0
		stage, err := scanStageRun(tx.QueryRow(ctx,
			`SELECT `+stageRunColumns+` FROM stage_runs WHERE id = $1`, id))
		if err != nil {
			return err
		}
		out.StageRun = stage
		return nil
	})
	if err != nil {
		return CreateStageRunResult{}, wrap("create stage run", err)
	}
	return out, nil
}

// UpdateStageRunStatus performs the guarded stage transition. started_at is
// stamped on the first move to "running"; completed_at is stamped when the
// stage reaches a terminal status. The guard/replay semantics match
// UpdateRunStatus.
func (s *PostgresStore) UpdateStageRunStatus(ctx context.Context, params UpdateStageRunStatusParams) (UpdateStageRunStatusResult, error) {
	if params.WorkspaceID == uuid.Nil || params.StageRunID == uuid.Nil {
		return UpdateStageRunStatusResult{}, fmt.Errorf("runs: update stage run status: IDs are required: %w", ErrInvalidParams)
	}
	if !params.From.Valid() || !params.To.Valid() {
		return UpdateStageRunStatusResult{}, fmt.Errorf(
			"runs: update stage run status: invalid transition %q -> %q: %w", params.From, params.To, ErrInvalidParams)
	}

	var out UpdateStageRunStatusResult
	err := s.inTenant(ctx, params.WorkspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE stage_runs
			SET status = $2,
			    started_at = CASE WHEN $2 = 'running' AND started_at IS NULL
			                      THEN now() ELSE started_at END,
			    completed_at = CASE WHEN $2 IN ('approved', 'rejected', 'skipped', 'cancelled', 'failed')
			                        THEN now() ELSE completed_at END,
			    updated_at = now()
			WHERE id = $1 AND status = $3`,
			params.StageRunID, string(params.To), string(params.From))
		if err != nil {
			return err
		}
		applied := tag.RowsAffected() > 0
		if !applied {
			var current string
			err := tx.QueryRow(ctx,
				`SELECT status FROM stage_runs WHERE id = $1`, params.StageRunID).Scan(&current)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if current != string(params.To) {
				return &ConflictError{
					Resource: "stage_run",
					ID:       params.StageRunID,
					From:     string(params.From),
					To:       string(params.To),
					Current:  current,
				}
			}
		}
		stage, err := scanStageRun(tx.QueryRow(ctx,
			`SELECT `+stageRunColumns+` FROM stage_runs WHERE id = $1`, params.StageRunID))
		if err != nil {
			return err
		}
		out = UpdateStageRunStatusResult{StageRun: stage, Applied: applied}
		return nil
	})
	if err != nil {
		return UpdateStageRunStatusResult{}, wrap("update stage run status", err)
	}
	return out, nil
}

// CreateTaskRun inserts a pending task run with the deterministic TaskRunID.
// The insert is guarded by ON CONFLICT (id) DO NOTHING, mirroring
// CreateStageRun: a retried create returns the existing row with
// Created == false instead of duplicating it.
func (s *PostgresStore) CreateTaskRun(ctx context.Context, params CreateTaskRunParams) (CreateTaskRunResult, error) {
	if err := validateCreateTaskRun(params); err != nil {
		return CreateTaskRunResult{}, err
	}
	var out CreateTaskRunResult
	err := s.inTenant(ctx, params.WorkspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO task_runs (id, stage_run_id, workspace_id, name, agent_id, status)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO NOTHING`,
			params.TaskRunID, params.StageRunID, params.WorkspaceID, params.Name,
			params.AgentID, string(TaskStatusPending))
		if err != nil {
			return err
		}
		out.Created = tag.RowsAffected() > 0
		task, err := scanTaskRun(tx.QueryRow(ctx,
			`SELECT `+taskRunColumns+` FROM task_runs WHERE id = $1`, params.TaskRunID))
		if err != nil {
			return err
		}
		out.TaskRun = task
		return nil
	})
	if err != nil {
		return CreateTaskRunResult{}, wrap("create task run", err)
	}
	return out, nil
}

// UpdateTaskRunStatus performs the guarded task transition. started_at and
// completed_at follow the same rule as for stage runs. The guard/replay
// semantics match UpdateRunStatus.
func (s *PostgresStore) UpdateTaskRunStatus(ctx context.Context, params UpdateTaskRunStatusParams) (UpdateTaskRunStatusResult, error) {
	if params.WorkspaceID == uuid.Nil || params.TaskRunID == uuid.Nil {
		return UpdateTaskRunStatusResult{}, fmt.Errorf("runs: update task run status: IDs are required: %w", ErrInvalidParams)
	}
	if !params.From.Valid() || !params.To.Valid() {
		return UpdateTaskRunStatusResult{}, fmt.Errorf(
			"runs: update task run status: invalid transition %q -> %q: %w", params.From, params.To, ErrInvalidParams)
	}

	var out UpdateTaskRunStatusResult
	err := s.inTenant(ctx, params.WorkspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE task_runs
			SET status = $2,
			    started_at = CASE WHEN $2 = 'running' AND started_at IS NULL
			                      THEN now() ELSE started_at END,
			    completed_at = CASE WHEN $2 IN ('completed', 'failed', 'cancelled')
			                        THEN now() ELSE completed_at END,
			    updated_at = now()
			WHERE id = $1 AND status = $3`,
			params.TaskRunID, string(params.To), string(params.From))
		if err != nil {
			return err
		}
		applied := tag.RowsAffected() > 0
		if !applied {
			var current string
			err := tx.QueryRow(ctx,
				`SELECT status FROM task_runs WHERE id = $1`, params.TaskRunID).Scan(&current)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if current != string(params.To) {
				return &ConflictError{
					Resource: "task_run",
					ID:       params.TaskRunID,
					From:     string(params.From),
					To:       string(params.To),
					Current:  current,
				}
			}
		}
		task, err := scanTaskRun(tx.QueryRow(ctx,
			`SELECT `+taskRunColumns+` FROM task_runs WHERE id = $1`, params.TaskRunID))
		if err != nil {
			return err
		}
		out = UpdateTaskRunStatusResult{TaskRun: task, Applied: applied}
		return nil
	})
	if err != nil {
		return UpdateTaskRunStatusResult{}, wrap("update task run status", err)
	}
	return out, nil
}

// CleanupRun closes the open rows of a run at a terminal exit (#212 Part 6):
// only non-terminal rows move (first writer wins); task rows join via stage_runs.
func (s *PostgresStore) CleanupRun(ctx context.Context, params CleanupRunParams) (CleanupRunResult, error) {
	if params.WorkspaceID == uuid.Nil || params.RunID == uuid.Nil ||
		!params.StageStatus.Terminal() || !params.TaskStatus.Terminal() {
		return CleanupRunResult{}, fmt.Errorf("runs: cleanup run: invalid params: %w", ErrInvalidParams)
	}
	var out CleanupRunResult
	err := s.inTenant(ctx, params.WorkspaceID, func(tx pgx.Tx) error {
		stageTag, err := tx.Exec(ctx, `UPDATE stage_runs SET status = $2, completed_at = now(), updated_at = now()
			WHERE run_id = $1 AND status IN ('pending', 'running')`,
			params.RunID, string(params.StageStatus))
		if err != nil {
			return err
		}
		taskTag, err := tx.Exec(ctx, `UPDATE task_runs SET status = $2, completed_at = now(), updated_at = now()
			WHERE stage_run_id IN (SELECT id FROM stage_runs WHERE run_id = $1)
			  AND status IN ('pending', 'running')`,
			params.RunID, string(params.TaskStatus))
		if err != nil {
			return err
		}
		out = CleanupRunResult{StageRuns: stageTag.RowsAffected(), TaskRuns: taskTag.RowsAffected()}
		return nil
	})
	if err != nil {
		return CleanupRunResult{}, wrap("cleanup run", err)
	}
	return out, nil
}

// inTenant runs fn inside a transaction scoped to workspaceID by RLS.
func (s *PostgresStore) inTenant(ctx context.Context, workspaceID uuid.UUID, fn func(pgx.Tx) error) error {
	if s.pool == nil {
		return errors.New("runs: postgres store requires a connection pool")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("runs: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT set_config('app.current_workspace_id', $1, true)`, workspaceID.String()); err != nil {
		return fmt.Errorf("runs: set tenant context: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("runs: commit transaction: %w", err)
	}
	return nil
}

// wrap adds operation context while keeping errors.Is/As working for the
// sentinels and for *ConflictError.
func wrap(op string, err error) error {
	return fmt.Errorf("runs: %s: %w", op, err)
}

type rowLike interface {
	Scan(dest ...any) error
}

func scanRun(row rowLike) (Run, error) {
	var (
		status, outcome string
		specs           []byte
	)
	var run Run
	err := row.Scan(
		&run.ID, &run.WorkspaceID, &run.Name, &run.ProcessVersion,
		&run.TeamVersion, &run.SLPVersion, &status, &outcome,
		&run.CurrentStage, &specs, &run.CreatedAt, &run.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Run{}, ErrNotFound
		}
		return Run{}, err
	}
	run.Status = RunStatus(status)
	run.Outcome = RunOutcome(outcome)
	run.SpecsSnapshot = specs
	return run, nil
}

func scanStageRun(row rowLike) (StageRun, error) {
	var status string
	var stage StageRun
	err := row.Scan(
		&stage.ID, &stage.RunID, &stage.WorkspaceID, &stage.Name,
		&stage.StageOrder, &status, &stage.StartedAt, &stage.CompletedAt,
		&stage.CreatedAt, &stage.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StageRun{}, ErrNotFound
		}
		return StageRun{}, err
	}
	stage.Status = StageStatus(status)
	return stage, nil
}

func scanTaskRun(row rowLike) (TaskRun, error) {
	var status string
	var task TaskRun
	err := row.Scan(
		&task.ID, &task.StageRunID, &task.WorkspaceID, &task.Name,
		&task.AgentID, &status, &task.BranchName, &task.PRURL,
		&task.StepCount, &task.CostUSD, &task.StartedAt, &task.CompletedAt,
		&task.CreatedAt, &task.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return TaskRun{}, ErrNotFound
		}
		return TaskRun{}, err
	}
	task.Status = TaskStatus(status)
	return task, nil
}

func validateCreateRun(params CreateRunParams) error {
	if params.WorkspaceID == uuid.Nil {
		return fmt.Errorf("runs: create run: workspace ID is required: %w", ErrInvalidParams)
	}
	if strings.TrimSpace(params.IdempotencyKey) == "" {
		return fmt.Errorf("runs: create run: idempotency key is required: %w", ErrInvalidParams)
	}
	if len(params.IdempotencyKey) > 256 {
		return fmt.Errorf("runs: create run: idempotency key is longer than 256 characters: %w", ErrInvalidParams)
	}
	if err := validateName("run", params.Name, 256); err != nil {
		return err
	}
	// JSONB rejects a malformed document at the driver level with an opaque
	// database error; the snapshot is caller-supplied, so it is checked here.
	if len(params.SpecsSnapshot) > 0 && !json.Valid(params.SpecsSnapshot) {
		return fmt.Errorf("runs: create run: specs_snapshot is not valid JSON: %w", ErrInvalidParams)
	}
	return nil
}

func validateCreateStageRun(params CreateStageRunParams) error {
	if params.WorkspaceID == uuid.Nil || params.RunID == uuid.Nil {
		return fmt.Errorf("runs: create stage run: workspace and run IDs are required: %w", ErrInvalidParams)
	}
	if strings.TrimSpace(params.IdempotencyKey) == "" {
		return fmt.Errorf("runs: create stage run: idempotency key is required: %w", ErrInvalidParams)
	}
	if len(params.IdempotencyKey) > 256 {
		return fmt.Errorf("runs: create stage run: idempotency key is longer than 256 characters: %w", ErrInvalidParams)
	}
	if err := validateName("stage", params.Name, 128); err != nil {
		return err
	}
	if params.StageOrder < 0 {
		return fmt.Errorf("runs: create stage run: stage order must not be negative: %w", ErrInvalidParams)
	}
	return nil
}

func validateCreateTaskRun(params CreateTaskRunParams) error {
	if params.WorkspaceID == uuid.Nil || params.TaskRunID == uuid.Nil ||
		params.StageRunID == uuid.Nil || params.AgentID == uuid.Nil {
		return fmt.Errorf("runs: create task run: workspace, task run, stage run and agent IDs are required: %w", ErrInvalidParams)
	}
	return validateName("task", params.Name, 256)
}

func validateName(kind, name string, max int) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("runs: %s name is required: %w", kind, ErrInvalidParams)
	}
	if len([]rune(name)) > max {
		return fmt.Errorf("runs: %s name is longer than %d characters: %w", kind, max, ErrInvalidParams)
	}
	return nil
}
