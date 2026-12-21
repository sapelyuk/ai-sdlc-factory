// Command worker starts the ai-sdlc-factory Temporal worker.
//
// It registers TaskRunWorkflow, ChainWorkflow, SDLCWorkflow, and
// AgentStepActivity on the ai-sdlc-factory task queue. See issues #104, #21.
package main

import (
	"context"
	"log"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	temporalactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/agent"
	httpproto "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/client"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/config"
	agentctx "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/context"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/gates"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/handoff"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runevents"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	wf "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/workflow"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	// Connect to PostgreSQL for the global audit log (issue #14).
	pool, err := pgxpool.New(context.Background(), cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(context.Background()); err != nil {
		log.Fatalf("database ping: %v", err)
	}

	// Connect to Temporal server.
	tClient, err := client.Dial(client.Options{
		HostPort: cfg.TemporalHost,
	})
	if err != nil {
		log.Fatalf("temporal client: %v", err)
	}
	defer tClient.Close()

	// Build HTTP clients.
	llmClient := httpproto.NewLLMClient(cfg.LLMGatewayURL)
	toolClient := httpproto.NewToolClient(cfg.ToolGatewayURL)
	semClient := httpproto.NewSemanticClient(cfg.SemanticURL)
	kbClient := httpproto.NewKnowledgeClient(cfg.KnowledgeURL)

	// Build context builder and handoff components.
	ctxBuilder := agentctx.NewBuilder(semClient, kbClient)
	hb := handoff.NewBuilder()
	hv, err := handoff.NewValidator()
	if err != nil {
		log.Fatalf("handoff validator: %v", err)
	}

	// Build agent executor.
	executor := agent.NewExecutor(llmClient, toolClient, ctxBuilder, hb, hv)

	// Connect to NATS JetStream for run lifecycle events (issue #169). A broker
	// that cannot be reached must not stop the worker: publishing degrades to a
	// no-op and the log says so, exactly like the audit log degrades when no
	// database is configured.
	var publisher runevents.Publisher = runevents.NopPublisher{}
	if strings.TrimSpace(cfg.NATSURL) != "" {
		jsPublisher, err := runevents.Connect(cfg.NATSURL)
		if err != nil {
			log.Printf("run events: %v (continuing without event publishing)", err)
		} else {
			defer jsPublisher.Close()
			publisher = jsPublisher
		}
	}

	// Create Temporal worker.
	w := worker.New(tClient, cfg.TaskQueue, worker.Options{})

	// Register workflows.
	w.RegisterWorkflow(wf.TaskRunWorkflow)
	w.RegisterWorkflow(wf.ChainWorkflow)
	w.RegisterWorkflow(wf.SDLCWorkflow)
	w.RegisterWorkflow(wf.RunWorkflow)

	// Register activities.
	stepActivity := activity.NewAgentStepActivity(executor)
	w.RegisterActivity(stepActivity.Execute)
	// Every audit-worthy step of a run is appended to the global tamper-evident
	// audit log through this activity (issue #14).
	auditActivity := activity.NewAuditActivity(sdkaudit.NewLogger(pool))
	w.RegisterActivityWithOptions(auditActivity.Execute, temporalactivity.RegisterOptions{
		Name: wf.AuditRecordActivityName,
	})

	// Register gate activities (issue #20).
	gateStore := gates.NewPostgresStore(pool)
	gateSvc := gates.NewService(gates.WithApprovalStore(gateStore))
	w.RegisterActivityWithOptions(activity.NewGateCheckActivity(gateSvc).Execute, temporalactivity.RegisterOptions{
		Name: wf.GateCheckActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewApprovalCreateActivity(gateStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.ApprovalCreateActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewApprovalPollActivity(gateStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.ApprovalPollActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewApprovalExpireActivity(gateStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.ApprovalExpireActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewApprovalDecideActivity(gateStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.ApprovalDecideActivityName,
	})

	// Day-level budget check (issue #23): sums the workspace LLM spend of the
	// current UTC day so a chain can fail fast before spending more.
	w.RegisterActivityWithOptions(
		activity.NewBudgetDailyCheckActivity(activity.NewPostgresDaySpendReader(pool)).Execute,
		temporalactivity.RegisterOptions{
			Name: wf.BudgetDailyCheckActivityName,
		})

	// Register run lifecycle activities (issue #169, Stage 2). UpdateRunStatus
	// is the only writer of runs.status (ADR-027): it applies the guarded
	// transition, appends the run_status_changed audit record and publishes the
	// RUN_EVENT_TYPE_STAGE_TRANSITION event.
	runStore := runs.NewPostgresStore(pool)
	runAuditor := sdkaudit.NewLogger(pool)
	w.RegisterActivityWithOptions(activity.NewCreateRunActivity(runStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.CreateRunActivityName,
	})
	w.RegisterActivityWithOptions(
		activity.NewUpdateRunStatusActivity(runStore, runAuditor, publisher).Execute,
		temporalactivity.RegisterOptions{
			Name: wf.UpdateRunStatusActivityName,
		})
	// UpdateRunOutcome records the terminal runs.outcome: cancelled on a kill
	// (ADR-028 §5, #137), succeeded/failed on normal completion (ADR-027 point
	// 3, #190). It writes only the outcome column, never runs.status.
	w.RegisterActivityWithOptions(
		activity.NewUpdateRunOutcomeActivity(runStore).Execute,
		temporalactivity.RegisterOptions{
			Name: wf.UpdateRunOutcomeActivityName,
		})
	w.RegisterActivityWithOptions(activity.NewCreateStageRunActivity(runStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.CreateStageRunActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewUpdateStageRunStatusActivity(runStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.UpdateStageRunStatusActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewCreateTaskRunActivity(runStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.CreateTaskRunActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewUpdateTaskRunStatusActivity(runStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.UpdateTaskRunStatusActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewCleanupRunActivity(runStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.CleanupRunActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewPublishRunEventActivity(publisher).Execute, temporalactivity.RegisterOptions{
		Name: wf.PublishRunEventActivityName,
	})

	// Stage 3 (issue #169): load the SDLC contract from the workspace store
	// and re-read a run on optimistic-lock conflicts.
	w.RegisterActivityWithOptions(activity.NewLoadSDLCContractActivity(cfg.ContractPath()).Execute, temporalactivity.RegisterOptions{
		Name: wf.LoadSDLCContractActivityName,
	})
	w.RegisterActivityWithOptions(activity.NewGetRunActivity(runStore).Execute, temporalactivity.RegisterOptions{
		Name: wf.GetRunActivityName,
	})

	// Start health-check server in background.
	go startHealthz()

	log.Printf("ai-sdlc-factory-worker starting on task queue %q", cfg.TaskQueue)
	if err := w.Start(); err != nil {
		log.Fatalf("worker start: %v", err)
	}

	// Block forever.
	select {}
}

// startHealthz serves GET /healthz for Docker Compose health checks.
func startHealthz() {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	if err := http.ListenAndServe(":8000", mux); err != nil {
		log.Printf("healthz server: %v", err)
	}
}
