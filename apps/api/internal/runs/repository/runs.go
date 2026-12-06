// Package repository provides read-only persistence for the runs/transitions
// REST API (ADR-028). The API never writes runs, stage_runs, task_runs or
// approvals: RunWorkflow owns the run lifecycle (ADR-027 point 1).
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	approvalsdomain "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/approvals/domain"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/identity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/domain"
)

// RunRepository is the read surface of the runs endpoints.
type RunRepository interface {
	// List returns the runs of the active workspace, newest first, optionally
	// filtered by SDLC status and/or outcome (empty string means no filter).
	List(ctx context.Context, status, outcome string) ([]*domain.Run, error)
	// Get returns one run with its pinned specs_snapshot and pending gate.
	Get(ctx context.Context, id uuid.UUID) (*domain.RunDetail, error)
	// ListStages returns the stage runs of a run, ordered by stage_order then
	// created_at. It returns domain.ErrNotFound when the run does not exist.
	ListStages(ctx context.Context, runID uuid.UUID) ([]*domain.StageRun, error)
	// ListTasks returns the task runs of a stage, ordered by created_at. It
	// returns domain.ErrNotFound when the stage does not exist.
	ListTasks(ctx context.Context, stageRunID uuid.UUID) ([]*domain.TaskRun, error)
}

// pgxBeginner is the subset of *pgxpool.Pool the repository opens transactions
// with. Naming it as an interface keeps production on the real pool while unit
// tests drive the SQL paths with a fake, so no Docker daemon is required.
type pgxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// PostgresRunRepository reads the RLS-protected runs tables. Every operation
// opens a transaction and sets the tenant context (same pattern as the
// Registry and Approval repositories).
type PostgresRunRepository struct {
	pool pgxBeginner
}

// NewPostgresRunRepository creates the repository.
func NewPostgresRunRepository(pool *pgxpool.Pool) *PostgresRunRepository {
	return &PostgresRunRepository{pool: pool}
}

var _ RunRepository = (*PostgresRunRepository)(nil)

const runColumns = `id, workspace_id, name, process_version, team_version,
	status, outcome, created_at, updated_at`

const stageRunColumns = `id, run_id, workspace_id, name, stage_order, status,
	started_at, completed_at, created_at, updated_at`

const taskRunColumns = `id, stage_run_id, workspace_id, name, agent_id, status,
	branch_name, pr_url, step_count, cost_usd, started_at, completed_at,
	created_at, updated_at`

// List returns the runs of the active workspace, newest first.
func (r *PostgresRunRepository) List(ctx context.Context, status, outcome string) ([]*domain.Run, error) {
	var out []*domain.Run
	err := r.inTenant(ctx, func(tx pgx.Tx, workspaceID uuid.UUID) error {
		query := `SELECT ` + runColumns + ` FROM runs WHERE workspace_id = $1`
		args := []any{workspaceID}
		if status != "" {
			args = append(args, status)
			query += fmt.Sprintf(" AND status = $%d", len(args))
		}
		if outcome != "" {
			args = append(args, outcome)
			query += fmt.Sprintf(" AND outcome = $%d", len(args))
		}
		query += ` ORDER BY updated_at DESC`
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			run, err := scanRun(rows)
			if err != nil {
				return err
			}
			out = append(out, run)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	return out, nil
}

// Get returns one run of the active workspace with its pending gate.
func (r *PostgresRunRepository) Get(ctx context.Context, id uuid.UUID) (*domain.RunDetail, error) {
	var detail *domain.RunDetail
	err := r.inTenant(ctx, func(tx pgx.Tx, _ uuid.UUID) error {
		row := tx.QueryRow(ctx, `
			SELECT r.id, r.workspace_id, r.name, r.process_version, r.team_version,
			       r.status, r.outcome, r.specs_snapshot, r.created_at, r.updated_at,
			       to_jsonb(gate) AS pending_gate
			FROM runs r
			LEFT JOIN LATERAL (
				SELECT * FROM approvals a
				WHERE a.run_id = r.id AND a.status = 'pending'
				ORDER BY a.created_at DESC
				LIMIT 1
			) gate ON true
			WHERE r.id = $1`, id)
		var err error
		detail, err = scanRunDetail(row)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get run: %w", err)
	}
	return detail, nil
}

// ListStages returns the stage runs of a run.
func (r *PostgresRunRepository) ListStages(ctx context.Context, runID uuid.UUID) ([]*domain.StageRun, error) {
	var out []*domain.StageRun
	err := r.inTenant(ctx, func(tx pgx.Tx, _ uuid.UUID) error {
		exists, err := exists(ctx, tx, `SELECT EXISTS(SELECT 1 FROM runs WHERE id = $1)`, runID)
		if err != nil {
			return err
		}
		if !exists {
			return domain.ErrNotFound
		}
		rows, err := tx.Query(ctx, `SELECT `+stageRunColumns+`
			FROM stage_runs WHERE run_id = $1
			ORDER BY stage_order, created_at`, runID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			stage, err := scanStageRun(rows)
			if err != nil {
				return err
			}
			out = append(out, stage)
		}
		return rows.Err()
	})
	if errors.Is(err, domain.ErrNotFound) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("list stage runs: %w", err)
	}
	return out, nil
}

// ListTasks returns the task runs of a stage.
func (r *PostgresRunRepository) ListTasks(ctx context.Context, stageRunID uuid.UUID) ([]*domain.TaskRun, error) {
	var out []*domain.TaskRun
	err := r.inTenant(ctx, func(tx pgx.Tx, _ uuid.UUID) error {
		exists, err := exists(ctx, tx, `SELECT EXISTS(SELECT 1 FROM stage_runs WHERE id = $1)`, stageRunID)
		if err != nil {
			return err
		}
		if !exists {
			return domain.ErrNotFound
		}
		rows, err := tx.Query(ctx, `SELECT `+taskRunColumns+`
			FROM task_runs WHERE stage_run_id = $1
			ORDER BY created_at`, stageRunID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			task, err := scanTaskRun(rows)
			if err != nil {
				return err
			}
			out = append(out, task)
		}
		return rows.Err()
	})
	if errors.Is(err, domain.ErrNotFound) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("list task runs: %w", err)
	}
	return out, nil
}

func exists(ctx context.Context, tx pgx.Tx, query string, id uuid.UUID) (bool, error) {
	var ok bool
	if err := tx.QueryRow(ctx, query, id).Scan(&ok); err != nil {
		return false, err
	}
	return ok, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanRun(row scanner) (*domain.Run, error) {
	var run domain.Run
	if err := row.Scan(
		&run.ID, &run.WorkspaceID, &run.Name, &run.ProcessVersion, &run.TeamVersion,
		&run.Status, &run.Outcome, &run.CreatedAt, &run.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &run, nil
}

func scanRunDetail(row scanner) (*domain.RunDetail, error) {
	var (
		detail  domain.RunDetail
		specs   []byte
		pending []byte
	)
	if err := row.Scan(
		&detail.ID, &detail.WorkspaceID, &detail.Name, &detail.ProcessVersion,
		&detail.TeamVersion, &detail.Status, &detail.Outcome, &specs,
		&detail.CreatedAt, &detail.UpdatedAt, &pending,
	); err != nil {
		return nil, err
	}
	if len(specs) > 0 {
		detail.SpecsSnapshot = json.RawMessage(specs)
	}
	if len(pending) > 0 {
		var gate approvalsdomain.ApprovalRequest
		if err := json.Unmarshal(pending, &gate); err != nil {
			return nil, fmt.Errorf("decode pending gate of run %s: %w", detail.ID, err)
		}
		detail.PendingGate = &gate
	}
	return &detail, nil
}

func scanStageRun(row scanner) (*domain.StageRun, error) {
	var stage domain.StageRun
	if err := row.Scan(
		&stage.ID, &stage.RunID, &stage.WorkspaceID, &stage.Name, &stage.StageOrder,
		&stage.Status, &stage.StartedAt, &stage.CompletedAt,
		&stage.CreatedAt, &stage.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &stage, nil
}

func scanTaskRun(row scanner) (*domain.TaskRun, error) {
	var task domain.TaskRun
	if err := row.Scan(
		&task.ID, &task.StageRunID, &task.WorkspaceID, &task.Name, &task.AgentID,
		&task.Status, &task.BranchName, &task.PRURL, &task.StepCount, &task.CostUSD,
		&task.StartedAt, &task.CompletedAt, &task.CreatedAt, &task.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &task, nil
}

// inTenant runs fn inside a transaction scoped to the caller's workspace.
func (r *PostgresRunRepository) inTenant(ctx context.Context, fn func(pgx.Tx, uuid.UUID) error) error {
	workspaceID, err := identity.WorkspaceID(ctx)
	if err != nil {
		return err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin runs transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT set_config('app.current_workspace_id', $1, true)`, workspaceID.String()); err != nil {
		return fmt.Errorf("set tenant context: %w", err)
	}
	if err := fn(tx, workspaceID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
