//go:build integration

// Real-path kill switch coverage (ADR-028 §5, issue #137). The fake-based
// coverage (TestKillRun_FakeCancellationFlow in handler_test.go) proves the
// handler's decision table deterministically; it cannot prove that a real
// Temporal server accepts the cancel, that the real RunWorkflow cancellation
// handler runs on a disconnected context, and that the real UpdateRunOutcome
// activity lands in the real database. This test drives exactly that path:
//
//	testcontainers PostgreSQL (the §1.1 repository pattern)
//	  + temporalio/auto-setup (the image and the postgres12 backend that
//	    deploy/compose/docker-compose.yml uses, pinned to the tested patch)
//	  + the worker as a subprocess (the real cmd/main.go, real task queue)
//	  + the real KillRun handler in-process (real repository, real Temporal
//	    client provider, real hash-chained audit log).
//
// The run is parked deterministically before it is killed: the seeded SDLC
// status is "build", which is not an agent state, so the real
// packages/contracts/state-machine/sdlc_transitions.json transition 3.11
// (build -> release, external_evidence) makes RunWorkflow block on the
// transition_request signal. Parking removes any dependence on how fast the
// run body would otherwise fail or advance, so the kill always lands on a run
// that is genuinely executing.
//
// Docker is the only permitted skip reason, and never on CI (the same rule as
// apps/worker/internal/testutil.StartPostgres): on CI a container that cannot
// start fails the build instead of silently dropping the coverage.
package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	postgrescontainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	enumspb "go.temporal.io/api/enums/v1"
	temporalclient "go.temporal.io/sdk/client"

	approvalsrepo "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/approvals/repository"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/identity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/domain"
	runshandler "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/handler"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/repository"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/statemachine"
	runsTemporal "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/temporal"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

const (
	// temporalImage is the same image family deploy/compose/docker-compose.yml
	// runs (temporalio/auto-setup, postgres12 backend, default namespace). The
	// patch version is pinned by the owner for this job.
	temporalImage = "temporalio/auto-setup:1.26.3"
	// postgresImage matches the container apps/worker/internal/testutil uses.
	postgresImage = "pgvector/pgvector:pg18"

	postgresDB    = "kill_e2e_test"
	postgresAlias = "kill-e2e-postgres"
	temporalPort  = "7233/tcp"

	// temporalLogReady is printed by /etc/temporal/auto-setup.sh after
	// `temporal operator cluster health` returns SERVING, i.e. the gRPC front
	// end answers and the default namespace registration has begun.
	temporalLogReady = "Temporal server started."
)

// killWorkspace and killAuthor mirror the fixed principal the handler unit
// tests put into the request context: the identity middleware of the real
// router is replaced by this context value, so no JWT is involved (ADR-028 §5:
// the actor is always the authenticated principal).
var (
	killWorkspace = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	killAuthor    = uuid.MustParse("22222222-2222-2222-2222-222222222222")
)

// killRunMigrations are the tables the kill path touches: workspaces/runs/
// stage_runs (0001, 0002), the tamper-evident audit_log (0007 + 0014), the
// approvals table the run detail read joins (0016..0018), runs.outcome plus
// runs.specs_snapshot (0019) and the stage_runs cancelled/failed CHECK (0020).
var killRunMigrations = []string{
	"0001_init_squads_and_agents.up.sql",
	"0002_init_tasks_and_sdlc.up.sql",
	"0007_init_audit_and_cost.up.sql",
	"0014_global_audit_log.up.sql",
	"0016_sdlc_gates.up.sql",
	"0017_approvals_run_id.up.sql",
	"0018_approvals_run_id_set_null.up.sql",
	"0019_runs_outcome_and_specs_snapshot.up.sql",
	"0020_stage_runs_cancelled_failed.up.sql",
}

// TestKillRun_RealTemporalIntegration is the real Temporal kill switch flow:
// a run row plus a real RunWorkflow execution, POST /kill -> 202
// {status: "terminating", run_id}, the Temporal execution closing as CANCELED,
// the polled run read flipping to outcome='cancelled' while runs.status stays
// "build", and a second kill on the terminal run returning 409.
func TestKillRun_RealTemporalIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}
	requireKillTestDocker(t)

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	root := killTestRepoRoot(t)
	contractPath, err := statemachine.LocateContract()
	if err != nil {
		t.Fatalf("locate the SDLC contract: %v", err)
	}
	contract, err := statemachine.LoadFile(contractPath)
	if err != nil {
		t.Fatalf("load the SDLC contract: %v", err)
	}

	// ── 1. PostgreSQL + Temporal on one user-defined network ─────────
	// auto-setup supports only postgres12/mysql8/cassandra backends, so the
	// Temporal databases live in the same PostgreSQL container, addressed by
	// the network alias (the same wiring deploy/compose/docker-compose.yml
	// expresses with POSTGRES_SEEDS and the service name).
	net, err := network.New(ctx)
	if err != nil {
		t.Fatalf("create the test network: %v", err)
	}
	t.Cleanup(func() { _ = net.Remove(context.Background()) })

	pool, dsn := startKillTestPostgres(ctx, t, net)
	temporalHost := startKillTestTemporal(ctx, t, net)
	waitForTemporalServing(t, temporalHost)

	// ── 2. The real worker as a subprocess ───────────────────────────
	taskQueue := "kill-e2e-" + uuid.NewString()
	worker := startKillTestWorker(t, root, temporalHost, dsn, taskQueue, contractPath)

	// ── 3. The API side, in-process: real repository, real Temporal
	// client provider (the production lazy dialer), real audit log.
	provider := runsTemporal.NewClientProvider(temporalHost)
	t.Cleanup(provider.Close)
	// The handler sees only the three-method WorkflowClient surface, so the
	// test keeps a second real client for the assertions that need
	// DescribeWorkflowExecution (the execution status).
	observer, err := temporalclient.Dial(temporalclient.Options{HostPort: temporalHost})
	if err != nil {
		t.Fatalf("dial the Temporal observer client: %v", err)
	}
	defer observer.Close()

	h := runshandler.NewRunHandler(
		repository.NewPostgresRunRepository(pool),
		provider,
		nil, // the registry resolver is only used by POST /runs
		contract,
		taskQueue,
		sdkaudit.NewLogger(pool),
		approvalsrepo.NewPostgresApprovalRepository(pool, sdkaudit.NewLogger(pool)),
	)
	router := killTestRouter(h)

	// ── 4. A real run: a real row plus a real RunWorkflow execution ──
	// The row is seeded in a non-terminal SDLC state (the §1.3 fixture
	// pattern) so "the kill never touches runs.status" is observable, and the
	// workflow is started through the real client with the API's wire shape.
	key := "kill-real-" + uuid.NewString()
	runID := runs.RunID(killWorkspace, key)
	seedKillTestWorkspace(t, ctx, pool)
	seedKillTestRun(t, ctx, pool, runID, "build")
	pendingApprovalID := seedKillTestApproval(t, ctx, pool, runID, "pending")
	approvedApprovalID := seedKillTestApproval(t, ctx, pool, runID, "approved")

	if _, err := observer.ExecuteWorkflow(ctx, temporalclient.StartWorkflowOptions{
		ID:                    "run-" + runID.String(),
		TaskQueue:             taskQueue,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}, runshandler.WorkflowName, runWorkflowInput{
		WorkspaceID:    killWorkspace,
		RunID:          runID,
		IdempotencyKey: key,
		Name:           "kill switch real-path e2e",
	}); err != nil {
		t.Fatalf("start RunWorkflow: %v", err)
	}

	// Parked = the workflow created the stage run of "build" and is now
	// blocked on the transition_request signal (transition 3.11).
	if err := waitForRunParked(ctx, pool, runID, 3*time.Minute); err != nil {
		t.Fatalf("the run never parked in the external-evidence wait: %v", err)
	}
	t.Log("run parked in the external-evidence wait (status=build)")

	// Stop the worker before the kill so the Temporal server accepts the
	// cancel but cannot dispatch the workflow task: the execution stays open
	// in the terminating window and runs.outcome stays 'running'
	// deterministically. It is restarted after the re-kill so the pending
	// cancellation is processed and the execution closes as CANCELED.
	worker.Stop()

	// ── 5. Kill: 202 {status: terminating, run_id} ───────────────────
	target := "/api/v1/runs/" + runID.String()
	killStart := time.Now()
	killRec := killTestRequest(router, http.MethodPost, target+"/kill", `{"reason":"kill switch e2e"}`)
	if killRec.Code != http.StatusAccepted {
		t.Fatalf("kill status = %d, want 202: %s", killRec.Code, killRec.Body.String())
	}
	var accepted domain.KillAccepted
	if err := json.Unmarshal(killRec.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("decode the 202 body %q: %v", killRec.Body.String(), err)
	}
	if accepted.Status != "terminating" || accepted.RunID != runID {
		t.Fatalf("kill body = %+v, want {terminating %s}", accepted, runID)
	}
	t.Logf("POST /kill -> 202 %s", strings.TrimSpace(killRec.Body.String()))

	// The successful kill expired only the pending approvals of the run and
	// audited one approval_expired event (ADR-028 §5, issue #188).
	for _, tc := range []struct {
		id   uuid.UUID
		want string
	}{{pendingApprovalID, "expired"}, {approvedApprovalID, "approved"}} {
		var got string
		if err := pool.QueryRow(ctx, `SELECT status FROM approvals WHERE id = $1`, tc.id).Scan(&got); err != nil {
			t.Fatalf("read approval %s: %v", tc.id, err)
		}
		if got != tc.want {
			t.Fatalf("approval %s status = %q, want %q", tc.id, got, tc.want)
		}
	}
	if n := countApprovalExpiredAudit(t, ctx, pool, pendingApprovalID); n != 1 {
		t.Fatalf("approval_expired audit records = %d, want 1", n)
	}

	// ── 5a. Re-kill while the execution is still open (terminating window) ──
	// With the worker stopped the execution is still open and the run row
	// still reads outcome='running', so the immediate re-kill takes the 202
	// terminating path again and re-runs expiry. Seed a fresh pending approval
	// after the first 202 so the re-kill's expiry has a row to expire.
	secondPendingID := seedKillTestApproval(t, ctx, pool, runID, "pending")
	reKillRec := killTestRequest(router, http.MethodPost, target+"/kill",
		`{"reason":"re-kill in terminating window"}`)
	if reKillRec.Code != http.StatusAccepted {
		t.Fatalf("re-kill status = %d, want 202: %s", reKillRec.Code, reKillRec.Body.String())
	}
	var reAccepted domain.KillAccepted
	if err := json.Unmarshal(reKillRec.Body.Bytes(), &reAccepted); err != nil {
		t.Fatalf("decode the re-kill 202 body %q: %v", reKillRec.Body.String(), err)
	}
	if reAccepted.Status != "terminating" || reAccepted.RunID != runID {
		t.Fatalf("re-kill body = %+v, want {terminating %s}", reAccepted, runID)
	}
	var seededStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM approvals WHERE id = $1`, secondPendingID).Scan(&seededStatus); err != nil {
		t.Fatalf("read seeded approval %s: %v", secondPendingID, err)
	}
	if seededStatus != "expired" {
		t.Fatalf("seeded approval %s status = %q, want expired", secondPendingID, seededStatus)
	}
	if n := countApprovalExpiredAudit(t, ctx, pool, secondPendingID); n != 1 {
		t.Fatalf("seeded approval_expired audit records = %d, want 1", n)
	}
	t.Logf("re-kill in terminating window -> 202; seeded approval %s expired", secondPendingID)

	// Let the restarted worker process the pending cancellation.
	worker.Start()

	// The cancel really reached Temporal: the execution closes as CANCELED.
	if err := waitForWorkflowCanceled(ctx, observer, "run-"+runID.String(), 2*time.Minute); err != nil {
		t.Fatalf("the Temporal execution did not close as canceled: %v", err)
	}
	t.Logf("Temporal execution run-%s closed as CANCELED in %s", runID, time.Since(killStart).Round(time.Millisecond))

	// ── 6. Poll the run read until outcome='cancelled' ───────────────
	detail := pollRunDetail(t, router, target, string(domain.OutcomeCancelled), 2*time.Minute)
	if detail.Outcome != string(domain.OutcomeCancelled) {
		t.Fatalf("outcome after kill = %q, want cancelled", detail.Outcome)
	}
	if detail.Status != "build" {
		t.Fatalf("status after kill = %q, want build (the kill must not move the SDLC state)", detail.Status)
	}
	t.Logf("GET %s -> outcome=%s status=%s after %s", target, detail.Outcome, detail.Status, time.Since(killStart).Round(time.Second))

	// The kill is audited before the cancel (fail-closed, ADR-028 §5).
	if n := countKillAudit(t, ctx, pool, runID); n != 1 {
		t.Fatalf("run_killed audit records = %d, want 1", n)
	}

	// ── 7. Kill of the terminal run -> 409 ───────────────────────────
	repeat := killTestRequest(router, http.MethodPost, target+"/kill", "")
	if repeat.Code != http.StatusConflict {
		t.Fatalf("kill of a cancelled run = %d, want 409: %s", repeat.Code, repeat.Body.String())
	}
	t.Logf("POST /kill again -> 409 %s", strings.TrimSpace(repeat.Body.String()))

	if status := describeWorkflowStatus(ctx, observer, "run-"+runID.String()); status != enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED {
		t.Fatalf("final Temporal status = %s, want CANCELED", status)
	}
}

// ── containers ─────────────────────────────────────────────────────

// requireKillTestDocker fails on CI and skips locally when Docker is absent,
// matching apps/worker/internal/testutil.StartPostgres.
func requireKillTestDocker(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, "docker", "info").CombinedOutput(); err != nil {
		if ci := os.Getenv("CI"); ci != "" && ci != "false" {
			t.Fatalf("Docker is required for the kill switch integration test on CI: %s", strings.TrimSpace(string(output)))
		}
		t.Skipf("Docker unavailable; skipping: %s", strings.TrimSpace(string(output)))
	}
}

// startKillTestPostgres starts the PostgreSQL container (testcontainers, the
// pattern of apps/worker/internal/testutil/postgres.go), applies the kill-path
// migrations and returns the pool plus the host DSN the worker subprocess uses.
func startKillTestPostgres(ctx context.Context, t *testing.T, net *testcontainers.DockerNetwork) (*pgxpool.Pool, string) {
	t.Helper()

	container, err := postgrescontainer.Run(ctx, postgresImage,
		postgrescontainer.WithDatabase(postgresDB),
		postgrescontainer.WithUsername(postgresDB),
		postgrescontainer.WithPassword(postgresDB),
		postgrescontainer.BasicWaitStrategies(),
		network.WithNetwork([]string{postgresAlias}, net),
	)
	if err != nil {
		t.Fatalf("start the PostgreSQL container: %v", err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Errorf("terminate the PostgreSQL container: %v", err)
		}
	})

	dsn := container.MustConnectionString(ctx, "sslmode=disable")
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("create the PostgreSQL pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping the PostgreSQL container: %v", err)
	}

	root := killTestRepoRoot(t)
	for _, name := range killRunMigrations {
		contents, err := os.ReadFile(filepath.Join(root, "migrations", "postgres", name))
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := pool.Exec(ctx, string(contents)); err != nil {
			t.Fatalf("apply migration %s: %v", name, err)
		}
	}
	return pool, dsn
}

// startKillTestTemporal starts temporalio/auto-setup against that PostgreSQL
// and returns the host:port the host process (API + worker) dials.
func startKillTestTemporal(ctx context.Context, t *testing.T, net *testcontainers.DockerNetwork) string {
	t.Helper()

	// The Temporal user is the PostgreSQL superuser the testcontainers module
	// created (user == database == postgresDB); auto-setup creates the
	// temporal and temporal_visibility databases with it.
	container, err := testcontainers.Run(ctx, temporalImage,
		network.WithNetwork([]string{"kill-e2e-temporal"}, net),
		testcontainers.WithEnv(map[string]string{
			"DB":                                "postgres12",
			"DB_PORT":                           "5432",
			"POSTGRES_SEEDS":                    postgresAlias,
			"POSTGRES_USER":                     postgresDB,
			"POSTGRES_PWD":                      postgresDB,
			"DBNAME":                            "temporal",
			"VISIBILITY_DBNAME":                 "temporal_visibility",
			"DEFAULT_NAMESPACE_RETENTION":       "1h",
			"SKIP_ADD_CUSTOM_SEARCH_ATTRIBUTES": "true",
		}),
		testcontainers.WithExposedPorts(temporalPort),
		testcontainers.WithWaitStrategyAndDeadline(3*time.Minute,
			wait.ForListeningPort(temporalPort),
			wait.ForLog(temporalLogReady),
		),
	)
	if err != nil {
		t.Fatalf("start the Temporal container: %v", err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Errorf("terminate the Temporal container: %v", err)
		}
	})

	mapped, err := container.MappedPort(ctx, temporalPort)
	if err != nil {
		t.Fatalf("map the Temporal port: %v", err)
	}
	return "127.0.0.1:" + mapped.Port()
}

// waitForTemporalServing blocks until the server answers the SDK health check.
func waitForTemporalServing(t *testing.T, host string) {
	t.Helper()
	client, err := temporalclient.Dial(temporalclient.Options{HostPort: host})
	if err != nil {
		t.Fatalf("dial Temporal for the health check: %v", err)
	}
	defer client.Close()

	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := client.CheckHealth(context.Background(), &temporalclient.CheckHealthRequest{}); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Temporal at %s never became healthy", host)
		}
		time.Sleep(time.Second)
	}
}

// ── worker subprocess ──────────────────────────────────────────────

// killTestWorker is the real worker subprocess. It can be stopped and started
// again on the same task queue so the test can hold an execution open in the
// terminating window: with no worker polling, Temporal accepts the cancel but
// cannot dispatch the workflow task.
type killTestWorker struct {
	t      *testing.T
	root   string
	binary string
	env    []string
	logs   *syncBuffer
	cmd    *exec.Cmd
}

// startKillTestWorker builds the real worker binary and runs it as a child
// process. A prebuilt binary (rather than `go run`) is used deliberately: the
// process tree stays a single command, so the test can kill and reap the
// worker itself instead of chasing the child `go run` spawns.
func startKillTestWorker(t *testing.T, root, temporalHost, dsn, taskQueue, contractPath string) *killTestWorker {
	t.Helper()

	w := &killTestWorker{
		t:      t,
		root:   root,
		binary: buildKillTestWorker(t, root),
		logs:   &syncBuffer{},
		env: killTestEnv(map[string]string{
			"TEMPORAL_HOST":          temporalHost,
			"AI_TEMPORAL_TASK_QUEUE": taskQueue,
			"DATABASE_URL":           dsn,
			// The worker resolves the transition table from this path (issue #169
			// Stage 3); the test runs from apps/api, so the default relative path
			// would not resolve.
			"SDLC_CONTRACT_PATH": contractPath,
			// NATS and the gateways are optional by design (cmd/main.go degrades to
			// a no-op publisher and builds lazy HTTP clients). Pointing NATS at a
			// closed port proves the degrade path and keeps the test independent of
			// whatever else runs on the developer machine.
			"AI_NATS_URL": "nats://127.0.0.1:1",
		}),
	}
	w.Start()
	t.Cleanup(w.Stop)
	return w
}

// Start launches the worker subprocess.
func (w *killTestWorker) Start() {
	w.t.Helper()
	cmd := exec.Command(w.binary)
	cmd.Dir = w.root
	cmd.Env = w.env
	cmd.Stdout = w.logs
	cmd.Stderr = w.logs
	if err := cmd.Start(); err != nil {
		w.t.Fatalf("start the worker subprocess: %v", err)
	}
	w.cmd = cmd
}

// Stop kills the worker subprocess and reaps it. The worker blocks forever by
// design, so it only exits because of the Kill: the exit error is expected and
// not a test failure. Stop is idempotent.
func (w *killTestWorker) Stop() {
	if w.cmd == nil || w.cmd.Process == nil {
		return
	}
	_ = w.cmd.Process.Kill()
	_ = w.cmd.Wait()
	w.cmd = nil
	if w.t.Failed() {
		w.t.Logf("worker output:\n%s", w.logs.String())
	}
}

// buildKillTestWorker compiles apps/worker/cmd into a temporary directory.
func buildKillTestWorker(t *testing.T, root string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "ai-sdlc-factory-worker")
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	build := exec.Command("go", "build", "-o", out, "./cmd")
	build.Dir = filepath.Join(root, "apps", "worker")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the worker binary: %v\n%s", err, output)
	}
	return out
}

// killTestEnv returns os.Environ() with the overrides applied, de-duplicated
// so a key never appears twice in the child environment.
func killTestEnv(overrides map[string]string) []string {
	merged := make(map[string]string, len(overrides))
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		merged[key] = value
	}
	for key, value := range overrides {
		merged[key] = value
	}
	keys := make([]string, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+merged[key])
	}
	return env
}

// ── database fixtures ──────────────────────────────────────────────

// seedKillTestWorkspace inserts the workspace the run and audit rows point at.
func seedKillTestWorkspace(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, owner_id) VALUES ($1, $2, $3)`,
		killWorkspace, "kill-e2e", "human:"+killAuthor.String()); err != nil {
		t.Fatalf("seed the workspace: %v", err)
	}
}

// seedKillTestRun inserts the run row the workflow adopts (its CreateRun is
// ON CONFLICT DO NOTHING) with outcome='running' and a non-terminal SDLC
// status. This is the fixture pattern of
// apps/worker/internal/workflow/run_cancellation_integration_test.go.
func seedKillTestRun(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, status string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO runs (id, workspace_id, name, status, outcome)
		VALUES ($1, $2, $3, $4, 'running')`,
		runID, killWorkspace, "kill switch real-path e2e", status); err != nil {
		t.Fatalf("seed the run row: %v", err)
	}
}

// waitForRunParked waits until the workflow created the stage run of the
// current state: that insert is the last thing RunWorkflow does before it
// blocks on the transition_request signal of transition 3.11.
func waitForRunParked(ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM stage_runs WHERE run_id = $1`, runID).Scan(&count); err != nil {
			return fmt.Errorf("read the stage runs of %s: %w", runID, err)
		}
		if count > 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no stage run after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// seedKillTestApproval inserts one approval row of the run in the given status
// and returns its id.
func seedKillTestApproval(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO approvals (id, workspace_id, gate_name, status, requested_by, risk_level, workflow_id, run_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		id, killWorkspace, "human_approval", status, killAuthor, "R3", "run-"+runID.String(), runID); err != nil {
		t.Fatalf("seed approval row: %v", err)
	}
	return id
}

// countApprovalExpiredAudit counts the approval_expired records of one approval.
func countApprovalExpiredAudit(t *testing.T, ctx context.Context, pool *pgxpool.Pool, approvalID uuid.UUID) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM audit_log
		WHERE workspace_id = $1 AND action = $2 AND resource_id = $3`,
		killWorkspace, sdkaudit.ActionApprovalExpired, approvalID.String()).Scan(&count); err != nil {
		t.Fatalf("read the approval_expired audit records: %v", err)
	}
	return count
}

// countKillAudit counts the run_killed records the handler appended.
func countKillAudit(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM audit_log
		WHERE workspace_id = $1 AND action = $2 AND resource_id = $3`,
		killWorkspace, sdkaudit.ActionRunKilled, runID.String()).Scan(&count); err != nil {
		t.Fatalf("read the kill audit records: %v", err)
	}
	return count
}

// ── Temporal assertions ────────────────────────────────────────────

// waitForWorkflowCanceled polls DescribeWorkflowExecution until the execution
// reports CANCELED, i.e. the cancel sent by the handler reached the server and
// the worker completed the workflow as canceled.
func waitForWorkflowCanceled(ctx context.Context, client temporalclient.Client, workflowID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		status := describeWorkflowStatus(ctx, client, workflowID)
		switch status {
		case enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED:
			return nil
		case enumspb.WORKFLOW_EXECUTION_STATUS_FAILED, enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT:
			return fmt.Errorf("execution %s ended %s instead of CANCELED", workflowID, status)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("execution %s still %s after %s", workflowID, status, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func describeWorkflowStatus(ctx context.Context, client temporalclient.Client, workflowID string) enumspb.WorkflowExecutionStatus {
	desc, err := client.DescribeWorkflowExecution(ctx, workflowID, "")
	if err != nil {
		return enumspb.WORKFLOW_EXECUTION_STATUS_UNSPECIFIED
	}
	return desc.GetWorkflowExecutionInfo().GetStatus()
}

// ── HTTP helpers ───────────────────────────────────────────────────

// killTestRouter wires the endpoints the flow exercises: the kill (the subject
// of the test) and the run read used to poll the outcome. RBAC itself is unit
// covered (runs_rbac_test.go); here the handler is called directly, with the
// tenant identity injected into the context the way the auth middleware does.
func killTestRouter(h *runshandler.RunHandler) http.Handler {
	r := chi.NewRouter()
	r.Get("/api/v1/runs/{id}", h.Get)
	r.Post("/api/v1/runs/{id}/kill", h.KillRun)
	return r
}

func killTestRequest(router http.Handler, method, target, body string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	req = req.WithContext(identity.WithTenant(req.Context(), killWorkspace, killAuthor))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// pollRunDetail GETs the run until its outcome equals want (or the deadline
// passes) and returns the last observed detail.
func pollRunDetail(t *testing.T, router http.Handler, target, want string, timeout time.Duration) domain.RunDetail {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last domain.RunDetail
	for {
		rec := killTestRequest(router, http.MethodGet, target, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET run status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		var detail domain.RunDetail
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
			t.Fatalf("decode the run detail %q: %v", rec.Body.String(), err)
		}
		last = detail
		if detail.Outcome == want {
			return last
		}
		if time.Now().After(deadline) {
			return last
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// ── misc helpers ───────────────────────────────────────────────────

// runWorkflowInput mirrors the JSON shape of the worker's workflow.RunInput
// (the same shape apps/api sends in RunHandler.Create, which cannot import the
// worker module).
type runWorkflowInput struct {
	WorkspaceID    uuid.UUID `json:"workspace_id"`
	RunID          uuid.UUID `json:"run_id,omitempty"`
	IdempotencyKey string    `json:"idempotency_key"`
	Name           string    `json:"name"`
	Goal           string    `json:"goal,omitempty"`
	RequestedBy    uuid.UUID `json:"requested_by,omitempty"`
}

// syncBuffer collects the worker subprocess output for the failure report.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// killTestRepoRoot walks up from the test's working directory to the repository
// root (the same rule as apps/worker/internal/testutil.repoRoot).
func killTestRepoRoot(t *testing.T) string {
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
			t.Fatal("could not locate the repository root")
		}
		dir = parent
	}
}
