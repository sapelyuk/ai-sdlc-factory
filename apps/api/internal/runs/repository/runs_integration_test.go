package repository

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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	postgrescontainer "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/identity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/domain"
)

// TestPostgresRunRepository_RLSIsolation proves that List/Get/ListStages/
// ListTasks of a run in another workspace return domain.ErrNotFound: RLS is
// applied by the repository's tenant transaction.
func TestPostgresRunRepository_RLSIsolation(t *testing.T) {
	if output, err := exec.CommandContext(runTimeoutContext(t, 10*time.Second), "docker", "info").CombinedOutput(); err != nil {
		t.Skipf("Docker is unavailable; skipping PostgreSQL integration test: %s", strings.TrimSpace(string(output)))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	container, err := postgrescontainer.Run(ctx, "postgres:18-alpine",
		postgrescontainer.WithDatabase("runs_test"),
		postgrescontainer.WithUsername("runs_test"),
		postgrescontainer.WithPassword("runs_test"),
		postgrescontainer.BasicWaitStrategies(),
	)
	if err != nil {
		t.Fatalf("start PostgreSQL 18 container: %v", err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Errorf("terminate PostgreSQL container: %v", err)
		}
	})

	connectionString, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("get container connection string: %v", err)
	}
	pool, err := pgxpool.New(ctx, connectionString)
	if err != nil {
		t.Fatalf("create PostgreSQL pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("connect to PostgreSQL container: %v", err)
	}
	applyRunMigrations(t, ctx, pool)
	if _, err := pool.Exec(ctx, `CREATE ROLE runs_app NOLOGIN NOBYPASSRLS`); err != nil {
		t.Fatalf("create non-bypass role: %v", err)
	}
	if _, err := pool.Exec(ctx, `GRANT SELECT ON runs, stage_runs, task_runs, approvals TO runs_app`); err != nil {
		t.Fatalf("grant read access: %v", err)
	}
	poolConfig, err := pgxpool.ParseConfig(connectionString)
	if err != nil {
		t.Fatalf("parse PostgreSQL pool config: %v", err)
	}
	poolConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET ROLE runs_app`)
		return err
	}
	appPool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatalf("create app database pool: %v", err)
	}
	t.Cleanup(appPool.Close)

	ws1, ws2, author := uuid.New(), uuid.New(), uuid.New()
	insertWorkspace(t, ctx, pool, ws1, author)
	insertWorkspace(t, ctx, pool, ws2, author)

	run1, run2 := uuid.New(), uuid.New()
	insertRun(t, ctx, pool, run1, ws1, "run-one")
	insertRun(t, ctx, pool, run2, ws2, "run-two")
	stage1, stage2 := uuid.New(), uuid.New()
	insertStage(t, ctx, pool, stage1, run1, ws1, "Idea")
	insertStage(t, ctx, pool, stage2, run2, ws2, "Idea")

	repo := NewPostgresRunRepository(appPool)
	tenant1 := identity.WithTenant(ctx, ws1, author)

	runs, err := repo.List(tenant1, "", "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != run1 {
		t.Fatalf("List returned %#v, want only the workspace run %s", runs, run1)
	}

	detail, err := repo.Get(tenant1, run1)
	if err != nil || detail.ID != run1 {
		t.Fatalf("Get(own run) = %#v, %v", detail, err)
	}
	if _, err := repo.Get(tenant1, run2); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Get(other workspace run) error = %v, want ErrNotFound", err)
	}

	stages, err := repo.ListStages(tenant1, run1)
	if err != nil || len(stages) != 1 || stages[0].ID != stage1 {
		t.Fatalf("ListStages(own run) = %#v, %v", stages, err)
	}
	if _, err := repo.ListStages(tenant1, run2); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("ListStages(other workspace run) error = %v, want ErrNotFound", err)
	}

	if _, err := repo.ListTasks(tenant1, stage2); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("ListTasks(other workspace stage) error = %v, want ErrNotFound", err)
	}
	if tasks, err := repo.ListTasks(tenant1, stage1); err != nil || len(tasks) != 0 {
		t.Errorf("ListTasks(own stage) = %#v, %v; want empty list", tasks, err)
	}
}

func runTimeoutContext(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	return ctx
}

func applyRunMigrations(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	root := findRunRepoRoot(t)
	files := []string{
		"0001_init_squads_and_agents.up.sql",
		"0002_init_tasks_and_sdlc.up.sql",
		"0016_sdlc_gates.up.sql",
		"0017_approvals_run_id.up.sql",
		"0018_approvals_run_id_set_null.up.sql",
		"0019_runs_outcome_and_specs_snapshot.up.sql",
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, name := range files {
		sql, err := os.ReadFile(filepath.Join(root, "migrations", "postgres", name))
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := conn.Conn().PgConn().Exec(ctx, string(sql)).ReadAll(); err != nil {
			t.Fatalf("apply migration %s: %v", name, err)
		}
	}
}

func insertWorkspace(t *testing.T, ctx context.Context, pool *pgxpool.Pool, workspaceID, authorID uuid.UUID) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, owner_id) VALUES ($1, $2, $3)`,
		workspaceID, "ws-"+workspaceID.String()[:8], authorID.String()); err != nil {
		t.Fatalf("insert workspace: %v", err)
	}
}

func insertRun(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID, workspaceID uuid.UUID, name string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO runs (id, workspace_id, name) VALUES ($1, $2, $3)`,
		runID, workspaceID, name); err != nil {
		t.Fatalf("insert run: %v", err)
	}
}

func insertStage(t *testing.T, ctx context.Context, pool *pgxpool.Pool, stageID, runID, workspaceID uuid.UUID, name string) {
	t.Helper()
	if _, err := pool.Exec(ctx,
		`INSERT INTO stage_runs (id, run_id, workspace_id, name) VALUES ($1, $2, $3, $4)`,
		stageID, runID, workspaceID, name); err != nil {
		t.Fatalf("insert stage run: %v", err)
	}
}
func findRunRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "migrations", "postgres", "0019_runs_outcome_and_specs_snapshot.up.sql")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root")
		}
		dir = parent
	}
}
