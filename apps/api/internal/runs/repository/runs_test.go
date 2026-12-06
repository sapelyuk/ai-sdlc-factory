package repository

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/identity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/domain"
)

// --- fake pgx.Tx / pgx.Beginner ---

type fakeBeginner struct {
	tx  pgx.Tx
	err error
}

func (f *fakeBeginner) Begin(_ context.Context) (pgx.Tx, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.tx, nil
}

type fakeTx struct {
	setConfigErr error
	queryErr     error
	queryRowFn   func(sql string, args ...any) pgx.Row
	rows         *fakeRows
	queries      []string
	committed    bool
	rolledBack   bool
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
	return pgconn.NewCommandTag("UPDATE 0"), nil
}
func (f *fakeTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	f.queries = append(f.queries, sql)
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	if f.rows == nil {
		f.rows = &fakeRows{}
	}
	return f.rows, nil
}
func (f *fakeTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if f.queryRowFn != nil {
		return f.queryRowFn(sql, args...)
	}
	return &fakeRow{err: errors.New("no mock configured")}
}

type fakeRow struct {
	values []any
	err    error
}

func (f *fakeRow) Scan(dest ...any) error {
	if f.err != nil {
		return f.err
	}
	for i := range dest {
		if i >= len(f.values) || f.values[i] == nil {
			continue
		}
		switch v := dest[i].(type) {
		case *uuid.UUID:
			*v = f.values[i].(uuid.UUID)
		case *string:
			*v = f.values[i].(string)
		case *int:
			*v = f.values[i].(int)
		case *float64:
			*v = f.values[i].(float64)
		case *bool:
			*v = f.values[i].(bool)
		case *time.Time:
			*v = f.values[i].(time.Time)
		case *[]byte:
			*v, _ = f.values[i].([]byte)
		case **time.Time:
			if t, ok := f.values[i].(time.Time); ok {
				*v = &t
			}
		}
	}
	return nil
}

type fakeRows struct {
	data   []*fakeRow
	pos    int
	closed bool
}

func (f *fakeRows) Close()                                       { f.closed = true }
func (f *fakeRows) Err() error                                   { return nil }
func (f *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (f *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (f *fakeRows) Next() bool                                   { f.pos++; return f.pos <= len(f.data) }
func (f *fakeRows) Scan(dest ...any) error {
	if f.pos == 0 || f.pos > len(f.data) {
		return errors.New("no current row")
	}
	return f.data[f.pos-1].Scan(dest...)
}
func (f *fakeRows) Values() ([]any, error) { return nil, nil }
func (f *fakeRows) RawValues() [][]byte    { return nil }
func (f *fakeRows) Conn() *pgx.Conn        { return nil }
func (f *fakeRows) TypeMap() *pgtype.Map   { return nil }

type fakeBatchResults struct{}

func (f *fakeBatchResults) Close() error                     { return nil }
func (f *fakeBatchResults) Query() (pgx.Rows, error)         { return &fakeRows{}, nil }
func (f *fakeBatchResults) QueryRow() pgx.Row                { return &fakeRow{} }
func (f *fakeBatchResults) Exec() (pgconn.CommandTag, error) { return pgconn.CommandTag{}, nil }

func newFakeRepo(tx *fakeTx) *PostgresRunRepository {
	return &PostgresRunRepository{pool: &fakeBeginner{tx: tx}}
}

func tenantCtx() context.Context {
	return identity.WithTenant(context.Background(), uuid.New(), uuid.New())
}

// --- row builders ---

func runRowValues(id, ws uuid.UUID, status, outcome string) []any {
	now := time.Now().UTC()
	return []any{id, ws, "run", "1.0.0", "1.0.0", status, outcome, now, now}
}

func runDetailRowValues(id, ws uuid.UUID, specs, pending []byte) []any {
	now := time.Now().UTC()
	return []any{id, ws, "run", "1.0.0", "1.0.0", "idea", "running", specs, now, now, pending}
}

func stageRowValues(id, runID, ws uuid.UUID) []any {
	now := time.Now().UTC()
	return []any{id, runID, ws, "Idea", 1, "running", nil, nil, now, now}
}

func taskRowValues(id, stageID, ws, agentID uuid.UUID) []any {
	now := time.Now().UTC()
	return []any{id, stageID, ws, "task", agentID, "running", "b", "u", 2, 1.5, nil, nil, now, now}
}

func existsRow(ok bool) pgx.Row { return &fakeRow{values: []any{ok}} }

// --- List ---

func TestList_HappyPath(t *testing.T) {
	ws := uuid.New()
	id1, id2 := uuid.New(), uuid.New()
	tx := &fakeTx{rows: &fakeRows{data: []*fakeRow{
		{values: runRowValues(id1, ws, "idea", "running")},
		{values: runRowValues(id2, ws, "qa", "succeeded")},
	}}}
	repo := newFakeRepo(tx)

	out, err := repo.List(tenantCtx(), "", "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(out) != 2 || out[0].ID != id1 || out[1].ID != id2 {
		t.Fatalf("List returned %#v, want the two seeded runs", out)
	}
	if !tx.committed {
		t.Error("List should commit the transaction")
	}
}

func TestList_WithFilters(t *testing.T) {
	tx := &fakeTx{}
	repo := newFakeRepo(tx)
	if _, err := repo.List(tenantCtx(), "qa", "failed"); err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(tx.queries) != 1 {
		t.Fatalf("queries = %d, want 1", len(tx.queries))
	}
	q := tx.queries[0]
	if !strings.Contains(q, "status = $2") || !strings.Contains(q, "outcome = $3") {
		t.Errorf("List query %q does not bind both filters", q)
	}
}

func TestList_QueryError(t *testing.T) {
	tx := &fakeTx{queryErr: errors.New("boom")}
	repo := newFakeRepo(tx)
	if _, err := repo.List(tenantCtx(), "", ""); err == nil {
		t.Fatal("List() error = nil, want error")
	}
	if !tx.rolledBack {
		t.Error("List should roll back on query error")
	}
}

func TestList_ScanError(t *testing.T) {
	tx := &fakeTx{rows: &fakeRows{data: []*fakeRow{{err: errors.New("bad row")}}}}
	repo := newFakeRepo(tx)
	if _, err := repo.List(tenantCtx(), "", ""); err == nil {
		t.Fatal("List() error = nil, want scan error")
	}
}

// --- Get ---

func TestGet_HappyPathWithPendingGate(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	pending := []byte(`{"id":"` + uuid.NewString() + `","gate_name":"ci_green","status":"pending"}`)
	tx := &fakeTx{queryRowFn: func(string, ...any) pgx.Row {
		return &fakeRow{values: runDetailRowValues(id, ws, []byte(`{"team_version":"1.0.0"}`), pending)}
	}}
	repo := newFakeRepo(tx)

	detail, err := repo.Get(tenantCtx(), id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if detail.ID != id {
		t.Errorf("ID = %s, want %s", detail.ID, id)
	}
	if string(detail.SpecsSnapshot) != `{"team_version":"1.0.0"}` {
		t.Errorf("SpecsSnapshot = %s", detail.SpecsSnapshot)
	}
	if detail.PendingGate == nil || detail.PendingGate.GateName != "ci_green" {
		t.Errorf("PendingGate = %#v, want ci_green", detail.PendingGate)
	}
}

func TestGet_NoPendingGate(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	tx := &fakeTx{queryRowFn: func(string, ...any) pgx.Row {
		return &fakeRow{values: runDetailRowValues(id, ws, nil, nil)}
	}}
	repo := newFakeRepo(tx)

	detail, err := repo.Get(tenantCtx(), id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if detail.PendingGate != nil {
		t.Errorf("PendingGate = %#v, want nil", detail.PendingGate)
	}
	if detail.SpecsSnapshot != nil {
		t.Errorf("SpecsSnapshot = %s, want nil", detail.SpecsSnapshot)
	}
}

func TestGet_NotFound(t *testing.T) {
	tx := &fakeTx{queryRowFn: func(string, ...any) pgx.Row {
		return &fakeRow{err: pgx.ErrNoRows}
	}}
	repo := newFakeRepo(tx)
	if _, err := repo.Get(tenantCtx(), uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Get error = %v, want domain.ErrNotFound", err)
	}
}

func TestGet_ScanError(t *testing.T) {
	tx := &fakeTx{queryRowFn: func(string, ...any) pgx.Row {
		return &fakeRow{err: errors.New("connection reset")}
	}}
	repo := newFakeRepo(tx)
	if _, err := repo.Get(tenantCtx(), uuid.New()); err == nil {
		t.Fatal("Get() error = nil, want error")
	}
}

func TestGet_InvalidPendingGateJSON(t *testing.T) {
	ws, id := uuid.New(), uuid.New()
	tx := &fakeTx{queryRowFn: func(string, ...any) pgx.Row {
		return &fakeRow{values: runDetailRowValues(id, ws, nil, []byte(`not-json`))}
	}}
	repo := newFakeRepo(tx)
	if _, err := repo.Get(tenantCtx(), id); err == nil {
		t.Fatal("Get() error = nil, want JSON decode error")
	}
}

// --- ListStages ---

func TestListStages_HappyPath(t *testing.T) {
	ws, runID := uuid.New(), uuid.New()
	stageID := uuid.New()
	tx := &fakeTx{
		queryRowFn: func(string, ...any) pgx.Row { return existsRow(true) },
		rows: &fakeRows{data: []*fakeRow{
			{values: stageRowValues(stageID, runID, ws)},
		}},
	}
	repo := newFakeRepo(tx)

	out, err := repo.ListStages(tenantCtx(), runID)
	if err != nil {
		t.Fatalf("ListStages: %v", err)
	}
	if len(out) != 1 || out[0].ID != stageID {
		t.Fatalf("ListStages returned %#v", out)
	}
}

func TestListStages_RunNotFound(t *testing.T) {
	tx := &fakeTx{queryRowFn: func(string, ...any) pgx.Row { return existsRow(false) }}
	repo := newFakeRepo(tx)
	if _, err := repo.ListStages(tenantCtx(), uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("ListStages error = %v, want domain.ErrNotFound", err)
	}
}

func TestListStages_ExistsError(t *testing.T) {
	tx := &fakeTx{queryRowFn: func(string, ...any) pgx.Row {
		return &fakeRow{err: errors.New("boom")}
	}}
	repo := newFakeRepo(tx)
	if _, err := repo.ListStages(tenantCtx(), uuid.New()); err == nil {
		t.Fatal("ListStages() error = nil, want error")
	}
}

func TestListStages_QueryError(t *testing.T) {
	tx := &fakeTx{
		queryRowFn: func(string, ...any) pgx.Row { return existsRow(true) },
		queryErr:   errors.New("boom"),
	}
	repo := newFakeRepo(tx)
	if _, err := repo.ListStages(tenantCtx(), uuid.New()); err == nil {
		t.Fatal("ListStages() error = nil, want query error")
	}
}

func TestListStages_ScanError(t *testing.T) {
	tx := &fakeTx{
		queryRowFn: func(string, ...any) pgx.Row { return existsRow(true) },
		rows:       &fakeRows{data: []*fakeRow{{err: errors.New("bad row")}}},
	}
	repo := newFakeRepo(tx)
	if _, err := repo.ListStages(tenantCtx(), uuid.New()); err == nil {
		t.Fatal("ListStages() error = nil, want scan error")
	}
}

// --- ListTasks ---

func TestListTasks_HappyPath(t *testing.T) {
	ws, stageID, taskID, agentID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tx := &fakeTx{
		queryRowFn: func(string, ...any) pgx.Row { return existsRow(true) },
		rows: &fakeRows{data: []*fakeRow{
			{values: taskRowValues(taskID, stageID, ws, agentID)},
		}},
	}
	repo := newFakeRepo(tx)

	out, err := repo.ListTasks(tenantCtx(), stageID)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(out) != 1 || out[0].ID != taskID || out[0].StepCount != 2 || out[0].CostUSD != 1.5 {
		t.Fatalf("ListTasks returned %#v", out)
	}
}

func TestListTasks_StageNotFound(t *testing.T) {
	tx := &fakeTx{queryRowFn: func(string, ...any) pgx.Row { return existsRow(false) }}
	repo := newFakeRepo(tx)
	if _, err := repo.ListTasks(tenantCtx(), uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("ListTasks error = %v, want domain.ErrNotFound", err)
	}
}

func TestListTasks_ScanError(t *testing.T) {
	tx := &fakeTx{
		queryRowFn: func(string, ...any) pgx.Row { return existsRow(true) },
		rows:       &fakeRows{data: []*fakeRow{{err: errors.New("bad row")}}},
	}
	repo := newFakeRepo(tx)
	if _, err := repo.ListTasks(tenantCtx(), uuid.New()); err == nil {
		t.Fatal("ListTasks() error = nil, want scan error")
	}
}

// --- inTenant ---

func TestInTenant_MissingWorkspaceContext(t *testing.T) {
	repo := &PostgresRunRepository{pool: &fakeBeginner{tx: &fakeTx{}}}
	if _, err := repo.List(context.Background(), "", ""); !errors.Is(err, identity.ErrMissingTenantContext) {
		t.Errorf("List error = %v, want ErrMissingTenantContext", err)
	}
}

func TestInTenant_BeginError(t *testing.T) {
	repo := &PostgresRunRepository{pool: &fakeBeginner{err: errors.New("pool exhausted")}}
	if _, err := repo.List(tenantCtx(), "", ""); err == nil {
		t.Fatal("List() error = nil, want begin error")
	}
}

func TestInTenant_SetTenantContextError(t *testing.T) {
	tx := &fakeTx{setConfigErr: errors.New("read-only transaction")}
	repo := newFakeRepo(tx)
	if _, err := repo.List(tenantCtx(), "", ""); err == nil {
		t.Fatal("List() error = nil, want set_config error")
	}
	if !tx.rolledBack {
		t.Error("transaction should be rolled back on set_config error")
	}
}

// --- column completeness ---

func TestColumnListsAreComplete(t *testing.T) {
	for _, col := range []string{"id", "workspace_id", "name", "status", "outcome", "created_at", "updated_at"} {
		if !strings.Contains(runColumns, col) {
			t.Errorf("runColumns missing %q", col)
		}
	}
	for _, col := range []string{"id", "run_id", "workspace_id", "name", "stage_order", "status", "started_at", "completed_at"} {
		if !strings.Contains(stageRunColumns, col) {
			t.Errorf("stageRunColumns missing %q", col)
		}
	}
	for _, col := range []string{"id", "stage_run_id", "workspace_id", "name", "agent_id", "status", "branch_name", "pr_url", "step_count", "cost_usd"} {
		if !strings.Contains(taskRunColumns, col) {
			t.Errorf("taskRunColumns missing %q", col)
		}
	}
}
