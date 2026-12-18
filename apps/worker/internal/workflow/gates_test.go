package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"
	tdactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	gateact "github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/activity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/audit"
	"github.com/sapelyuk/ai-sdlc-factory/apps/worker/internal/gates"
	sdkaudit "github.com/sapelyuk/ai-sdlc-factory/packages/sdk-go/audit"
)

// gateRunner is a tiny workflow that executes WaitGate once so the test
// environment can drive it with mocked activities.
func gateRunner(ctx workflow.Context, in WaitGateInput) (GateOutcome, error) {
	return WaitGate(ctx, in)
}

// twoGateRunnerInput carries two sequential gate waits that share one
// workflow execution, which is the shape needed to prove that a decision
// delivered for the second request survives the first gate.
type twoGateRunnerInput struct {
	First  WaitGateInput
	Second WaitGateInput
}

// twoGateRunner runs WaitGate twice with a workflow-scoped signal buffer, the
// same way ChainWorkflow does.
func twoGateRunner(ctx workflow.Context, in twoGateRunnerInput) ([]GateOutcome, error) {
	var buf ApprovalSignalBuffer
	first := in.First
	first.Signals = &buf
	second := in.Second
	second.Signals = &buf

	var out []GateOutcome
	for _, i := range []WaitGateInput{first, second} {
		o, err := WaitGate(ctx, i)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

// GateSuite tests the WaitGate workflow helper with mocked gate activities.
type GateSuite struct {
	suite.Suite
	testsuite.WorkflowTestSuite
	env *testsuite.TestWorkflowEnvironment

	checkOut    gateact.GateCheckOutput
	checkErr    error
	checkCalls  int
	createdID   string
	createIDs   []string
	createCalls int
	pollStatus  string
	pollReason  string
	pollErr     error
	pollCalls   int
	expireCalls int
	expireOut   gates.ExpiredApproval
	expireErr   error
	decideCalls int
	decideErr   error
	decidedOK   *bool
	auditEvents *mockAuditActivity
}

// nextApprovalID returns the ID the create activity should hand out. A test
// that needs several requests in one execution queues them up front.
func (s *GateSuite) nextApprovalID() string {
	if len(s.createIDs) > 0 {
		id := s.createIDs[0]
		s.createIDs = s.createIDs[1:]
		return id
	}
	return s.createdID
}

func (s *GateSuite) SetupTest() {
	s.env = s.NewTestWorkflowEnvironment()
	s.checkOut = gateact.GateCheckOutput{}
	s.checkErr = nil
	s.checkCalls = 0
	s.createdID = uuid.New().String()
	s.createIDs = nil
	s.createCalls = 0
	s.pollStatus = string(gates.ApprovalPending)
	s.pollReason = ""
	s.pollErr = nil
	s.pollCalls = 0
	s.expireCalls = 0
	s.expireOut = gates.ExpiredApproval{}
	s.expireErr = nil
	s.decideCalls = 0
	s.decideErr = nil
	s.decidedOK = nil
	s.auditEvents = &mockAuditActivity{}

	s.env.RegisterActivityWithOptions(func(_ context.Context, _ gateact.GateCheckInput) (gateact.GateCheckOutput, error) {
		s.checkCalls++
		return s.checkOut, s.checkErr
	}, tdactivity.RegisterOptions{Name: GateCheckActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, _ gateact.ApprovalCreateInput) (gateact.ApprovalCreateOutput, error) {
		s.createCalls++
		return gateact.ApprovalCreateOutput{ApprovalID: s.nextApprovalID()}, nil
	}, tdactivity.RegisterOptions{Name: ApprovalCreateActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, _ gateact.ApprovalPollInput) (gateact.ApprovalPollOutput, error) {
		s.pollCalls++
		return gateact.ApprovalPollOutput{Status: s.pollStatus, Reason: s.pollReason}, s.pollErr
	}, tdactivity.RegisterOptions{Name: ApprovalPollActivityName})

	s.env.RegisterActivityWithOptions(func(_ context.Context, _ gateact.ApprovalExpireInput) (gates.ExpiredApproval, error) {
		s.expireCalls++
		return s.expireOut, s.expireErr
	}, tdactivity.RegisterOptions{Name: ApprovalExpireActivityName})

	s.env.RegisterActivityWithOptions(s.auditEvents.Execute, tdactivity.RegisterOptions{
		Name: AuditRecordActivityName,
	})

	s.env.RegisterActivityWithOptions(func(_ context.Context, in gateact.ApprovalDecideInput) error {
		s.decideCalls++
		v := in.Approved
		s.decidedOK = &v
		return s.decideErr
	}, tdactivity.RegisterOptions{Name: ApprovalDecideActivityName})

	s.env.RegisterWorkflow(gateRunner)
	s.env.RegisterWorkflow(twoGateRunner)
}

func TestGateSuite(t *testing.T) {
	suite.Run(t, new(GateSuite))
}

func (s *GateSuite) run(in WaitGateInput) (GateOutcome, error) {
	s.env.ExecuteWorkflow(gateRunner, in)
	s.True(s.env.IsWorkflowCompleted())
	var out GateOutcome
	err := s.env.GetWorkflowResult(&out)
	if err != nil {
		return GateOutcome{}, err
	}
	return out, nil
}

// An auto gate whose condition holds passes with a single check and never
// touches the approval queue.
func (s *GateSuite) TestAutoGatePassed() {
	s.checkOut = gateact.GateCheckOutput{Approved: true, GateType: string(gates.GateTypeAuto)}
	out, err := s.run(WaitGateInput{WorkspaceID: uuid.New(), Name: gates.GateCIGreen})
	s.NoError(err)
	s.True(out.IsPassed())
	s.Equal(1, s.checkCalls)
	s.Equal(0, s.createCalls)
	s.Equal(0, s.pollCalls)
}

// An auto gate that returns a blocking reason is reported as rejected without
// an approval round.
func (s *GateSuite) TestAutoGateBlocked() {
	s.checkOut = gateact.GateCheckOutput{
		GateType: string(gates.GateTypeAuto),
		Reason:   "CI checks are not green",
	}
	out, err := s.run(WaitGateInput{WorkspaceID: uuid.New(), Name: gates.GateCIGreen})
	s.NoError(err)
	s.True(out.IsBlocked())
	s.Contains(out.Reason, "not green")
	s.Equal(0, s.createCalls)
}

// A human_approval request approved through the queue (poll path) passes.
func (s *GateSuite) TestHumanApprovalPollApproved() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}
	s.pollStatus = string(gates.ApprovalApproved)

	out, err := s.run(WaitGateInput{
		WorkspaceID: uuid.New(),
		Name:        gates.GateProdApproved,
		Timeout:     time.Hour,
	})
	s.NoError(err)
	s.True(out.IsPassed())
	s.Equal(s.createdID, out.ApprovalID)
	s.Equal(1, s.createCalls)
	s.Equal(1, s.pollCalls)
	s.Equal(0, s.expireCalls)
}

// A rejection carries the reviewer comment as the blocking reason.
func (s *GateSuite) TestHumanApprovalPollRejected() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}
	s.pollStatus = string(gates.ApprovalRejected)
	s.pollReason = "schema is wrong"

	out, err := s.run(WaitGateInput{
		WorkspaceID: uuid.New(),
		Name:        gates.GateProdApproved,
		Timeout:     time.Hour,
	})
	s.NoError(err)
	s.True(out.Rejected)
	s.Equal("schema is wrong", out.Reason)
}

// approvalExpiredEvents returns the approval_expired events recorded by the gate.
func (s *GateSuite) approvalExpiredEvents() []audit.Event {
	var out []audit.Event
	for _, ev := range s.auditEvents.events {
		if ev.Action == sdkaudit.ActionApprovalExpired {
			out = append(out, ev)
		}
	}
	return out
}

// A request already expired in the queue blocks the transition. The poll
// discovery path does not call Expire and must not emit approval_expired.
func (s *GateSuite) TestHumanApprovalPollExpired() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}
	s.pollStatus = string(gates.ApprovalExpired)

	out, err := s.run(WaitGateInput{
		WorkspaceID: uuid.New(),
		Name:        gates.GateProdApproved,
		Timeout:     time.Hour,
	})
	s.NoError(err)
	s.True(out.Timeout)
	s.Equal(0, s.expireCalls)
	s.Empty(s.approvalExpiredEvents(), "poll-discovery must not emit approval_expired")
}

// Nobody answers before the deadline: the workflow expires the request and
// blocks the transition (SDLC_STATE_MACHINE.md §7).
func (s *GateSuite) TestHumanApprovalDeadline() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}
	// The queue never receives a decision.
	s.pollStatus = string(gates.ApprovalPending)

	out, err := s.run(WaitGateInput{
		WorkspaceID: uuid.New(),
		Name:        gates.GateProdApproved,
		Timeout:     90 * time.Second,
	})
	s.NoError(err)
	s.True(out.Timeout)
	s.Equal(1, s.expireCalls)
	s.Greater(s.pollCalls, 0)
}

// runDeadline drives WaitGate to a fired deadline and asserts the timeout
// outcome.
func (s *GateSuite) runDeadline(ws uuid.UUID, expireOut gates.ExpiredApproval, expireErr error) {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}
	s.pollStatus = string(gates.ApprovalPending)
	s.expireOut, s.expireErr = expireOut, expireErr

	out, err := s.run(WaitGateInput{WorkspaceID: ws, Name: gates.GateProdApproved, Timeout: 90 * time.Second})
	s.NoError(err)
	s.True(out.Timeout)
}

// A fired deadline that transitioned a pending row emits exactly one
// approval_expired audit event with the worker actor and the deadline trigger.
func (s *GateSuite) TestHumanApprovalDeadlineEmitsAudit() {
	ws, requester, runID := uuid.New(), uuid.New(), uuid.New()
	s.runDeadline(ws, gates.ExpiredApproval{
		Expired: true, ApprovalID: s.createdID, WorkspaceID: ws.String(),
		RunID: runID.String(), WorkflowID: "wf-approval-1", GateName: gates.GateProdApproved,
		RequestedBy: requester.String(), RiskLevel: "R3",
	}, nil)
	s.Equal(1, s.expireCalls)

	events := s.approvalExpiredEvents()
	s.Require().Len(events, 1)
	ev := events[0]
	s.Equal(ws, ev.WorkspaceID)
	s.Equal(sdkaudit.SystemActor("worker"), ev.ActorID)
	s.Equal(sdkaudit.ActionApprovalExpired, ev.Action)
	s.Equal("approval_expired:"+s.createdID, ev.IdempotencyKey)
	s.Equal(s.createdID, ev.ResourceID)
	// Exact details: no kill_idempotency_key / killed_by fields.
	s.Equal(map[string]any{
		"approval_id": s.createdID, "run_id": runID.String(), "workflow_id": "wf-approval-1",
		"gate_name": gates.GateProdApproved, "requested_by": requester.String(), "risk_level": "R3",
		"previous_status": "pending", "trigger": "deadline",
	}, ev.Details)
}

// An expiry that did not transition a row emits no event: the API kill won the
// race (or the row was already expired/decided), or the row is missing.
func (s *GateSuite) TestHumanApprovalDeadlineNoAuditWithoutTransition() {
	for _, tc := range []struct {
		name string
		out  gates.ExpiredApproval
		err  error
	}{
		{"api-won-or-already-expired", gates.ExpiredApproval{Expired: false}, nil},
		{"row-missing", gates.ExpiredApproval{}, gates.ErrNotFound},
	} {
		s.Run(tc.name, func() {
			s.SetupTest()
			s.runDeadline(uuid.New(), tc.out, tc.err)
			// The activity retries the store error; the fired deadline still
			// emits no event because no row transitioned.
			s.Greater(s.expireCalls, 0)
			s.Empty(s.approvalExpiredEvents())
		})
	}
}

// ChainWorkflow-raised approvals have run_id NULL and RunWorkflow-raised ones an
// empty risk_level: both are copied verbatim, never fabricated as "R3".
func (s *GateSuite) TestHumanApprovalDeadlineAuditEmptyFieldsVerbatim() {
	s.Run("chain-raised-empty-run-id", func() {
		s.SetupTest()
		s.runDeadline(uuid.New(), gates.ExpiredApproval{
			Expired: true, ApprovalID: s.createdID, RunID: "",
			WorkflowID: "chain-wf-1", GateName: gates.GateProdApproved, RiskLevel: "R3",
		}, nil)
		events := s.approvalExpiredEvents()
		s.Require().Len(events, 1)
		s.Equal("", events[0].Details["run_id"])
	})
	s.Run("run-raised-empty-risk-level", func() {
		s.SetupTest()
		s.runDeadline(uuid.New(), gates.ExpiredApproval{
			Expired: true, ApprovalID: s.createdID, RunID: uuid.NewString(),
			WorkflowID: "run-wf-1", GateName: gates.GateProdApproved, RiskLevel: "",
		}, nil)
		events := s.approvalExpiredEvents()
		s.Require().Len(events, 1)
		s.Equal("", events[0].Details["risk_level"])
	})
}

// A decision delivered as a Temporal signal resolves the wait immediately and
// is persisted to the queue.
func (s *GateSuite) TestHumanApprovalSignal() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}

	decider := uuid.New()
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(gates.ApprovalSignalName, gates.ApprovalDecision{
			ApprovalID: s.createdID,
			Approved:   true,
			DecidedBy:  decider.String(),
			Reason:     "looks good to me",
		})
	}, 5*time.Second)

	out, err := s.run(WaitGateInput{
		WorkspaceID: uuid.New(),
		Name:        gates.GateProdApproved,
		Timeout:     time.Hour,
	})
	s.NoError(err)
	s.True(out.IsPassed())
	s.Equal(1, s.decideCalls)
	s.Require().NotNil(s.decidedOK)
	s.True(*s.decidedOK)
	s.Equal(0, s.pollCalls)
}

// A rejection delivered as a signal blocks the transition.
func (s *GateSuite) TestHumanApprovalSignalRejected() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}

	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(gates.ApprovalSignalName, gates.ApprovalDecision{
			ApprovalID: s.createdID,
			Approved:   false,
			Reason:     "not this way",
		})
	}, 5*time.Second)

	out, err := s.run(WaitGateInput{
		WorkspaceID: uuid.New(),
		Name:        gates.GateProdApproved,
		Timeout:     time.Hour,
	})
	s.NoError(err)
	s.True(out.Rejected)
	s.Equal("not this way", out.Reason)
	s.Equal(1, s.decideCalls)
	s.Require().NotNil(s.decidedOK)
	s.False(*s.decidedOK)
}

// A signal that belongs to a different approval request must not resolve the
// wait: the workflow keeps polling until the real decision arrives.
func (s *GateSuite) TestHumanApprovalSignalForOtherRequestIgnored() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}
	s.pollStatus = string(gates.ApprovalApproved)

	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(gates.ApprovalSignalName, gates.ApprovalDecision{
			ApprovalID: uuid.New().String(),
			Approved:   true,
		})
	}, 2*time.Second)

	out, err := s.run(WaitGateInput{
		WorkspaceID: uuid.New(),
		Name:        gates.GateProdApproved,
		Timeout:     time.Hour,
	})
	s.NoError(err)
	s.True(out.IsPassed())
	s.Equal(0, s.decideCalls)
	s.Greater(s.pollCalls, 0)
}

// A decision for a request that no gate is waiting for yet must be kept rather
// than dropped: the gate that owns the request has to resolve from the buffer
// instead of waiting for a re-delivery that never comes (review #119 Major 3.8).
func (s *GateSuite) TestWaitGate_SignalForOtherApproval_NotLost() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}
	firstID := uuid.New().String()
	secondID := uuid.New().String()
	s.createIDs = []string{firstID, secondID}
	// Nobody answers through the queue: if the early decision were dropped the
	// second gate would only reach its deadline.
	s.pollStatus = string(gates.ApprovalPending)

	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(gates.ApprovalSignalName, gates.ApprovalDecision{
			ApprovalID: secondID,
			Approved:   true,
			DecidedBy:  uuid.New().String(),
			Reason:     "decided before the gate asked",
		})
	}, 2*time.Second)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(gates.ApprovalSignalName, gates.ApprovalDecision{
			ApprovalID: firstID,
			Approved:   true,
			DecidedBy:  uuid.New().String(),
		})
	}, 4*time.Second)

	s.env.ExecuteWorkflow(twoGateRunner, twoGateRunnerInput{
		First:  WaitGateInput{WorkspaceID: uuid.New(), Name: gates.GateCIGreen, Timeout: time.Hour},
		Second: WaitGateInput{WorkspaceID: uuid.New(), Name: gates.GateProdApproved, Timeout: time.Hour},
	})
	s.Require().True(s.env.IsWorkflowCompleted())
	s.Require().NoError(s.env.GetWorkflowError())

	var outs []GateOutcome
	s.Require().NoError(s.env.GetWorkflowResult(&outs))
	s.Require().Len(outs, 2)
	s.Equal(firstID, outs[0].ApprovalID)
	s.True(outs[0].IsPassed())
	s.Equal(secondID, outs[1].ApprovalID)
	s.True(outs[1].IsPassed(), "an early decision must not be lost: a timeout proves it was")
	s.False(outs[1].Timeout)
	s.Equal(2, s.decideCalls)
	s.Equal(0, s.pollCalls)
	s.Equal(0, s.expireCalls)
}

// A decision that cannot be persisted must fail the workflow: continuing would
// let the gate act on a decision the approval queue never recorded
// (review #119 Major 3.7).
func (s *GateSuite) TestWaitGate_SignalReceived_PersistFails_ReturnsError() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}
	s.decideErr = errors.New("database unreachable")

	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(gates.ApprovalSignalName, gates.ApprovalDecision{
			ApprovalID: s.createdID,
			Approved:   true,
			DecidedBy:  uuid.New().String(),
		})
	}, 5*time.Second)

	s.env.ExecuteWorkflow(gateRunner, WaitGateInput{
		WorkspaceID: uuid.New(), Name: gates.GateProdApproved, Timeout: time.Hour,
	})
	s.Require().True(s.env.IsWorkflowCompleted())
	err := s.env.GetWorkflowError()
	s.Require().Error(err)
	s.Contains(err.Error(), "persist decision")
	s.Greater(s.decideCalls, 0)
	// The gate must not fall back to polling after the decision was lost.
	s.Equal(0, s.pollCalls)
	s.Equal(0, s.expireCalls)
}

// The signal buffer itself: a stored decision is handed out once, an unknown
// ID is a miss, and a decision without an ID is dropped.
func TestApprovalSignalBuffer(t *testing.T) {
	id := uuid.NewString()
	other := uuid.NewString()

	var buf ApprovalSignalBuffer
	if _, ok := buf.take(id); ok {
		t.Error("take on an empty buffer must miss")
	}

	buf.put(gates.ApprovalDecision{ApprovalID: id, Approved: true})
	d, ok := buf.take(id)
	if !ok || !d.Approved {
		t.Fatalf("take after put = (%v,%v), want the buffered decision", d, ok)
	}
	if _, ok := buf.take(id); ok {
		t.Error("take must consume the buffered decision")
	}

	// A duplicate delivery overwrites the earlier one, keeping the latest.
	buf.put(gates.ApprovalDecision{ApprovalID: id, Approved: true, Reason: "first"})
	buf.put(gates.ApprovalDecision{ApprovalID: id, Approved: false, Reason: "second"})
	d, ok = buf.take(id)
	if !ok || d.Reason != "second" {
		t.Errorf("take after duplicate put = (%v,%q), want the latest decision", ok, d.Reason)
	}

	// A decision with no ID cannot be routed to any gate.
	buf.put(gates.ApprovalDecision{Approved: true})
	if _, ok := buf.take(""); ok {
		t.Error("a decision without an approval ID must not be buffered")
	}

	// Different IDs do not interfere.
	buf.put(gates.ApprovalDecision{ApprovalID: id, Approved: true})
	buf.put(gates.ApprovalDecision{ApprovalID: other, Approved: false})
	if _, ok := buf.take(other); !ok {
		t.Error("take(other) should hit")
	}
	if _, ok := buf.take(id); !ok {
		t.Error("take(id) should still hit after an unrelated take")
	}

	// A nil buffer must be safe to use: WaitGate only substitutes a local one
	// when the caller passed none.
	var nilBuf *ApprovalSignalBuffer
	nilBuf.put(gates.ApprovalDecision{ApprovalID: id})
	if _, ok := nilBuf.take(id); ok {
		t.Error("a nil buffer must never return a decision")
	}
}

// A failing initial check is a workflow error: the platform must not treat a
// broken evaluation as an approval.
func (s *GateSuite) TestCheckErrorFailsWorkflow() {
	s.checkErr = context.DeadlineExceeded
	s.env.ExecuteWorkflow(gateRunner, WaitGateInput{
		WorkspaceID: uuid.New(), Name: gates.GateCIGreen,
	})
	s.True(s.env.IsWorkflowCompleted())
	s.Error(s.env.GetWorkflowError())
}

// A create failure is a workflow error too.
func (s *GateSuite) TestCreateErrorFailsWorkflow() {
	s.checkOut = gateact.GateCheckOutput{Pending: true, GateType: string(gates.GateTypeHumanApproval)}
	s.env.RegisterActivityWithOptions(func(_ context.Context, _ gateact.ApprovalCreateInput) (gateact.ApprovalCreateOutput, error) {
		return gateact.ApprovalCreateOutput{}, context.DeadlineExceeded
	}, tdactivity.RegisterOptions{Name: ApprovalCreateActivityName})

	s.env.ExecuteWorkflow(gateRunner, WaitGateInput{
		WorkspaceID: uuid.New(), Name: gates.GateProdApproved, Timeout: time.Hour,
	})
	s.True(s.env.IsWorkflowCompleted())
	s.Error(s.env.GetWorkflowError())
}

// approvalExpiredRunner writes the approval_expired event twice through the
// real AuditRecord activity, simulating a replayed/re-expired audit write.
func approvalExpiredRunner(ctx workflow.Context, ws uuid.UUID, expired gates.ExpiredApproval) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	recordApprovalExpiredAudit(ctx, ws, expired)
	recordApprovalExpiredAudit(ctx, ws, expired)
	return nil
}

// Re-expiry of the same row reuses the fixed idempotency key and the audit
// store dedupes it to a single record even though the write goes through the
// history-backed AuditRecord activity.
func TestApprovalExpiredAuditReplayDedupe(t *testing.T) {
	logger := sdkaudit.NewLoggerWithStore(&sdkaudit.MemoryStore{})
	ws, approvalID := uuid.New(), uuid.NewString()
	expired := gates.ExpiredApproval{
		Expired: true, ApprovalID: approvalID, WorkspaceID: ws.String(),
		RunID: uuid.NewString(), WorkflowID: "wf-replay-1", GateName: gates.GateProdApproved,
		RequestedBy: uuid.NewString(), RiskLevel: "R3",
	}

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(gateact.NewAuditActivity(logger).Execute, tdactivity.RegisterOptions{
		Name: AuditRecordActivityName,
	})
	env.RegisterWorkflow(approvalExpiredRunner)
	env.ExecuteWorkflow(approvalExpiredRunner, ws, expired)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}

	records, err := logger.Records(context.Background(), ws)
	if err != nil {
		t.Fatalf("records: %v", err)
	}
	var got []sdkaudit.Record
	for _, rec := range records {
		if rec.Action == sdkaudit.ActionApprovalExpired {
			got = append(got, rec)
		}
	}
	if len(got) != 1 {
		t.Fatalf("approval_expired records = %d, want 1", len(got))
	}
	if want := "approval_expired:" + approvalID; got[0].IdempotencyKey != want {
		t.Errorf("idempotency key = %q, want %q", got[0].IdempotencyKey, want)
	}
}

func TestGateOutcomePredicates(t *testing.T) {
	passed := GateOutcome{Passed: true}
	if !passed.IsPassed() {
		t.Error("expected passed")
	}
	if passed.IsBlocked() {
		t.Error("expected not blocked")
	}
	rejected := GateOutcome{Rejected: true}
	if !rejected.IsBlocked() {
		t.Error("expected blocked")
	}
	expired := GateOutcome{Timeout: true}
	if !expired.IsBlocked() {
		t.Error("expected blocked")
	}
}
