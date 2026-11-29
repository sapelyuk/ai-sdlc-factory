package activity

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testcontainersnats "github.com/testcontainers/testcontainers-go/modules/nats"

	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runevents"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/runs"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/testutil"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// activityNATSImage matches the NATS version pinned in
// deploy/compose/docker-compose.yml.
const activityNATSImage = "nats:2.10.29-alpine"

// TestRunLifecycleActivitiesIntegration is the end-to-end proof of the Stage 2
// acceptance criteria: CreateRun -> UpdateRunStatus persists the transition,
// appends the run_status_changed audit record and publishes
// RUN_EVENT_TYPE_STAGE_TRANSITION to a real JetStream; every retried activity
// converges; a rejected transition changes nothing.
func TestRunLifecycleActivitiesIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}

	// audit_log is created by 0007 and transformed by 0014 (hash chain and the
	// unique (workspace_id, idempotency_key) index used by the retry path).
	pool := testutil.StartPostgres(t, "activity_runs_test", []string{
		"0001_init_squads_and_agents.up.sql",
		"0002_init_tasks_and_sdlc.up.sql",
		"0007_init_audit_and_cost.up.sql",
		"0014_global_audit_log.up.sql",
		"0019_runs_outcome_and_specs_snapshot.up.sql",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	natsContainer, err := testcontainersnats.Run(ctx, activityNATSImage)
	require.NoError(t, err, "start NATS container")
	t.Cleanup(func() { _ = natsContainer.Terminate(context.Background()) })
	natsURL, err := natsContainer.ConnectionString(ctx)
	require.NoError(t, err)

	publisher, err := runevents.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(publisher.Close)

	// Subscribe before the first publish so the subscriber sees the event.
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	defer nc.Close()
	js, err := nc.JetStream()
	require.NoError(t, err)
	sub, err := js.SubscribeSync(runevents.StreamSubjects,
		nats.Durable("activity-run-events"), nats.AckExplicit(), nats.DeliverNew())
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	workspaceID := uuid.New()
	seedRunWorkspace(t, ctx, pool, workspaceID)

	store := runs.NewPostgresStore(pool)
	auditor := sdkaudit.NewLogger(pool)

	// ── (C) CreateRun is idempotent on the command key ────────
	createRun := NewCreateRunActivity(store)
	created, err := createRun.Execute(ctx, CreateRunInput{
		WorkspaceID: workspaceID, IdempotencyKey: "command-1", Name: "Run one",
	})
	require.NoError(t, err)
	require.True(t, created.Created)
	assert.Equal(t, "idea", created.Status)
	assert.Equal(t, "running", created.Outcome)

	recreated, err := createRun.Execute(ctx, CreateRunInput{
		WorkspaceID: workspaceID, IdempotencyKey: "command-1", Name: "Run one (retry)",
	})
	require.NoError(t, err)
	assert.False(t, recreated.Created)
	assert.Equal(t, created.RunID, recreated.RunID)
	assert.Equal(t, 1, countRows(t, ctx, pool, `SELECT count(*) FROM runs WHERE workspace_id = $1`, workspaceID),
		"a retried CreateRun must not insert a duplicate")

	// ── (C) CreateStageRun is idempotent per feedback cycle ───
	createStage := NewCreateStageRunActivity(store)
	stage, err := createStage.Execute(ctx, CreateStageRunInput{
		WorkspaceID: workspaceID, RunID: uuid.MustParse(created.RunID),
		IdempotencyKey: "research:1", Name: "Research", StageOrder: 1,
	})
	require.NoError(t, err)
	require.True(t, stage.Created)

	stageRetry, err := createStage.Execute(ctx, CreateStageRunInput{
		WorkspaceID: workspaceID, RunID: uuid.MustParse(created.RunID),
		IdempotencyKey: "research:1", Name: "Research", StageOrder: 1,
	})
	require.NoError(t, err)
	assert.False(t, stageRetry.Created)
	assert.Equal(t, stage.StageRunID, stageRetry.StageRunID)
	assert.Equal(t, 1, countRows(t, ctx, pool,
		`SELECT count(*) FROM stage_runs WHERE run_id = $1`, uuid.MustParse(created.RunID)))

	// ── (B)(D)(E) accepted transition: status + audit + event ─
	runID := uuid.MustParse(created.RunID)
	stageRunID := uuid.MustParse(stage.StageRunID)
	update := NewUpdateRunStatusActivity(store, auditor, publisher)
	// Transition 3.1 of sdlc_transitions.json (idea → research) declares
	// gate null, so the fixture carries no gate name.
	transition := UpdateRunStatusInput{
		WorkspaceID: workspaceID,
		RunID:       runID,
		StageRunID:  &stageRunID,
		From:        "idea",
		To:          "research",
		Actor:       "agent:" + uuid.NewString(),
		Gate:        "",
		Reason:      "auto-approved",
		Sequence:    0,
	}

	applied, err := update.Execute(ctx, transition)
	require.NoError(t, err)
	require.True(t, applied.Applied)
	assert.Equal(t, "research", applied.Status)
	assert.NotZero(t, applied.EventSequence)
	assert.False(t, applied.EventDuplicate)

	// (D) one audit row with the ADR-027 action and the seven details keys.
	var (
		auditActor, auditAction, auditKey, auditResourceID string
		auditDetails                                       []byte
	)
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT actor_id, action, idempotency_key, resource_id, details
		FROM audit_log
		WHERE workspace_id = $1 AND action = $2`,
		workspaceID, sdkaudit.ActionRunStatusChanged,
	).Scan(&auditActor, &auditAction, &auditKey, &auditResourceID, &auditDetails))
	assert.Equal(t, transition.Actor, auditActor)
	assert.Equal(t, sdkaudit.ActionRunStatusChanged, auditAction)
	assert.Equal(t, runID.String()+":0", auditKey)
	assert.Equal(t, runID.String(), auditResourceID)

	var details map[string]any
	require.NoError(t, json.Unmarshal(auditDetails, &details))
	assert.Equal(t, map[string]any{
		"run_id":       runID.String(),
		"stage_run_id": stageRunID.String(),
		"from":         "idea",
		"to":           "research",
		"actor":        transition.Actor,
		"gate":         "",
		"reason":       "auto-approved",
	}, details)

	// (E) the subscriber receives the contract envelope and payload.
	msg, err := sub.NextMsg(10 * time.Second)
	require.NoError(t, err, "subscriber must receive the transition event")
	require.NoError(t, msg.Ack())
	assert.Equal(t, "ai-sdlc-factory.runs."+runID.String()+".events", msg.Subject)
	assert.Equal(t, runID.String()+":0", msg.Header.Get("Nats-Msg-Id"))

	var received runevents.RunEvent
	require.NoError(t, json.Unmarshal(msg.Data, &received))
	assert.Equal(t, runevents.RunEventTypeStageTransition, received.EventType)
	assert.Equal(t, runID.String(), received.RunID)
	assert.Equal(t, runID.String(), received.Payload.RunID)
	assert.Equal(t, stageRunID.String(), received.Payload.StageRunID)
	assert.Equal(t, "idea", received.Payload.From)
	assert.Equal(t, "research", received.Payload.To)
	assert.Equal(t, transition.Actor, received.Payload.Actor)
	assert.Equal(t, "", received.Payload.Gate, "transition 3.1 (idea→research) has no gate in sdlc_transitions.json")
	assert.Equal(t, "auto-approved", received.Payload.Reason)
	assert.WithinDuration(t, time.Now(), received.Timestamp, time.Minute)

	// ── (C) retried transition: audit and event are replayed ──
	replayed, err := update.Execute(ctx, transition)
	require.NoError(t, err)
	assert.False(t, replayed.Applied, "the second application must report Applied=false")
	assert.True(t, replayed.EventDuplicate, "JetStream must deduplicate the retried key")
	assert.Equal(t, 1, countRows(t, ctx, pool, `
		SELECT count(*) FROM audit_log
		WHERE workspace_id = $1 AND idempotency_key = $2`,
		workspaceID, runID.String()+":0"),
		"the audit idempotency key must collapse the retry")
	info, err := js.StreamInfo(runevents.StreamName)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), info.State.Msgs, "the retried event must not be stored twice")
	_, err = sub.NextMsg(2 * time.Second)
	assert.True(t, errors.Is(err, nats.ErrTimeout), "no second message expected, got %v", err)

	// ── (B) rejected transition: conflict, no audit, no event ─
	_, err = update.Execute(ctx, UpdateRunStatusInput{
		WorkspaceID: workspaceID,
		RunID:       runID,
		From:        "idea",
		To:          "requirements",
		Actor:       transition.Actor,
		Sequence:    1,
	})
	requireNonRetryable(t, err, "StatusConflict")

	current, err := store.GetRun(ctx, workspaceID, runID)
	require.NoError(t, err)
	assert.Equal(t, runs.RunStatusResearch, current.Status, "a rejected transition must not move the run")
	assert.Equal(t, 1, countRows(t, ctx, pool, `
		SELECT count(*) FROM audit_log
		WHERE workspace_id = $1 AND action = $2`,
		workspaceID, sdkaudit.ActionRunStatusChanged),
		"a rejected transition must not be audited")
	info, err = js.StreamInfo(runevents.StreamName)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), info.State.Msgs, "a rejected transition must not be published")
}

// seedRunWorkspace inserts the workspace row required by the runs and
// audit_log foreign keys.
func seedRunWorkspace(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ws uuid.UUID) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, ws.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO workspaces (id, name, owner_id) VALUES ($1, 'activity-runs', 'human:test')`, ws)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}

// countRows runs a count(*) query and returns the result.
func countRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(ctx, query, args...).Scan(&count))
	return count
}
