package httptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	temporalclient "go.temporal.io/sdk/client"

	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/config"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/iam"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/domain"
	runapi "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/handler"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/statemachine"
)

// --- stubs for the runs handler (RBAC is enforced before they are reached) ---

// stubRunRepo returns ErrNotFound from Get by default. getDetail lets a test
// make one run readable so the transition path reaches the signal stage.
type stubRunRepo struct {
	getDetail *domain.RunDetail
}

func (stubRunRepo) List(context.Context, string, string) ([]*domain.Run, error) {
	return []*domain.Run{}, nil
}

func (s stubRunRepo) Get(context.Context, uuid.UUID) (*domain.RunDetail, error) {
	if s.getDetail != nil {
		return s.getDetail, nil
	}
	return nil, domain.ErrNotFound
}

func (stubRunRepo) ListStages(context.Context, uuid.UUID) ([]*domain.StageRun, error) {
	return []*domain.StageRun{}, nil
}

func (stubRunRepo) ListTasks(context.Context, uuid.UUID) ([]*domain.TaskRun, error) {
	return []*domain.TaskRun{}, nil
}

type stubWorkflowClient struct{}

func (stubWorkflowClient) ExecuteWorkflow(context.Context, temporalclient.StartWorkflowOptions, interface{}, ...interface{}) (temporalclient.WorkflowRun, error) {
	return nil, nil
}

func (stubWorkflowClient) SignalWorkflow(context.Context, string, string, string, interface{}) error {
	return nil
}

type stubClientProvider struct{}

func (stubClientProvider) Get() (runapi.WorkflowClient, error) { return stubWorkflowClient{}, nil }

type stubRegistryResolver struct{}

func (stubRegistryResolver) Resolve(context.Context, string, string) (runapi.ResolvedVersions, error) {
	return runapi.ResolvedVersions{TeamVersion: "1.0.0", ProcessVersion: "1.0.0"}, nil
}

func newRunsRouter(t *testing.T, repo stubRunRepo) (*Router, *iam.JWTService, string) {
	t.Helper()
	path, err := statemachine.LocateContract()
	if err != nil {
		t.Fatalf("LocateContract: %v", err)
	}
	contract, err := statemachine.LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	runsHandler := runapi.NewRunHandler(repo, stubClientProvider{}, stubRegistryResolver{}, contract, "ai-sdlc-factory")

	jwtService := iam.NewJWTService("test-secret", 24*time.Hour)
	cfg := &config.Config{AllowLegacyAuth: false}
	loginHandler := NewLoginHandler(nil, jwtService)
	router := NewRouter(nil, nil, runsHandler, nil, cfg, jwtService, loginHandler)

	wsID := uuid.NewString()
	return router, jwtService, wsID
}

func tokenFor(t *testing.T, jwtService *iam.JWTService, wsID, role string) string {
	t.Helper()
	token, err := jwtService.GenerateToken(uuid.NewString(), wsID, role)
	if err != nil {
		t.Fatalf("GenerateToken(%s): %v", role, err)
	}
	return token
}

// TestIntegration_RunsRBACViewerForbidden mirrors the registry RBAC pattern:
// a viewer JWT must be rejected with 403 on the operator-only runs endpoints,
// while the viewer-level read stays available (the 403 must come from RBAC on
// the role, not from a missing route).
func TestIntegration_RunsRBACViewerForbidden(t *testing.T) {
	router, jwtService, wsID := newRunsRouter(t, stubRunRepo{})
	viewerToken := tokenFor(t, jwtService, wsID, "viewer")
	runID := uuid.NewString()

	// Viewer GET /runs → 200 (route mounted, role sufficient).
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil)
	getReq.Header.Set("Authorization", "Bearer "+viewerToken)
	getResp := httptest.NewRecorder()
	router.Handler().ServeHTTP(getResp, getReq)
	if getResp.Code != http.StatusOK {
		t.Fatalf("viewer GET runs status = %d, want %d, body = %s", getResp.Code, http.StatusOK, getResp.Body.String())
	}

	// Viewer POST /runs → 403.
	createBody := `{"name":"Run A","team_name":"core","process_name":"sdlc","idempotency_key":"cmd-1"}`
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs", bytes.NewBufferString(createBody))
	postReq.Header.Set("Authorization", "Bearer "+viewerToken)
	postReq.Header.Set("Content-Type", "application/json")
	postResp := httptest.NewRecorder()
	router.Handler().ServeHTTP(postResp, postReq)
	if postResp.Code != http.StatusForbidden {
		t.Fatalf("viewer POST runs status = %d, want %d, body = %s", postResp.Code, http.StatusForbidden, postResp.Body.String())
	}

	// Viewer POST /runs/{id}/transitions → 403.
	trReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+runID+"/transitions", bytes.NewBufferString(`{"to":"research"}`))
	trReq.Header.Set("Authorization", "Bearer "+viewerToken)
	trReq.Header.Set("Content-Type", "application/json")
	trResp := httptest.NewRecorder()
	router.Handler().ServeHTTP(trResp, trReq)
	if trResp.Code != http.StatusForbidden {
		t.Fatalf("viewer POST transitions status = %d, want %d, body = %s", trResp.Code, http.StatusForbidden, trResp.Body.String())
	}
}

// TestIntegration_RunsRBACOperatorAllowed proves the same routes accept an
// operator, so the viewer 403s cannot be caused by a mis-mounted route.
func TestIntegration_RunsRBACOperatorAllowed(t *testing.T) {
	router, jwtService, wsID := newRunsRouter(t, stubRunRepo{})
	operatorToken := tokenFor(t, jwtService, wsID, "operator")

	createBody := `{"name":"Run A","team_name":"core","process_name":"sdlc","idempotency_key":"cmd-1"}`
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs", bytes.NewBufferString(createBody))
	postReq.Header.Set("Authorization", "Bearer "+operatorToken)
	postReq.Header.Set("Content-Type", "application/json")
	postResp := httptest.NewRecorder()
	router.Handler().ServeHTTP(postResp, postReq)
	if postResp.Code != http.StatusCreated {
		t.Fatalf("operator POST runs status = %d, want %d, body = %s", postResp.Code, http.StatusCreated, postResp.Body.String())
	}

	var created domain.Run
	if err := json.Unmarshal(postResp.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created run: %v", err)
	}

	// The API never writes the run row; RunWorkflow does. The second router
	// stands in for "the workflow persisted the run" so the transition request
	// can pass the pre-validation and reach the signal stage.
	runRouter, _, _ := newRunsRouter(t, stubRunRepo{getDetail: &domain.RunDetail{
		Run: domain.Run{ID: created.ID, Status: "idea", Outcome: "running"},
	}})
	trReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+created.ID.String()+"/transitions", bytes.NewBufferString(`{"to":"research"}`))
	trReq.Header.Set("Authorization", "Bearer "+operatorToken)
	trReq.Header.Set("Content-Type", "application/json")
	trResp := httptest.NewRecorder()
	runRouter.Handler().ServeHTTP(trResp, trReq)
	if trResp.Code != http.StatusAccepted {
		t.Fatalf("operator POST transitions status = %d, want %d, body = %s", trResp.Code, http.StatusAccepted, trResp.Body.String())
	}
}
