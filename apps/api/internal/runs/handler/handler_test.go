package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	temporalclient "go.temporal.io/sdk/client"

	approvalsdomain "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/approvals/domain"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/identity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/domain"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/statemachine"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// --- fakes ---

type fakeRepo struct {
	runs    []*domain.Run
	listErr error

	detail *domain.RunDetail
	getErr error

	stages    []*domain.StageRun
	stagesErr error

	tasks    []*domain.TaskRun
	tasksErr error

	gotStatus  string
	gotOutcome string
}

func (f *fakeRepo) List(_ context.Context, status, outcome string) ([]*domain.Run, error) {
	f.gotStatus, f.gotOutcome = status, outcome
	return f.runs, f.listErr
}

func (f *fakeRepo) Get(context.Context, uuid.UUID) (*domain.RunDetail, error) {
	return f.detail, f.getErr
}

func (f *fakeRepo) ListStages(context.Context, uuid.UUID) ([]*domain.StageRun, error) {
	return f.stages, f.stagesErr
}

func (f *fakeRepo) ListTasks(context.Context, uuid.UUID) ([]*domain.TaskRun, error) {
	return f.tasks, f.tasksErr
}

type fakeWorkflow struct {
	executeErr error
	signalErr  error
	cancelErr  error

	executeCalls int
	signalCalls  int
	cancelCalls  int
	lastExecID   string
	lastQueue    string
	lastExecOpts temporalclient.StartWorkflowOptions
	lastExecArg  interface{}
	lastSignalID string
	lastSignal   string
	lastArg      interface{}

	lastCancelWorkflowID string
	lastCancelRunID      string
}

func (f *fakeWorkflow) ExecuteWorkflow(_ context.Context, options temporalclient.StartWorkflowOptions, _ interface{}, args ...interface{}) (temporalclient.WorkflowRun, error) {
	f.executeCalls++
	f.lastExecID = options.ID
	f.lastQueue = options.TaskQueue
	f.lastExecOpts = options
	if len(args) > 0 {
		f.lastExecArg = args[0]
	}
	return nil, f.executeErr
}

func (f *fakeWorkflow) SignalWorkflow(_ context.Context, workflowID, _ string, signalName string, arg interface{}) error {
	f.signalCalls++
	f.lastSignalID = workflowID
	f.lastSignal = signalName
	f.lastArg = arg
	return f.signalErr
}

func (f *fakeWorkflow) CancelWorkflow(_ context.Context, workflowID, runID string) error {
	f.cancelCalls++
	f.lastCancelWorkflowID = workflowID
	f.lastCancelRunID = runID
	return f.cancelErr
}

type fakeProvider struct {
	client WorkflowClient
	err    error
}

func (p *fakeProvider) Get() (WorkflowClient, error) {
	if p.err != nil {
		return nil, p.err
	}
	return p.client, nil
}

type fakeResolver struct {
	versions ResolvedVersions
	err      error
}

func (r *fakeResolver) Resolve(context.Context, string, string) (ResolvedVersions, error) {
	return r.versions, r.err
}

// fakeApprovalRow mirrors the approvals row subset the kill expiry touches.
type fakeApprovalRow struct {
	id          uuid.UUID
	runID       uuid.UUID
	workflowID  string
	gateName    string
	requestedBy uuid.UUID
	riskLevel   string
	status      string
}

// fakeApprovalExpirer mirrors ExpirePendingByRun: only pending rows of the run
// transition to expired and are returned; every other row is untouched.
type fakeApprovalExpirer struct {
	rows      []*fakeApprovalRow
	err       error
	calls     int
	lastRunID uuid.UUID
	onExpire  func()
}

func (f *fakeApprovalExpirer) ExpirePendingByRun(_ context.Context, runID uuid.UUID) ([]*approvalsdomain.ExpiredApproval, error) {
	f.calls++
	f.lastRunID = runID
	if f.onExpire != nil {
		f.onExpire()
	}
	if f.err != nil {
		return nil, f.err
	}
	var out []*approvalsdomain.ExpiredApproval
	for _, row := range f.rows {
		if row.runID != runID || row.status != "pending" {
			continue
		}
		row.status = "expired"
		out = append(out, &approvalsdomain.ExpiredApproval{
			ID:          row.id,
			WorkflowID:  row.workflowID,
			GateName:    row.gateName,
			RequestedBy: row.requestedBy,
			RiskLevel:   row.riskLevel,
		})
	}
	return out, nil
}

// failActionAuditor forwards every event to inner except the configured action,
// which fails; it proves the approval_expired audit is not fail-closed.
type failActionAuditor struct {
	inner      sdkaudit.Auditor
	failAction string
	failed     bool
}

func (a *failActionAuditor) Log(ctx context.Context, ev sdkaudit.Event) error {
	if ev.Action == a.failAction {
		a.failed = true
		return errors.New("audit sink down")
	}
	return a.inner.Log(ctx, ev)
}

// --- helpers ---

func loadTestContract(t *testing.T) *statemachine.Contract {
	t.Helper()
	path, err := statemachine.LocateContract()
	if err != nil {
		t.Fatalf("LocateContract: %v", err)
	}
	c, err := statemachine.LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	return c
}

// newHandlerWithAudit builds the handler under test with a real audit logger
// backed by the in-memory chain store, so a test can read the exact records the
// handler appended (action, idempotency key, actor, details) without a database.
func newHandlerWithAudit(t *testing.T, repo *fakeRepo, wf *fakeWorkflow, provider *fakeProvider, resolver *fakeResolver) (*RunHandler, *statemachine.Contract, *sdkaudit.MemoryStore) {
	t.Helper()
	return newHandlerWithAuditAndApprovals(t, repo, wf, provider, resolver, &fakeApprovalExpirer{})
}

func newHandlerWithAuditAndApprovals(t *testing.T, repo *fakeRepo, wf *fakeWorkflow, provider *fakeProvider, resolver *fakeResolver, approvals ApprovalExpirer) (*RunHandler, *statemachine.Contract, *sdkaudit.MemoryStore) {
	t.Helper()
	contract := loadTestContract(t)
	if provider == nil {
		provider = &fakeProvider{client: wf}
	}
	if resolver == nil {
		resolver = &fakeResolver{versions: ResolvedVersions{TeamVersion: "1.0.0", ProcessVersion: "1.0.0"}}
	}
	auditStore := &sdkaudit.MemoryStore{}
	return NewRunHandler(repo, provider, resolver, contract, "ai-sdlc-factory",
		sdkaudit.NewLoggerWithStore(auditStore), approvals), contract, auditStore
}

func newHandler(t *testing.T, repo *fakeRepo, wf *fakeWorkflow, provider *fakeProvider, resolver *fakeResolver) (*RunHandler, *statemachine.Contract) {
	t.Helper()
	h, contract, _ := newHandlerWithAudit(t, repo, wf, provider, resolver)
	return h, contract
}

func newTestRouter(h *RunHandler) http.Handler {
	r := chi.NewRouter()
	r.Get("/api/v1/runs", h.List)
	r.Post("/api/v1/runs", h.Create)
	r.Get("/api/v1/runs/{id}", h.Get)
	r.Post("/api/v1/runs/{id}/transitions", h.CreateTransition)
	r.Post("/api/v1/runs/{id}/kill", h.KillRun)
	r.Get("/api/v1/runs/{id}/stages", h.ListStages)
	r.Get("/api/v1/stages/{id}/tasks", h.ListTasks)
	return r
}

func doRequest(router http.Handler, method, target string, body string, withIdentity bool) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = bytes.NewBufferString(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if withIdentity {
		req = req.WithContext(identity.WithTenant(req.Context(),
			uuid.MustParse("11111111-1111-1111-1111-111111111111"),
			uuid.MustParse("22222222-2222-2222-2222-222222222222")))
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out
}

const createBody = `{"name":"Run A","team_name":"core","process_name":"sdlc","idempotency_key":"cmd-1"}`

// --- Create ---

func TestCreate_201StartsWorkflowWithDerivedRunID(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	wf := &fakeWorkflow{}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", createBody, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	ws := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	wantRunID := runs.RunID(ws, "cmd-1")
	if got := rec.Header().Get("Location"); got != "/api/v1/runs/"+wantRunID.String() {
		t.Errorf("Location = %q, want /api/v1/runs/%s", got, wantRunID)
	}
	if wf.executeCalls != 1 {
		t.Fatalf("ExecuteWorkflow calls = %d, want 1", wf.executeCalls)
	}
	if wf.lastExecID != "run-"+wantRunID.String() {
		t.Errorf("workflow ID = %q, want run-%s", wf.lastExecID, wantRunID)
	}
	if wf.lastQueue != "ai-sdlc-factory" {
		t.Errorf("task queue = %q, want ai-sdlc-factory", wf.lastQueue)
	}
	input, ok := wf.lastExecArg.(runInput)
	if !ok {
		t.Fatalf("workflow arg type = %T, want runInput", wf.lastExecArg)
	}
	if input.RunID != wantRunID {
		t.Errorf("RunInput.RunID = %s, want %s (R0 defense-in-depth)", input.RunID, wantRunID)
	}
	if len(input.SpecsSnapshot) == 0 {
		t.Error("SpecsSnapshot must be pinned on the run input")
	}
	// MN-3: verify IDReusePolicy is set to allow duplicates only for failed runs.
	if opts := wf.lastExecOpts; opts.WorkflowIDReusePolicy != enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY {
		t.Errorf("WorkflowIDReusePolicy = %v, want ALLOW_DUPLICATE_FAILED_ONLY", opts.WorkflowIDReusePolicy)
	}
	run := decode[domain.Run](t, rec)
	if run.ID != wantRunID || run.Status != "idea" || run.Outcome != "running" {
		t.Errorf("created run = %#v", run)
	}
}

// TestCreate_ProjectsBudgetFields verifies that the team budget resolved from
// the registry is projected onto the started workflow input (issue #197):
// run/day limits, the task-level pair and the documented defaults.
func TestCreate_ProjectsBudgetFields(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	wf := &fakeWorkflow{}
	resolver := &fakeResolver{versions: ResolvedVersions{
		TeamVersion:       "1.0.0",
		ProcessVersion:    "1.0.0",
		MaxCostUSD:        50.0,
		MaxSteps:          500,
		DayMaxCostUSD:     200.0,
		DefaultMaxCostUSD: 5.0,
		DefaultMaxSteps:   100,
	}}
	h, _ := newHandler(t, repo, wf, nil, resolver)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", createBody, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	input, ok := wf.lastExecArg.(runInput)
	if !ok {
		t.Fatalf("workflow arg type = %T, want runInput", wf.lastExecArg)
	}
	type budgetFields struct {
		cost, day, defCost float64
		steps, defSteps    int
	}
	got := budgetFields{input.MaxCostUSD, input.DayMaxCostUSD, input.DefaultMaxCostUSD, input.MaxSteps, input.DefaultMaxSteps}
	want := budgetFields{50.0, 200.0, 5.0, 500, 100}
	if got != want {
		t.Errorf("budget projection = %+v, want %+v", got, want)
	}
}

func TestCreate_409WhenRunExists(t *testing.T) {
	existing := &domain.RunDetail{Run: domain.Run{ID: uuid.New()}}
	repo := &fakeRepo{detail: existing}
	wf := &fakeWorkflow{}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", createBody, true)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if wf.executeCalls != 0 {
		t.Error("a duplicate create must not start a second workflow")
	}
}

func TestCreate_409WhenWorkflowAlreadyStarted(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	wf := &fakeWorkflow{executeErr: &serviceerror.WorkflowExecutionAlreadyStarted{Message: "already", RunId: "run"}}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", createBody, true)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
}

func TestCreate_422Validation(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	wf := &fakeWorkflow{}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs",
		`{"name":"Run","team_name":"core","process_name":"sdlc"}`, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body.String())
	}
	if wf.executeCalls != 0 {
		t.Error("an invalid create must not start a workflow")
	}
}

func TestCreate_422UnknownTeam(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	wf := &fakeWorkflow{}
	resolver := &fakeResolver{err: ErrUnknownTeam}
	h, _ := newHandler(t, repo, wf, nil, resolver)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", createBody, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body.String())
	}
}

func TestCreate_500ResolverError(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	wf := &fakeWorkflow{}
	resolver := &fakeResolver{err: errors.New("database down")}
	h, _ := newHandler(t, repo, wf, nil, resolver)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", createBody, true)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
	}
}

func TestCreate_503WhenTemporalUnavailable(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	provider := &fakeProvider{err: errors.New("connection refused")}
	h, _ := newHandler(t, repo, &fakeWorkflow{}, provider, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", createBody, true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

func TestCreate_503WhenExecuteFails(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	wf := &fakeWorkflow{executeErr: errors.New("unavailable")}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", createBody, true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

func TestCreate_400InvalidBody(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	h, _ := newHandler(t, repo, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", `{`, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestCreate_400MissingIdentity(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	h, _ := newHandler(t, repo, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs", createBody, false)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// --- CreateTransition ---

func legalRun() *domain.RunDetail {
	return &domain.RunDetail{Run: domain.Run{ID: uuid.New(), Status: "idea", Outcome: "running"}}
}

func TestCreateTransition_202SendsSignal(t *testing.T) {
	detail := legalRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/transitions",
		`{"to":"research","reason":"kickoff","actor":"agent:33333333-3333-3333-3333-333333333333"}`, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	if wf.signalCalls != 1 {
		t.Fatalf("SignalWorkflow calls = %d, want 1", wf.signalCalls)
	}
	if wf.lastSignalID != "run-"+detail.ID.String() {
		t.Errorf("signal workflow ID = %q, want run-%s", wf.lastSignalID, detail.ID)
	}
	if wf.lastSignal != TransitionSignalName {
		t.Errorf("signal name = %q, want %q", wf.lastSignal, TransitionSignalName)
	}
	signal, ok := wf.lastArg.(transitionSignal)
	if !ok {
		t.Fatalf("signal payload type = %T, want transitionSignal", wf.lastArg)
	}
	if signal.To != "research" || signal.Reason != "kickoff" ||
		signal.Actor != "agent:33333333-3333-3333-3333-333333333333" {
		t.Errorf("signal payload = %#v", signal)
	}
	accepted := decode[domain.TransitionAccepted](t, rec)
	if accepted.Status != "accepted" || accepted.RunID != detail.ID || accepted.To != "research" {
		t.Errorf("accepted body = %#v", accepted)
	}
}

func TestCreateTransition_DefaultActorIsPrincipal(t *testing.T) {
	detail := legalRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/transitions",
		`{"to":"research"}`, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	signal := wf.lastArg.(transitionSignal)
	if signal.Actor != "human:22222222-2222-2222-2222-222222222222" {
		t.Errorf("actor = %q, want the authenticated principal", signal.Actor)
	}
}

func TestCreateTransition_409IllegalDoesNotSignal(t *testing.T) {
	detail := legalRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/transitions",
		`{"to":"qa"}`, true)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if wf.signalCalls != 0 {
		t.Fatalf("SignalWorkflow calls = %d, want 0: an illegal transition must not reach the workflow", wf.signalCalls)
	}
}

func TestCreateTransition_409ScheduledDoesNotSignal(t *testing.T) {
	// Transition 3.14 (monitoring -> research) has the scheduled initiator: it
	// is timer-owned, so the API rejects it with 409 before any signal is sent,
	// exactly like an illegal pair.
	detail := &domain.RunDetail{Run: domain.Run{ID: uuid.New(), Status: "monitoring", Outcome: "running"}}
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/transitions",
		`{"to":"research"}`, true)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if wf.signalCalls != 0 {
		t.Fatalf("SignalWorkflow calls = %d, want 0: a scheduled transition must not reach the workflow", wf.signalCalls)
	}
}

func TestCreateTransition_404RunNotFound(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	wf := &fakeWorkflow{}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+uuid.NewString()+"/transitions",
		`{"to":"research"}`, true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTransition_400InvalidID(t *testing.T) {
	h, _ := newHandler(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/not-a-uuid/transitions",
		`{"to":"research"}`, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTransition_400InvalidBody(t *testing.T) {
	h, _ := newHandler(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+uuid.NewString()+"/transitions",
		`{"to":`, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTransition_422InvalidState(t *testing.T) {
	h, _ := newHandler(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+uuid.NewString()+"/transitions",
		`{"to":"done"}`, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTransition_422InvalidActor(t *testing.T) {
	h, _ := newHandler(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+uuid.NewString()+"/transitions",
		`{"to":"research","actor":"bot:x"}`, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTransition_503TemporalUnavailable(t *testing.T) {
	detail := legalRun()
	repo := &fakeRepo{detail: detail}
	provider := &fakeProvider{err: errors.New("connection refused")}
	h, _ := newHandler(t, repo, &fakeWorkflow{}, provider, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/transitions",
		`{"to":"research"}`, true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTransition_503SignalFails(t *testing.T) {
	detail := legalRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{signalErr: errors.New("unavailable")}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/transitions",
		`{"to":"research"}`, true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTransition_409SignalNotFound(t *testing.T) {
	// SignalWorkflow returns serviceerror.NotFound when the workflow execution
	// is already completed or never existed. This is a client-side conflict
	// (not a Temporal outage), so the handler returns 409.
	detail := legalRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{signalErr: serviceerror.NewNotFound("workflow execution already completed")}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/transitions",
		`{"to":"research"}`, true)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	// Signal was attempted (fake incremented counter) but the transition is not accepted.
	if wf.signalCalls != 1 {
		t.Errorf("SignalWorkflow was called = %d (signal attempted), but transition must not be accepted", wf.signalCalls)
	}
	// Body must NOT contain an accepted transition response.
	var accepted domain.TransitionAccepted
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err == nil && accepted.Status == "accepted" {
		t.Error("response body should not contain accepted transition for NotFound signal error")
	}
}

func TestCreateTransition_503SignalUnavailable(t *testing.T) {
	// Temporal Unavailable (connection/timeout) → 503, not 409.
	detail := legalRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{signalErr: serviceerror.NewUnavailable("connection refused")}
	h, _ := newHandler(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/transitions",
		`{"to":"research"}`, true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

// TestTransitionContractParity is the contract test of the handler validator:
// every API-forwardable transition of sdlc_transitions.json (14 of the 15 rows)
// is accepted (202 and a signal), so the handler guard cannot drift from the
// JSON table. The scheduled row (3.14) is covered by the 409 test above.
func TestTransitionContractParity(t *testing.T) {
	contract := loadTestContract(t)
	apiTriggerable := 0
	for _, tr := range contract.Transitions {
		if !statemachine.IsAPIForwardable(tr) {
			continue
		}
		apiTriggerable++
		t.Run(tr.ID, func(t *testing.T) {
			detail := &domain.RunDetail{Run: domain.Run{ID: uuid.New(), Status: tr.From, Outcome: "running"}}
			repo := &fakeRepo{detail: detail}
			wf := &fakeWorkflow{}
			h := NewRunHandler(repo, &fakeProvider{client: wf}, &fakeResolver{}, contract, "q", sdkaudit.Nop(), nil)
			router := newTestRouter(h)

			rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/transitions",
				`{"to":"`+tr.To+`"}`, true)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("transition %s (%s -> %s) status = %d, want 202: %s",
					tr.ID, tr.From, tr.To, rec.Code, rec.Body.String())
			}
			if wf.signalCalls != 1 {
				t.Fatalf("transition %s did not signal the workflow", tr.ID)
			}
		})
	}
	if apiTriggerable != 14 {
		t.Fatalf("API-triggerable transitions = %d, want 14", apiTriggerable)
	}
}

// --- reads ---

func TestList_OKAndFilters(t *testing.T) {
	repo := &fakeRepo{runs: []*domain.Run{{ID: uuid.New(), Status: "idea", Outcome: "running"}}}
	h, _ := newHandler(t, repo, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodGet, "/api/v1/runs?status=idea&outcome=running", "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if repo.gotStatus != "idea" || repo.gotOutcome != "running" {
		t.Errorf("filters = %q/%q, want idea/running", repo.gotStatus, repo.gotOutcome)
	}
	if got := decode[[]domain.Run](t, rec); len(got) != 1 {
		t.Errorf("body has %d runs, want 1", len(got))
	}
}

func TestList_EmptyIsArray(t *testing.T) {
	h, _ := newHandler(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodGet, "/api/v1/runs", "", true)
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("empty list body = %q, want []", rec.Body.String())
	}
}

func TestList_400InvalidStatus(t *testing.T) {
	h, _ := newHandler(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)
	rec := doRequest(router, http.MethodGet, "/api/v1/runs?status=done", "", true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestList_400InvalidOutcome(t *testing.T) {
	h, _ := newHandler(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)
	rec := doRequest(router, http.MethodGet, "/api/v1/runs?outcome=done", "", true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestList_500RepositoryError(t *testing.T) {
	h, _ := newHandler(t, &fakeRepo{listErr: errors.New("boom")}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)
	rec := doRequest(router, http.MethodGet, "/api/v1/runs", "", true)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

func TestGet_OKAndNotFound(t *testing.T) {
	detail := legalRun()
	repo := &fakeRepo{detail: detail}
	h, _ := newHandler(t, repo, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodGet, "/api/v1/runs/"+detail.ID.String(), "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := decode[domain.RunDetail](t, rec); got.ID != detail.ID {
		t.Errorf("run ID = %s, want %s", got.ID, detail.ID)
	}

	repo.getErr = domain.ErrNotFound
	rec = doRequest(router, http.MethodGet, "/api/v1/runs/"+uuid.NewString(), "", true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestGet_400InvalidID(t *testing.T) {
	h, _ := newHandler(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)
	rec := doRequest(router, http.MethodGet, "/api/v1/runs/nope", "", true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestListStages_OKAndNotFound(t *testing.T) {
	repo := &fakeRepo{stages: []*domain.StageRun{{ID: uuid.New()}}}
	h, _ := newHandler(t, repo, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodGet, "/api/v1/runs/"+uuid.NewString()+"/stages", "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	repo.stagesErr = domain.ErrNotFound
	rec = doRequest(router, http.MethodGet, "/api/v1/runs/"+uuid.NewString()+"/stages", "", true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestListTasks_OKAndNotFound(t *testing.T) {
	repo := &fakeRepo{tasks: []*domain.TaskRun{{ID: uuid.New()}}}
	h, _ := newHandler(t, repo, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodGet, "/api/v1/stages/"+uuid.NewString()+"/tasks", "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	repo.tasksErr = domain.ErrNotFound
	rec = doRequest(router, http.MethodGet, "/api/v1/stages/"+uuid.NewString()+"/tasks", "", true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// --- validation helpers ---

func TestValidateCreate(t *testing.T) {
	cases := map[string]domain.CreateRunRequest{
		"missing name":        {TeamName: "t", ProcessName: "p", IdempotencyKey: "k"},
		"missing team":        {Name: "n", ProcessName: "p", IdempotencyKey: "k"},
		"missing process":     {Name: "n", TeamName: "t", IdempotencyKey: "k"},
		"missing idempotency": {Name: "n", TeamName: "t", ProcessName: "p"},
		"long name":           {Name: strings.Repeat("a", 257), TeamName: "t", ProcessName: "p", IdempotencyKey: "k"},
		"long team":           {Name: "n", TeamName: strings.Repeat("a", 129), ProcessName: "p", IdempotencyKey: "k"},
		"long process":        {Name: "n", TeamName: "t", ProcessName: strings.Repeat("a", 129), IdempotencyKey: "k"},
		"long key":            {Name: "n", TeamName: "t", ProcessName: "p", IdempotencyKey: strings.Repeat("a", 257)},
		"long goal":           {Name: "n", TeamName: "t", ProcessName: "p", IdempotencyKey: "k", Goal: strings.Repeat("a", 4097)},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			if details := validateCreate(&req); len(details) == 0 {
				t.Fatal("validateCreate() returned no details, want a validation error")
			}
		})
	}
	valid := domain.CreateRunRequest{Name: "n", TeamName: "t", ProcessName: "p", IdempotencyKey: "k"}
	if details := validateCreate(&valid); len(details) != 0 {
		t.Errorf("validateCreate(valid) = %v, want none", details)
	}
}

func TestBuildSnapshot(t *testing.T) {
	snapshot, err := buildSnapshot(ResolvedVersions{
		TeamVersion:    "1.2.3",
		ProcessVersion: "4.5.6",
		RoleVersions:   []RoleVersion{{Name: "dev", Version: "1.0.0"}},
	})
	if err != nil {
		t.Fatalf("buildSnapshot: %v", err)
	}
	var decoded specsSnapshot
	if err := json.Unmarshal(snapshot, &decoded); err != nil {
		t.Fatalf("snapshot is not valid JSON: %v", err)
	}
	if decoded.TeamVersion != "1.2.3" || decoded.ProcessVersion != "4.5.6" || len(decoded.RoleVersions) != 1 {
		t.Errorf("snapshot = %#v", decoded)
	}
}

// TestBuildSnapshot_Shape pins the specs_snapshot JSON shape: exactly the
// version fields, no budget keys. The snapshot is a contract artifact
// (ADR-027 point 6); leaking budget fields into it would silently change the
// pinned shape (issue #197).
func TestBuildSnapshot_Shape(t *testing.T) {
	snapshot, err := buildSnapshot(ResolvedVersions{
		TeamVersion:    "1.2.3",
		ProcessVersion: "4.5.6",
		RoleVersions:   []RoleVersion{{Name: "dev", Version: "1.0.0"}},
		// Budget fields are present on the resolver result but must not be
		// serialized into the snapshot.
		MaxCostUSD:        50.0,
		MaxSteps:          500,
		DayMaxCostUSD:     200.0,
		DefaultMaxCostUSD: 5.0,
		DefaultMaxSteps:   100,
	})
	if err != nil {
		t.Fatalf("buildSnapshot: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(snapshot, &decoded); err != nil {
		t.Fatalf("snapshot is not valid JSON: %v", err)
	}
	want := []string{"process_version", "role_versions", "team_version"}
	if len(decoded) != len(want) {
		t.Fatalf("snapshot keys = %v, want exactly %v", keysOf(decoded), want)
	}
	for _, key := range want {
		if _, ok := decoded[key]; !ok {
			t.Errorf("snapshot is missing key %q", key)
		}
	}
	for _, key := range []string{
		"max_cost_usd", "max_steps", "day_max_cost_usd",
		"default_max_cost_usd", "default_max_steps",
	} {
		if _, ok := decoded[key]; ok {
			t.Errorf("snapshot must not contain budget key %q", key)
		}
	}
}

// keysOf returns the sorted keys of a decoded JSON object.
func keysOf(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestRunInput_BudgetWireKeys pins the JSON wire keys of the five budget fields
// on runInput. The API and the worker (workflow.RunInput) are separate modules
// that share the wire contract by convention, so a renamed tag would silently
// decode to zero in the worker and trip the TaskRunInput InvalidInput guard
// (max_steps/max_cost_usd must be positive) on every production run (issue
// #197). Mirrors TestBuildSnapshot_Shape.
func TestRunInput_BudgetWireKeys(t *testing.T) {
	input := runInput{
		MaxCostUSD:        50.0,
		MaxSteps:          500,
		DayMaxCostUSD:     200.0,
		DefaultMaxCostUSD: 5.0,
		DefaultMaxSteps:   100,
	}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal runInput: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("runInput is not valid JSON: %v", err)
	}
	// Remove every non-budget wire key (uuid.UUID zero values are arrays and are
	// not omitted by encoding/json), so the remaining key set is exactly the five
	// budget wire keys.
	for _, key := range []string{
		"workspace_id", "run_id", "idempotency_key", "name", "goal",
		"requested_by", "specs_snapshot",
	} {
		delete(decoded, key)
	}
	want := []string{
		"day_max_cost_usd", "default_max_cost_usd", "default_max_steps",
		"max_cost_usd", "max_steps",
	}
	if got := keysOf(decoded); !reflect.DeepEqual(got, want) {
		t.Errorf("budget wire keys = %v, want exactly %v", got, want)
	}
}

// --- KillRun ---

var (
	killTestWorkspaceID = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	killTestAuthorID    = uuid.MustParse("22222222-2222-2222-2222-222222222222")
)

// runningRun returns a non-terminal run the kill switch may target.
func runningRun() *domain.RunDetail {
	return &domain.RunDetail{Run: domain.Run{ID: uuid.New(), Status: "build", Outcome: "running"}}
}

// TestKillRun_202HappyPathCancelAndAudit proves the happy path: the cancel is
// sent exactly once and a run_killed audit event is appended with the expected
// action, idempotency key, actor and details (ADR-028 §5).
func TestKillRun_202HappyPathCancelAndAudit(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	h, _, auditStore := newHandlerWithAudit(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill",
		`{"reason":"emergency stop"}`, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	if wf.cancelCalls != 1 {
		t.Fatalf("CancelWorkflow calls = %d, want 1", wf.cancelCalls)
	}
	if wf.lastCancelWorkflowID != "run-"+detail.ID.String() {
		t.Errorf("cancel workflow ID = %q, want run-%s", wf.lastCancelWorkflowID, detail.ID)
	}
	accepted := decode[domain.KillAccepted](t, rec)
	if accepted.Status != "terminating" || accepted.RunID != detail.ID {
		t.Errorf("accepted body = %#v", accepted)
	}

	records := auditStore.Records(killTestWorkspaceID)
	if len(records) != 1 {
		t.Fatalf("audit records = %d, want 1", len(records))
	}
	rec0 := records[0]
	if rec0.Action != sdkaudit.ActionRunKilled {
		t.Errorf("audit action = %q, want %q", rec0.Action, sdkaudit.ActionRunKilled)
	}
	if want := sdkaudit.ActionRunKilled + ":" + detail.ID.String(); rec0.IdempotencyKey != want {
		t.Errorf("audit idempotency key = %q, want %q", rec0.IdempotencyKey, want)
	}
	if want := sdkaudit.ActorPrefixHuman + killTestAuthorID.String(); rec0.ActorID != want {
		t.Errorf("audit actor = %q, want %q", rec0.ActorID, want)
	}
	details := rec0.DetailsMap()
	if details["run_id"] != detail.ID.String() {
		t.Errorf("details.run_id = %v, want %s", details["run_id"], detail.ID)
	}
	if details["workflow_id"] != "run-"+detail.ID.String() {
		t.Errorf("details.workflow_id = %v, want run-%s", details["workflow_id"], detail.ID)
	}
	if details["reason"] != "emergency stop" {
		t.Errorf("details.reason = %v, want emergency stop", details["reason"])
	}
	if details["previous_status"] != "build" {
		t.Errorf("details.previous_status = %v, want build", details["previous_status"])
	}
	if details["actor"] != sdkaudit.ActorPrefixHuman+killTestAuthorID.String() {
		t.Errorf("details.actor = %v, want the authenticated principal", details["actor"])
	}
}

// TestKillRun_404RunNotFound proves an unknown run is 404 and nothing is
// cancelled or audited.
func TestKillRun_404RunNotFound(t *testing.T) {
	repo := &fakeRepo{getErr: domain.ErrNotFound}
	wf := &fakeWorkflow{}
	h, _, auditStore := newHandlerWithAudit(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+uuid.NewString()+"/kill", "", true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	if wf.cancelCalls != 0 {
		t.Errorf("CancelWorkflow calls = %d, want 0", wf.cancelCalls)
	}
	if auditStore.Count() != 0 {
		t.Errorf("audit records = %d, want 0", auditStore.Count())
	}
}

// TestKillRun_409TemporalNotFound proves a Temporal NotFound (workflow already
// closed) maps to 409, mirroring CreateTransition (ADR-028 §5).
func TestKillRun_409TemporalNotFound(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{cancelErr: serviceerror.NewNotFound("workflow execution already completed")}
	h, _, _ := newHandlerWithAudit(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if wf.cancelCalls != 1 {
		t.Errorf("CancelWorkflow calls = %d, want 1 (attempted, then mapped to 409)", wf.cancelCalls)
	}
}

// TestKillRun_503TemporalUnavailable proves a Temporal outage maps to 503.
func TestKillRun_503TemporalUnavailable(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{cancelErr: serviceerror.NewUnavailable("connection refused")}
	h, _, _ := newHandlerWithAudit(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

// TestKillRun_503ProviderUnavailable proves a provider (dial) failure maps to 503.
func TestKillRun_503ProviderUnavailable(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	provider := &fakeProvider{err: errors.New("connection refused")}
	h, _, _ := newHandlerWithAudit(t, repo, &fakeWorkflow{}, provider, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

// TestKillRun_AuditFailureIsFailClosed proves the audit is fail-closed: an audit
// error returns 500 and the cancel is NEVER sent (ADR-028 §5).
func TestKillRun_AuditFailureIsFailClosed(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	h, _, auditStore := newHandlerWithAudit(t, repo, wf, nil, nil)
	auditStore.FailWith(errors.New("audit database down"))
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	if wf.cancelCalls != 0 {
		t.Fatalf("CancelWorkflow calls = %d, want 0: audit must be fail-closed", wf.cancelCalls)
	}
}

// TestKillRun_RepeatedIsIdempotent proves a second kill during the terminating
// window returns 202 again: the run row still reads outcome='running' until the
// workflow writes 'cancelled', and the Temporal Cancel call is idempotent
// (ADR-028 §5).
func TestKillRun_RepeatedIsIdempotent(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	h, _, _ := newHandlerWithAudit(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	target := "/api/v1/runs/" + detail.ID.String() + "/kill"
	first := doRequest(router, http.MethodPost, target, "", true)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first kill status = %d, want 202: %s", first.Code, first.Body.String())
	}
	second := doRequest(router, http.MethodPost, target, "", true)
	if second.Code != http.StatusAccepted {
		t.Fatalf("second kill status = %d, want 202 (idempotent): %s", second.Code, second.Body.String())
	}
	if wf.cancelCalls != 2 {
		t.Errorf("CancelWorkflow calls = %d, want 2 (idempotent repeat)", wf.cancelCalls)
	}
}

// TestKillRun_ExpiresPendingApprovalsAfterCancel proves expiry runs after the
// cancel, only pending rows of the run flip to expired, and one
// approval_expired audit event is appended per expired row (ADR-028 §5).
func TestKillRun_ExpiresPendingApprovalsAfterCancel(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	requester := uuid.New()
	newRow := func(runID uuid.UUID, status string) *fakeApprovalRow {
		return &fakeApprovalRow{id: uuid.New(), runID: runID, workflowID: "run-" + runID.String(),
			gateName: "human_approval", requestedBy: requester, riskLevel: "R3", status: status}
	}
	pending := newRow(detail.ID, "pending")
	rows := []*fakeApprovalRow{pending, newRow(detail.ID, "approved"), newRow(detail.ID, "rejected"),
		newRow(detail.ID, "expired"), newRow(uuid.New(), "pending")}
	var order []string
	expirer := &fakeApprovalExpirer{rows: rows, onExpire: func() { order = append(order, "expire") }}
	wf := &cancellingWorkflow{fakeWorkflow: &fakeWorkflow{}, onCancel: func() { order = append(order, "cancel") }}
	h, _, auditStore := newHandlerWithAuditAndApprovals(t, repo, wf.fakeWorkflow, &fakeProvider{client: wf}, nil, expirer)
	router := newTestRouter(h)
	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	if !reflect.DeepEqual(order, []string{"cancel", "expire"}) {
		t.Errorf("call order = %v, want [cancel expire]", order)
	}
	if expirer.calls != 1 || expirer.lastRunID != detail.ID {
		t.Errorf("expirer calls = %d, last run = %s, want 1 / %s", expirer.calls, expirer.lastRunID, detail.ID)
	}
	for i, want := range []string{"expired", "approved", "rejected", "expired", "pending"} {
		if rows[i].status != want {
			t.Errorf("row %d status = %q, want %q", i, rows[i].status, want)
		}
	}
	records := auditStore.Records(killTestWorkspaceID)
	if len(records) != 2 {
		t.Fatalf("audit records = %d, want 2 (run_killed + approval_expired)", len(records))
	}
	var expiredRec *sdkaudit.Record
	for i := range records {
		if records[i].Action == sdkaudit.ActionApprovalExpired {
			expiredRec = &records[i]
		}
	}
	if expiredRec == nil {
		t.Fatalf("approval_expired audit record missing: %+v", records)
	}
	if expiredRec.ActorID != "system:api" ||
		expiredRec.IdempotencyKey != "approval_expired:"+pending.id.String() ||
		expiredRec.ResourceID != pending.id.String() {
		t.Errorf("approval_expired envelope = actor %q, key %q, resource %q",
			expiredRec.ActorID, expiredRec.IdempotencyKey, expiredRec.ResourceID)
	}
	details := expiredRec.DetailsMap()
	wantDetails := map[string]any{
		"approval_id": pending.id.String(), "run_id": detail.ID.String(),
		"workflow_id": "run-" + detail.ID.String(), "gate_name": "human_approval",
		"requested_by": requester.String(), "risk_level": "R3", "previous_status": "pending",
		"trigger": "run_killed", "kill_idempotency_key": "run_killed:" + detail.ID.String(),
		"killed_by": sdkaudit.ActorPrefixHuman + killTestAuthorID.String(),
	}
	for key, want := range wantDetails {
		if got := details[key]; got != want {
			t.Errorf("approval_expired details[%q] = %v, want %v", key, got, want)
		}
	}
}

// TestKillRun_ExpiryNoPendingApprovalsIsNoOp proves a killed run without
// pending approvals is a no-op: only run_killed is audited.
func TestKillRun_ExpiryNoPendingApprovalsIsNoOp(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	rows := []*fakeApprovalRow{
		{id: uuid.New(), runID: detail.ID, status: "approved"},
		{id: uuid.New(), runID: uuid.New(), status: "pending"},
	}
	expirer := &fakeApprovalExpirer{rows: rows}
	h, _, auditStore := newHandlerWithAuditAndApprovals(t, repo, &fakeWorkflow{}, nil, nil, expirer)
	router := newTestRouter(h)
	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	if expirer.calls != 1 {
		t.Errorf("expirer calls = %d, want 1", expirer.calls)
	}
	if rows[0].status != "approved" || rows[1].status != "pending" {
		t.Errorf("row statuses = [%s %s], want [approved pending]", rows[0].status, rows[1].status)
	}
	records := auditStore.Records(killTestWorkspaceID)
	if len(records) != 1 || records[0].Action != sdkaudit.ActionRunKilled {
		t.Errorf("audit records = %+v, want only run_killed", records)
	}
}

// terminatingWindowWorkflow is a stateful fake of a Temporal execution in the
// terminating window: the first accepted CancelWorkflow marks the execution
// cancelling while the run row stays outcome='running'; a second
// CancelWorkflow asserts that the execution is already cancelling and accepts
// again (idempotent cancel). Each accepted cancel appends "cancel" to order.
type terminatingWindowWorkflow struct {
	*fakeWorkflow
	t          *testing.T
	cancelling bool
	order      *[]string
}

func (w *terminatingWindowWorkflow) CancelWorkflow(ctx context.Context, workflowID, runID string) error {
	if w.cancelCalls > 0 && !w.cancelling {
		w.t.Errorf("CancelWorkflow call %d: execution is not cancelling", w.cancelCalls+1)
		return errors.New("terminating-window fake: execution is not cancelling")
	}
	if err := w.fakeWorkflow.CancelWorkflow(ctx, workflowID, runID); err != nil {
		return err
	}
	w.cancelling = true
	if w.order != nil {
		*w.order = append(*w.order, "cancel")
	}
	return nil
}

// TestKillRun_RepeatedKillExpiresIdempotentlyOnTerminatingPath proves the
// terminating-window re-kill path against a stateful fake: the first cancel
// marks the execution cancelling while the run row stays outcome='running';
// the second cancel asserts the execution is already cancelling and accepts
// again; both kills return 202; expiry runs after each cancel in
// cancel → expire → cancel → expire order; the pending approval becomes
// expired; and the approval_expired and run_killed audits are each appended
// once.
func TestKillRun_RepeatedKillExpiresIdempotentlyOnTerminatingPath(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	pendingID := uuid.New()
	rows := []*fakeApprovalRow{{id: pendingID, runID: detail.ID, status: "pending"}}
	var order []string
	expirer := &fakeApprovalExpirer{rows: rows, onExpire: func() { order = append(order, "expire") }}
	wf := &terminatingWindowWorkflow{fakeWorkflow: &fakeWorkflow{}, t: t, order: &order}
	h, _, auditStore := newHandlerWithAuditAndApprovals(t, repo, wf.fakeWorkflow, &fakeProvider{client: wf}, nil, expirer)
	router := newTestRouter(h)

	target := "/api/v1/runs/" + detail.ID.String() + "/kill"
	for i := 0; i < 2; i++ {
		rec := doRequest(router, http.MethodPost, target, "", true)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("kill %d status = %d, want 202: %s", i+1, rec.Code, rec.Body.String())
		}
		if detail.Outcome != string(domain.OutcomeRunning) {
			t.Fatalf("outcome after kill %d = %q, want running (still terminating)",
				i+1, detail.Outcome)
		}
	}
	if wf.cancelCalls != 2 {
		t.Errorf("CancelWorkflow calls = %d, want 2", wf.cancelCalls)
	}
	if !wf.cancelling {
		t.Errorf("execution cancelling = false after two cancels, want true")
	}
	if want := []string{"cancel", "expire", "cancel", "expire"}; !reflect.DeepEqual(order, want) {
		t.Errorf("call order = %v, want %v", order, want)
	}
	if expirer.calls != 2 {
		t.Errorf("expirer calls = %d, want 2 (re-run on re-kill)", expirer.calls)
	}
	if rows[0].status != "expired" {
		t.Errorf("pending row status = %q, want expired", rows[0].status)
	}
	var approvalExpired, runKilled int
	for _, rec := range auditStore.Records(killTestWorkspaceID) {
		switch rec.Action {
		case sdkaudit.ActionApprovalExpired:
			approvalExpired++
		case sdkaudit.ActionRunKilled:
			runKilled++
		}
	}
	if approvalExpired != 1 || runKilled != 1 {
		t.Errorf("audit counts = approval_expired %d, run_killed %d; want 1/1", approvalExpired, runKilled)
	}
}

// TestKillRun_CancelFailureDoesNotExpireApprovals proves a failed cancel (503)
// never expires approvals of a still-live run.
func TestKillRun_CancelFailureDoesNotExpireApprovals(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	rows := []*fakeApprovalRow{{id: uuid.New(), runID: detail.ID, status: "pending"}}
	expirer := &fakeApprovalExpirer{rows: rows}
	wf := &fakeWorkflow{cancelErr: serviceerror.NewUnavailable("connection refused")}
	h, _, auditStore := newHandlerWithAuditAndApprovals(t, repo, wf, nil, nil, expirer)
	router := newTestRouter(h)
	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if expirer.calls != 0 {
		t.Errorf("expirer calls = %d, want 0 after failed cancel", expirer.calls)
	}
	if rows[0].status != "pending" {
		t.Errorf("pending row status = %q, want pending", rows[0].status)
	}
	for _, rec := range auditStore.Records(killTestWorkspaceID) {
		if rec.Action == sdkaudit.ActionApprovalExpired {
			t.Errorf("unexpected approval_expired audit after failed cancel: %+v", rec)
		}
	}
}

// TestKillRun_ExpiryFailureDoesNotFailKill proves an expiry failure does not
// turn the accepted kill into an error.
func TestKillRun_ExpiryFailureDoesNotFailKill(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	expirer := &fakeApprovalExpirer{err: errors.New("approvals db down")}
	h, _, auditStore := newHandlerWithAuditAndApprovals(t, repo, &fakeWorkflow{}, nil, nil, expirer)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	if expirer.calls != 1 {
		t.Errorf("expirer calls = %d, want 1", expirer.calls)
	}
	if n := len(auditStore.Records(killTestWorkspaceID)); n != 1 {
		t.Errorf("audit records = %d, want 1 (only run_killed)", n)
	}
}

// TestKillRun_ApprovalAuditFailureDoesNotFailKill proves the approval_expired
// audit is not fail-closed after the cancel already succeeded.
func TestKillRun_ApprovalAuditFailureDoesNotFailKill(t *testing.T) {
	detail := runningRun()
	rows := []*fakeApprovalRow{{id: uuid.New(), runID: detail.ID, status: "pending"}}
	store := &sdkaudit.MemoryStore{}
	auditor := &failActionAuditor{inner: sdkaudit.NewLoggerWithStore(store), failAction: sdkaudit.ActionApprovalExpired}
	h := NewRunHandler(&fakeRepo{detail: detail}, &fakeProvider{client: &fakeWorkflow{}}, &fakeResolver{},
		loadTestContract(t), "ai-sdlc-factory", auditor, &fakeApprovalExpirer{rows: rows})
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusAccepted || !auditor.failed || rows[0].status != "expired" {
		t.Fatalf("status=%d failed=%v approval=%s, want 202/true/expired", rec.Code, auditor.failed, rows[0].status)
	}
	if n := len(store.Records(killTestWorkspaceID)); n != 1 {
		t.Errorf("audit records = %d, want 1 (only run_killed)", n)
	}
}

// TestKillRun_409AlreadyTerminal proves a run whose stored outcome is already
// terminal is rejected with 409 before any cancel is sent.
func TestKillRun_409AlreadyTerminal(t *testing.T) {
	for _, outcome := range []string{"succeeded", "failed", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			detail := &domain.RunDetail{Run: domain.Run{ID: uuid.New(), Status: "done", Outcome: outcome}}
			repo := &fakeRepo{detail: detail}
			wf := &fakeWorkflow{}
			h, _, auditStore := newHandlerWithAudit(t, repo, wf, nil, nil)
			router := newTestRouter(h)

			rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
			}
			if wf.cancelCalls != 0 {
				t.Errorf("CancelWorkflow calls = %d, want 0 for a terminal run", wf.cancelCalls)
			}
			if auditStore.Count() != 0 {
				t.Errorf("audit records = %d, want 0 for a terminal run", auditStore.Count())
			}
		})
	}
}

// TestKillRun_400ReasonTooLong proves a reason above the OpenAPI maxLength 4096
// is rejected with 400 and nothing is cancelled.
func TestKillRun_400ReasonTooLong(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	h, _, _ := newHandlerWithAudit(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	body := `{"reason":"` + strings.Repeat("a", 4097) + `"}`
	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", body, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if wf.cancelCalls != 0 {
		t.Errorf("CancelWorkflow calls = %d, want 0", wf.cancelCalls)
	}
}

// TestKillRun_400ActorInBodyRejected proves an "actor" field is rejected: the
// actor is always the authenticated principal, never a body value (ADR-028 §5).
func TestKillRun_400ActorInBodyRejected(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	h, _, _ := newHandlerWithAudit(t, repo, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill",
		`{"reason":"x","actor":"agent:33333333-3333-3333-3333-333333333333"}`, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// TestKillRun_400InvalidBody proves a malformed JSON body is rejected with 400.
func TestKillRun_400InvalidBody(t *testing.T) {
	h, _, _ := newHandlerWithAudit(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+uuid.NewString()+"/kill", `{`, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// TestKillRun_400InvalidID proves a non-UUID id is rejected with 400.
func TestKillRun_400InvalidID(t *testing.T) {
	h, _, _ := newHandlerWithAudit(t, &fakeRepo{}, &fakeWorkflow{}, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/not-a-uuid/kill", "", true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// TestKillRun_400MissingIdentity proves a request without caller identity is
// rejected before any audit or cancel.
func TestKillRun_400MissingIdentity(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	h, _, _ := newHandlerWithAudit(t, repo, wf, nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", false)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if wf.cancelCalls != 0 {
		t.Errorf("CancelWorkflow calls = %d, want 0", wf.cancelCalls)
	}
}

// TestKillRun_500NilAuditor proves the handler refuses to kill when no auditor
// is wired (fail-closed, like the approvals ErrAuditNotConfigured precedent).
func TestKillRun_500NilAuditor(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	wf := &fakeWorkflow{}
	contract := loadTestContract(t)
	h := NewRunHandler(repo, &fakeProvider{client: wf}, &fakeResolver{}, contract, "q", nil, nil)
	router := newTestRouter(h)

	rec := doRequest(router, http.MethodPost, "/api/v1/runs/"+detail.ID.String()+"/kill", "", true)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	if wf.cancelCalls != 0 {
		t.Errorf("CancelWorkflow calls = %d, want 0 when no auditor is configured", wf.cancelCalls)
	}
}

// cancellingWorkflow simulates RunWorkflow's cancellation handler (ADR-028 §5,
// Phase 2 worker PR): a CancelWorkflow writes runs.outcome='cancelled' into the
// store. It stands in for the real Temporal server in the deterministic
// test-env integration below; the real workflow + store path is covered by the
// worker's Temporal testsuite integration (run_cancellation_integration_test.go).
type cancellingWorkflow struct {
	*fakeWorkflow
	onCancel func()
}

func (c *cancellingWorkflow) CancelWorkflow(ctx context.Context, workflowID, runID string) error {
	err := c.fakeWorkflow.CancelWorkflow(ctx, workflowID, runID)
	if err == nil && c.onCancel != nil {
		c.onCancel()
	}
	return err
}

// TestKillRun_FakeCancellationFlow drives the full HTTP surface: an admin
// kill of a running run returns 202, the cancellation handler then writes
// outcome='cancelled', and a subsequent GET observes it. Killing an already
// completed run returns 409 (ADR-028 §5).
//
// Fast deterministic coverage: the cancellation is simulated by the fake
// Temporal client, not by a real server. The real-path test is
// TestKillRun_RealTemporalIntegration (kill_real_temporal_integration_test.go,
// build tag "integration").
func TestKillRun_FakeCancellationFlow(t *testing.T) {
	detail := runningRun()
	repo := &fakeRepo{detail: detail}
	wf := &cancellingWorkflow{
		fakeWorkflow: &fakeWorkflow{},
		onCancel: func() {
			// The workflow, not the API, is the single writer of the run row
			// (ADR-027 §1). The handler never touches repo.
			detail.Outcome = string(domain.OutcomeCancelled)
		},
	}
	h, _, auditStore := newHandlerWithAudit(t, repo, wf.fakeWorkflow, &fakeProvider{client: wf}, nil)
	router := newTestRouter(h)

	target := "/api/v1/runs/" + detail.ID.String()
	killRec := doRequest(router, http.MethodPost, target+"/kill", `{"reason":"stop"}`, true)
	if killRec.Code != http.StatusAccepted {
		t.Fatalf("kill status = %d, want 202: %s", killRec.Code, killRec.Body.String())
	}
	if wf.cancelCalls != 1 {
		t.Fatalf("CancelWorkflow calls = %d, want 1", wf.cancelCalls)
	}
	if auditStore.Count() != 1 {
		t.Fatalf("audit records = %d, want 1", auditStore.Count())
	}

	// Poll GET until the cancellation handler's write is observed.
	var observed domain.RunDetail
	for i := 0; i < 50; i++ {
		rec := doRequest(router, http.MethodGet, target, "", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET run status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		observed = decode[domain.RunDetail](t, rec)
		if observed.Outcome == string(domain.OutcomeCancelled) {
			break
		}
	}
	if observed.Outcome != string(domain.OutcomeCancelled) {
		t.Fatalf("outcome after kill = %q, want cancelled", observed.Outcome)
	}

	// Killing the now-completed run is a 409.
	completedRec := doRequest(router, http.MethodPost, target+"/kill", "", true)
	if completedRec.Code != http.StatusConflict {
		t.Fatalf("kill completed status = %d, want 409: %s", completedRec.Code, completedRec.Body.String())
	}
	if wf.cancelCalls != 1 {
		t.Errorf("CancelWorkflow calls = %d, want 1 (no cancel for a completed run)", wf.cancelCalls)
	}
}
