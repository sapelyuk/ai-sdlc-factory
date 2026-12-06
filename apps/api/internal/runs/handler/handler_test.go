package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	temporalclient "go.temporal.io/sdk/client"

	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/identity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/domain"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/statemachine"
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

	executeCalls int
	signalCalls  int
	lastExecID   string
	lastQueue    string
	lastExecOpts temporalclient.StartWorkflowOptions
	lastExecArg  interface{}
	lastSignalID string
	lastSignal   string
	lastArg      interface{}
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

func newHandler(t *testing.T, repo *fakeRepo, wf *fakeWorkflow, provider *fakeProvider, resolver *fakeResolver) (*RunHandler, *statemachine.Contract) {
	t.Helper()
	contract := loadTestContract(t)
	if provider == nil {
		provider = &fakeProvider{client: wf}
	}
	if resolver == nil {
		resolver = &fakeResolver{versions: ResolvedVersions{TeamVersion: "1.0.0", ProcessVersion: "1.0.0"}}
	}
	return NewRunHandler(repo, provider, resolver, contract, "ai-sdlc-factory"), contract
}

func newTestRouter(h *RunHandler) http.Handler {
	r := chi.NewRouter()
	r.Get("/api/v1/runs", h.List)
	r.Post("/api/v1/runs", h.Create)
	r.Get("/api/v1/runs/{id}", h.Get)
	r.Post("/api/v1/runs/{id}/transitions", h.CreateTransition)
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
// every documented transition of sdlc_transitions.json is accepted (202 and a
// signal), so the handler guard cannot drift from the JSON table.
func TestTransitionContractParity(t *testing.T) {
	contract := loadTestContract(t)
	for _, tr := range contract.Transitions {
		t.Run(tr.ID, func(t *testing.T) {
			detail := &domain.RunDetail{Run: domain.Run{ID: uuid.New(), Status: tr.From, Outcome: "running"}}
			repo := &fakeRepo{detail: detail}
			wf := &fakeWorkflow{}
			h := NewRunHandler(repo, &fakeProvider{client: wf}, &fakeResolver{}, contract, "q")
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
