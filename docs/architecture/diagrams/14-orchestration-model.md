# 14 — Orchestration Model

**ai-sdlc-factory — workflows, child workflows, signals, timers and activities (Temporal)**

Source: `A05-orchestration-model.drawio`, verified against `apps/worker/internal/workflow/*`, `apps/api/internal/runs/handler/handler.go`, `apps/api/internal/approvals/handler/approvals.go`, `ADR-027` §8, `ADR-028` §5 and `SDLC_STATE_MACHINE.md` §7 (#217). Two entry paths: `RunWorkflow` (SDLC state machine) and `SDLCWorkflow` → `ChainWorkflow` (agent chains with handoff gates).

```mermaid
flowchart TB
    api["Platform API<br/>ExecuteWorkflow run-&lt;id&gt; · SignalWorkflow transition_request<br/>CancelWorkflow kill (ADR-028 §5) · scheduled initiator → 409 (#184)"]

    subgraph worker["Worker process (task queue ai-sdlc-factory)"]
        subgraph wf["Temporal workflows (Go SDK)"]
            run["RunWorkflow<br/>single writer of runs.status and runs.outcome<br/>state loop over sdlc_transitions.json (S02)<br/>gate rejection → audit stay_in_state · escalation none → return-to-sender<br/>run budget + day check before every child · feedback budget (1 cycle, 24 h deadline)"]
            sdlc["SDLCWorkflow<br/>entry for agent chains<br/>Gate set → ChainWorkflow child, otherwise TaskRunWorkflow child"]
            chain["ChainWorkflow<br/>handoff routing · chain budget (cost / steps)<br/>return-to-sender · edge gate when Gate != nil<br/>max hops DefaultMaxChainLength = 5 (S06)"]
            task["TaskRunWorkflow (child)<br/>audit run_started / task_started · writes task_runs lifecycle<br/>phase 1: sanitize (write_capable) · phase 2: AgentStep loop (S03)<br/>SideEffect idempotency key per step"]
            wg["WaitGate<br/>GateCheck → human_approval: ApprovalCreate<br/>signal approval_decision · 30 s ApprovalPoll · deadline timer (24 h default)<br/>ApprovalExpire on deadline · non-human pending → rejected (S07)"]
        end

        subgraph acts["Activities (retried by Temporal, idempotent)"]
            act0["LoadSDLCContract<br/>reads sdlc_transitions.json"]
            act1["CreateRun<br/>INSERT … ON CONFLICT DO NOTHING<br/>run_id = UUIDv5(workspace, key)"]
            act2["CreateStageRun / UpdateStageRunStatus<br/>key run:state:cycle<br/>stage_runs 1:1 with the 15 SDLC states"]
            act3["UpdateRunStatus / GetRun<br/>guarded UPDATE, optimistic lock<br/>≤ 3 conflict re-reads"]
            act4["AuditRecord<br/>hash-chained event"]
            act5["AgentStep<br/>one ReAct step (LLM + tools)<br/>non-retryable: loop detected, injection suspected, invalid input"]
            act6["GateCheck<br/>evaluate gate"]
            act7["ApprovalCreate / Poll / Expire / Decide<br/>approvals table"]
            act8["BudgetDailyCheck<br/>SUM llm_logical_calls.total_cost_usd (UTC day)"]
            act9["PublishRunEvent<br/>NATS JetStream — registered; not called by workflows — transition events are published by UpdateRunStatus"]
            outcome["UpdateRunOutcome / CleanupRun<br/>disconnected context · uncapped retries<br/>first-writer-wins (WHERE outcome = 'running') · open stage/task rows only"]
        end
    end

    subgraph resilience["Resilience semantics"]
        t6["Durability: workflow state lives in Temporal; a worker crash resumes from history (replay). Workflow code is deterministic — LLM calls, tool calls, DB and time-dependent work are activities; random keys come from workflow.SideEffect.<br/>Retries: activities use exponential backoff (e.g. 1 s → 10 s, 3 attempts for audit); domain errors that must not retry (budget exceeded, loop detected, injection suspected) are non-retryable application errors.<br/>Idempotency: run_id = UUIDv5(workspace, key); workflow id run-&lt;id&gt; (ALLOW_DUPLICATE_FAILED_ONLY → duplicate start = 409); CreateRun ON CONFLICT DO NOTHING; stage run key run:state:cycle; LLM and tool idempotency keys per step.<br/>Human in the loop: signals (transition_request, approval_decision) and timers (deadline, poll) make waits cheap and durable; commands are validated against the contract before they are applied.<br/>Budgets: three enforced levels (step/task, run, day) + month planned; a loop detector lives inside the activity state, so they survive retries and replays."]
    end

    api -->|"start / transition_request / kill"| run
    run -->|"WaitGate (every transition with a gate)"| wg
    run -->|"child: agent states + rework"| task
    sdlc -->|"child"| chain
    chain -->|"child per hop"| task
    chain -->|"edge gate when Gate != nil"| wg
    task -->|"AgentStep (sanitize + ReAct)"| act5
    run -->|"guarded transition"| act3
    run -->|"terminal / kill / panic: outcome + cleanup"| outcome

    classDef api fill:#dae8fc
    classDef workflow fill:#d5e8d4
    classDef activity fill:#85BBF0
    classDef outcome fill:#f8cecc
    classDef note fill:#f5faf4
    class api api
    class run,sdlc,chain,task,wg workflow
    class act0,act1,act2,act3,act4,act5,act6,act7,act8,act9 activity
    class outcome outcome
    class t6 note
```

Reading the diagram: `RunWorkflow` drives the SDLC state loop and is the single writer of `runs.status` and `runs.outcome` (ADR-027 §8). `SDLCWorkflow` chooses between `ChainWorkflow` (agent chains with a handoff gate) and a direct `TaskRunWorkflow` child. `WaitGate` is called by both `RunWorkflow` (every transition with a gate) and `ChainWorkflow` (edge gate when `Gate != nil`). A gate rejection audits `stay_in_state` and does not change status; when the contract escalation is `none`, the producer is re-run through a return-to-sender rework child. The scheduled feedback transition (3.14) is bounded by `MaxFeedbackCycles` (default 1) and a 24 h feedback deadline; on deadline the run stops as `succeeded` (open monitoring stage `approved`, open tasks `completed`).

Outcome writer and cleanup matrix (ADR-027 §8): `recordOutcome` and `cleanupRun` run on a disconnected context with uncapped, bounded-backoff retries and first-writer-wins guards (`WHERE outcome = 'running'`; open stage/task rows only). Kill → `cancelled`; error, panic or budget abort (`outcome = failed`) → `failed`; success → `approved` / `completed`. A gate rejection is not terminal: no cleanup. The API is read-only for `runs`, `stage_runs` and `task_runs`; `approvals` is the exception (API writer, #188). The kill endpoint audits `run_killed` fail-closed, sends `CancelWorkflow` and expires pending approvals; a `scheduled` transition is rejected with 409 before signalling (#184).

WaitGate: auto and agent_review gates run a single `GateCheck`; a non-human gate that is neither passed nor pending is rejected. A human gate creates an approval request, waits for the `approval_decision` signal, polls the approvals table every 30 s as a fallback (the approvals API writes the row only and does not signal), and expires the request on the deadline timer (`ApprovalExpire`, `approval_expired` audit).
