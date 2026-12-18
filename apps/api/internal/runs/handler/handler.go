// Package handler exposes the runs and transitions REST API (ADR-028).
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	temporalclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"

	approvalsdomain "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/approvals/domain"
	approvalsrepository "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/approvals/repository"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/identity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/domain"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/repository"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/statemachine"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// WorkflowName is the Temporal workflow type the worker registers for a run.
// The API starts it by name because it cannot import the worker module.
const WorkflowName = "RunWorkflow"

// TransitionSignalName is the signal the worker's RunWorkflow waits on for an
// external evidence or scheduled transition (issue #169).
const TransitionSignalName = "transition_request"

// WorkflowClient is the subset of the Temporal client the handler uses. The
// real client.Client satisfies it; tests provide a fake.
type WorkflowClient interface {
	ExecuteWorkflow(ctx context.Context, options temporalclient.StartWorkflowOptions, workflow interface{}, args ...interface{}) (temporalclient.WorkflowRun, error)
	SignalWorkflow(ctx context.Context, workflowID string, runID string, signalName string, arg interface{}) error
	// CancelWorkflow requests cooperative cancellation of a workflow execution
	// (the kill switch, ADR-028 §5). It is idempotent: a second request during
	// the terminating window is accepted by Temporal.
	CancelWorkflow(ctx context.Context, workflowID string, runID string) error
}

// ClientProvider returns the (lazily dialed) Temporal client.
type ClientProvider interface {
	Get() (WorkflowClient, error)
}

// ApprovalExpirer expires the pending approvals of a killed run (ADR-028 §5).
// It is satisfied by the approvals repository; tests provide a fake.
type ApprovalExpirer interface {
	ExpirePendingByRun(ctx context.Context, runID uuid.UUID) ([]*approvalsdomain.ExpiredApproval, error)
}

// RegistryResolver resolves the pinned team/process versions a run executes
// against (ADR-028 point 3).
type RegistryResolver interface {
	Resolve(ctx context.Context, teamName, processName string) (ResolvedVersions, error)
}

// RoleVersion is one pinned role version of the specs_snapshot.
type RoleVersion struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ResolvedVersions is the registry resolution result.
type ResolvedVersions struct {
	TeamVersion    string
	ProcessVersion string
	RoleVersions   []RoleVersion
	// Budget projection from TeamSpec.budget (issue #197). Run/day limits are
	// carried now and enforced in PR B; defaults go to every agent child.
	MaxCostUSD        float64
	MaxSteps          int
	DayMaxCostUSD     float64
	DefaultMaxCostUSD float64
	DefaultMaxSteps   int
}

// RunHandler serves /api/v1/runs, /api/v1/runs/{id} and the stage/task reads.
type RunHandler struct {
	repo      repository.RunRepository
	workflows ClientProvider
	resolver  RegistryResolver
	contract  *statemachine.Contract
	taskQueue string
	auditor   sdkaudit.Auditor
	approvals ApprovalExpirer
}

// NewRunHandler creates the handler.
func NewRunHandler(
	repo repository.RunRepository,
	workflows ClientProvider,
	resolver RegistryResolver,
	contract *statemachine.Contract,
	taskQueue string,
	auditor sdkaudit.Auditor,
	approvals ApprovalExpirer,
) *RunHandler {
	return &RunHandler{
		repo:      repo,
		workflows: workflows,
		resolver:  resolver,
		contract:  contract,
		taskQueue: taskQueue,
		auditor:   auditor,
		approvals: approvals,
	}
}

// List returns the runs of the active workspace, newest first.
// GET /api/v1/runs?status=&outcome=
func (h *RunHandler) List(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	outcome := strings.TrimSpace(r.URL.Query().Get("outcome"))
	if status != "" && (h.contract == nil || !h.contract.HasState(status)) {
		writeError(w, http.StatusBadRequest, "status is not a valid SDLC state")
		return
	}
	if outcome != "" && !domain.RunOutcome(outcome).Valid() {
		writeError(w, http.StatusBadRequest, "outcome must be one of running, succeeded, failed, cancelled")
		return
	}
	runsList, err := h.repo.List(r.Context(), status, outcome)
	if err != nil {
		writeRepositoryError(w, err)
		return
	}
	if runsList == nil {
		runsList = []*domain.Run{}
	}
	writeJSON(w, http.StatusOK, runsList)
}

// Get returns one run with its pending gate.
// GET /api/v1/runs/{id}
func (h *RunHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	detail, err := h.repo.Get(r.Context(), id)
	if err != nil {
		writeRepositoryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// ListStages returns the stage runs of a run.
// GET /api/v1/runs/{id}/stages
func (h *RunHandler) ListStages(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	stages, err := h.repo.ListStages(r.Context(), id)
	if err != nil {
		writeRepositoryError(w, err)
		return
	}
	if stages == nil {
		stages = []*domain.StageRun{}
	}
	writeJSON(w, http.StatusOK, stages)
}

// ListTasks returns the task runs of a stage.
// GET /api/v1/stages/{id}/tasks
func (h *RunHandler) ListTasks(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	tasks, err := h.repo.ListTasks(r.Context(), id)
	if err != nil {
		writeRepositoryError(w, err)
		return
	}
	if tasks == nil {
		tasks = []*domain.TaskRun{}
	}
	writeJSON(w, http.StatusOK, tasks)
}

// Create starts RunWorkflow for a new run (operator+).
// POST /api/v1/runs
func (h *RunHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateRunRequest
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if details := validateCreate(&req); len(details) > 0 {
		writeValidationError(w, "validation failed", details)
		return
	}
	workspaceID, err := identity.WorkspaceID(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	authorID, err := identity.AuthorID(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	runID := runs.RunID(workspaceID, req.IdempotencyKey)

	// Idempotency: a run row already exists for this (workspace, key) pair.
	if existing, err := h.repo.Get(r.Context(), runID); err == nil {
		writeError(w, http.StatusConflict, "run already exists: "+existing.ID.String())
		return
	} else if !errors.Is(err, domain.ErrNotFound) {
		writeRepositoryError(w, err)
		return
	}

	resolved, err := h.resolver.Resolve(r.Context(), req.TeamName, req.ProcessName)
	if err != nil {
		if errors.Is(err, ErrUnknownTeam) || errors.Is(err, ErrUnknownProcess) {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to resolve the run registry entries")
		return
	}
	snapshot, err := buildSnapshot(resolved)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to build the specs snapshot")
		return
	}

	client, err := h.workflows.Get()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "temporal is unavailable")
		return
	}
	input := runInput{
		WorkspaceID:       workspaceID,
		RunID:             runID,
		IdempotencyKey:    req.IdempotencyKey,
		Name:              req.Name,
		Goal:              req.Goal,
		RequestedBy:       authorID,
		SpecsSnapshot:     snapshot,
		MaxCostUSD:        resolved.MaxCostUSD,
		MaxSteps:          resolved.MaxSteps,
		DayMaxCostUSD:     resolved.DayMaxCostUSD,
		DefaultMaxCostUSD: resolved.DefaultMaxCostUSD,
		DefaultMaxSteps:   resolved.DefaultMaxSteps,
	}
	_, err = client.ExecuteWorkflow(r.Context(), temporalclient.StartWorkflowOptions{
		ID:        "run-" + runID.String(),
		TaskQueue: h.taskQueue,
		// A retried create with the same idempotency key may legitimately start
		// the workflow again only when the previous execution failed. A running
		// or completed execution keeps its ID, so ExecuteWorkflow returns
		// AlreadyStarted, which the handler maps to 409 (ADR-028 point 2).
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}, WorkflowName, input)
	if err != nil {
		if temporal.IsWorkflowExecutionAlreadyStartedError(err) {
			writeError(w, http.StatusConflict, "run already exists: "+runID.String())
			return
		}
		writeError(w, http.StatusServiceUnavailable, "failed to start the run workflow")
		return
	}

	now := time.Now().UTC()
	run := domain.Run{
		ID:             runID,
		WorkspaceID:    workspaceID,
		Name:           req.Name,
		Status:         "idea",
		Outcome:        string(domain.OutcomeRunning),
		ProcessVersion: resolved.ProcessVersion,
		TeamVersion:    resolved.TeamVersion,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	w.Header().Set("Location", "/api/v1/runs/"+runID.String())
	writeJSON(w, http.StatusCreated, run)
}

// CreateTransition signals RunWorkflow to advance a run (operator+).
// POST /api/v1/runs/{id}/transitions
func (h *RunHandler) CreateTransition(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var req domain.TransitionRequest
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if h.contract == nil {
		writeError(w, http.StatusInternalServerError, "SDLC transition table is not loaded")
		return
	}
	if details := h.validateTransition(&req); len(details) > 0 {
		writeValidationError(w, "validation failed", details)
		return
	}
	actor, err := h.resolveActor(r.Context(), req.Actor)
	if err != nil {
		if errors.Is(err, identity.ErrMissingTenantContext) {
			writeError(w, http.StatusBadRequest, "caller identity is required to record a transition")
			return
		}
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	detail, err := h.repo.Get(r.Context(), id)
	if err != nil {
		writeRepositoryError(w, err)
		return
	}
	// The transition is validated against the machine-readable table before any
	// signal is sent: an illegal pair returns 409 and the workflow never sees it
	// (ADR-027 point 2, ADR-028 point 4).
	tr, legal := h.contract.Find(detail.Status, req.To)
	if !legal {
		writeError(w, http.StatusConflict,
			"illegal transition from "+detail.Status+" to "+req.To)
		return
	}
	// A scheduled transition is timer-owned and cannot be requested through the
	// API: reject it with 409 and send no signal, exactly like an illegal pair
	// (ADR-028 point 4).
	if !statemachine.IsAPIForwardable(tr) {
		writeError(w, http.StatusConflict,
			"transition from "+detail.Status+" to "+req.To+" is not API-forwardable")
		return
	}

	client, err := h.workflows.Get()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "temporal is unavailable")
		return
	}
	signal := transitionSignal{To: req.To, Actor: actor, Reason: req.Reason}
	if err := client.SignalWorkflow(r.Context(), "run-"+id.String(), "", TransitionSignalName, signal); err != nil {
		// The run row exists and the pair is legal, but the workflow execution is
		// gone (completed/closed) or was never started: the transition cannot be
		// applied. This is a client-side conflict, not a Temporal outage, so it is
		// 409 rather than 503 (owner decision on ADR-028).
		if isTemporalNotFound(err) {
			writeError(w, http.StatusConflict, "run already completed, cannot transition")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "failed to signal the run workflow")
		return
	}
	writeJSON(w, http.StatusAccepted, domain.TransitionAccepted{
		Status: "accepted",
		RunID:  id,
		To:     req.To,
	})
}

// KillRun force-stops a run by sending CancelWorkflow to its workflow (owner or
// admin, R3). POST /api/v1/runs/{id}/kill (ADR-028 §5).
func (h *RunHandler) KillRun(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	// The body is optional. When present it may only carry reason; the actor is
	// always the authenticated principal, never a body value (ADR-028 §5).
	var req domain.KillRunRequest
	if err := decodeOptionalBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if len(req.Reason) > 4096 {
		writeError(w, http.StatusBadRequest, "reason must be at most 4096 characters")
		return
	}

	actorID, err := identity.AuthorID(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "caller identity is required to kill a run")
		return
	}
	workspaceID, err := identity.WorkspaceID(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	actor := sdkaudit.ActorPrefixHuman + actorID.String()

	detail, err := h.repo.Get(r.Context(), id)
	if err != nil {
		writeRepositoryError(w, err)
		return
	}
	// A run that already ended cannot be killed. The pre-check is a fast path;
	// the authoritative signal is the Temporal NotFound on Cancel below, which
	// also covers the race where the run completed between the read and the
	// cancel (mirrors CreateTransition, ADR-028 §5).
	if detail.Outcome != "" && detail.Outcome != string(domain.OutcomeRunning) {
		writeError(w, http.StatusConflict, "run already completed, cannot kill")
		return
	}

	// Audit is written BEFORE the cancel and is fail-closed: a failed audit
	// write returns 500 and no kill is sent, so every kill has an evidence
	// record or none happens. This DIVERGES from the approvals precedent, which
	// audits after the decision commits (approvals repository); the kill switch
	// follows ADR-028 §5 deliberately, because a kill without an audit trail is
	// unacceptable for an R3 destructive action.
	if h.auditor == nil {
		writeError(w, http.StatusInternalServerError, "audit log is not configured")
		return
	}
	event := sdkaudit.Event{
		WorkspaceID:    workspaceID,
		ActorID:        actor,
		Action:         sdkaudit.ActionRunKilled,
		IdempotencyKey: sdkaudit.ActionRunKilled + ":" + id.String(),
		ResourceID:     id.String(),
		Details: map[string]any{
			"run_id":          id.String(),
			"workflow_id":     "run-" + id.String(),
			"reason":          req.Reason,
			"previous_status": detail.Status,
			"actor":           actor,
		},
	}
	if err := h.auditor.Log(r.Context(), event); err != nil {
		// Fail-closed: the run row and its status are untouched, no cancel is
		// sent, and the caller learns the kill was rejected.
		writeError(w, http.StatusInternalServerError, "failed to record the kill audit event")
		return
	}

	client, err := h.workflows.Get()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "temporal is unavailable")
		return
	}
	if err := client.CancelWorkflow(r.Context(), "run-"+id.String(), ""); err != nil {
		// A NotFound means the workflow execution is already closed (completed):
		// a client-side conflict, not a Temporal outage, so 409 (mirrors
		// CreateTransition, ADR-028 §5).
		if isTemporalNotFound(err) {
			writeError(w, http.StatusConflict, "run already completed, cannot kill")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "failed to cancel the run workflow")
		return
	}
	// Expiry runs only after the cancel succeeded: a failed kill must not strip
	// the gates of a still-live run (ADR-028 §5). A repeated kill during the
	// terminating window re-runs the same idempotent expiry (pending-only).
	h.expireRunApprovals(r.Context(), id, workspaceID, actor)
	writeJSON(w, http.StatusAccepted, domain.KillAccepted{
		Status: "terminating",
		RunID:  id,
	})
}

// expireRunApprovals expires the pending approvals of a killed run and appends
// one approval_expired audit event per expired row. It follows the
// approvals-repository audit precedent: the audit is appended after the expiry
// transaction commits. It is not fail-closed (unlike the run_killed audit
// before the cancel): the kill already happened, so failures are logged and the
// 202 response is preserved.
func (h *RunHandler) expireRunApprovals(ctx context.Context, runID, workspaceID uuid.UUID, killedBy string) {
	if h.approvals == nil {
		return
	}
	expired, err := h.approvals.ExpirePendingByRun(ctx, runID)
	if err != nil {
		slog.Error("failed to expire pending approvals for killed run", "run_id", runID, "error", err)
		return
	}
	for _, row := range expired {
		event := approvalsrepository.ExpiredEvent(approvalsrepository.ExpiredRecord{
			WorkspaceID: workspaceID,
			ApprovalID:  row.ID,
			RunID:       runID,
			WorkflowID:  row.WorkflowID,
			GateName:    row.GateName,
			RequestedBy: row.RequestedBy,
			RiskLevel:   row.RiskLevel,
			KilledBy:    killedBy,
		})
		if err := h.auditor.Log(ctx, event); err != nil {
			slog.Error("failed to record approval_expired audit event",
				"approval_id", row.ID, "run_id", runID, "error", err)
		}
	}
}

// validateTransition validates the body fields of a transition request.
func (h *RunHandler) validateTransition(req *domain.TransitionRequest) map[string]string {
	details := map[string]string{}
	if strings.TrimSpace(req.To) == "" {
		details["to"] = "to is required"
	} else if !h.contract.HasState(req.To) {
		details["to"] = "to is not a valid SDLC state"
	}
	if len(req.Reason) > 4096 {
		details["reason"] = "reason must be at most 4096 characters"
	}
	return details
}

// resolveActor returns the audit actor of the transition: the request body
// value when present, otherwise the authenticated human principal.
func (h *RunHandler) resolveActor(ctx context.Context, requested string) (string, error) {
	actor := strings.TrimSpace(requested)
	if actor == "" {
		authorID, err := identity.AuthorID(ctx)
		if err != nil {
			return "", err
		}
		actor = sdkaudit.ActorPrefixHuman + authorID.String()
	}
	if err := sdkaudit.ValidateActor(actor); err != nil {
		return "", err
	}
	return actor, nil
}

func validateCreate(req *domain.CreateRunRequest) map[string]string {
	details := map[string]string{}
	if strings.TrimSpace(req.Name) == "" {
		details["name"] = "name is required"
	} else if len(req.Name) > 256 {
		details["name"] = "name must be at most 256 characters"
	}
	if strings.TrimSpace(req.TeamName) == "" {
		details["team_name"] = "team_name is required"
	} else if len(req.TeamName) > 128 {
		details["team_name"] = "team_name must be at most 128 characters"
	}
	if strings.TrimSpace(req.ProcessName) == "" {
		details["process_name"] = "process_name is required"
	} else if len(req.ProcessName) > 128 {
		details["process_name"] = "process_name must be at most 128 characters"
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		details["idempotency_key"] = "idempotency_key is required"
	} else if len(req.IdempotencyKey) > 256 {
		details["idempotency_key"] = "idempotency_key must be at most 256 characters"
	}
	if len(req.Goal) > 4096 {
		details["goal"] = "goal must be at most 4096 characters"
	}
	return details
}

// specsSnapshot is the JSON pinned at run start (ADR-027 point 6). It carries
// the versions the API can resolve from the registry; fields the registry does
// not expose yet (model_profiles, knowledge_snapshot_id, slp/slpr/am versions)
// are omitted rather than invented.
type specsSnapshot struct {
	TeamVersion    string        `json:"team_version"`
	ProcessVersion string        `json:"process_version"`
	RoleVersions   []RoleVersion `json:"role_versions"`
}

func buildSnapshot(resolved ResolvedVersions) ([]byte, error) {
	return json.Marshal(specsSnapshot{
		TeamVersion:    resolved.TeamVersion,
		ProcessVersion: resolved.ProcessVersion,
		RoleVersions:   resolved.RoleVersions,
	})
}

// runInput mirrors the JSON shape of the worker's workflow.RunInput. The API
// cannot import the worker module, so the wire contract is replicated here.
type runInput struct {
	WorkspaceID    uuid.UUID `json:"workspace_id"`
	RunID          uuid.UUID `json:"run_id,omitempty"`
	IdempotencyKey string    `json:"idempotency_key"`
	Name           string    `json:"name"`
	Goal           string    `json:"goal,omitempty"`
	RequestedBy    uuid.UUID `json:"requested_by,omitempty"`
	SpecsSnapshot  []byte    `json:"specs_snapshot,omitempty"`
	// Budget projection from TeamSpec.budget (issue #197). Run/day limits are
	// carried now and enforced in PR B; defaults go to every agent child.
	MaxCostUSD        float64 `json:"max_cost_usd,omitempty"`
	MaxSteps          int     `json:"max_steps,omitempty"`
	DayMaxCostUSD     float64 `json:"day_max_cost_usd,omitempty"`
	DefaultMaxCostUSD float64 `json:"default_max_cost_usd"`
	DefaultMaxSteps   int     `json:"default_max_steps"`
}

// transitionSignal mirrors the JSON shape of the worker's TransitionCommand.
type transitionSignal struct {
	To     string `json:"to"`
	Actor  string `json:"actor,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func parseID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a valid UUID")
		return uuid.Nil, false
	}
	return id, true
}

// isTemporalNotFound reports whether the Temporal call failed because the
// workflow execution does not exist (completed, closed or never started).
// go.temporal.io/api v1.40 has no serviceerror.IsNotFound helper, so the
// detection is done with errors.As on the concrete serviceerror type.
func isTemporalNotFound(err error) bool {
	var notFound *serviceerror.NotFound
	return errors.As(err, &notFound)
}
