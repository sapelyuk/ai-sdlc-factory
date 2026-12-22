# 04 — Component Diagram: Worker (C4 Level 3)

**ai-sdlc-factory — Component Diagram: Worker (orchestration + agent runtime) (C4 Level 3)**

Source: `C4-3-worker-components.drawio`, verified against code (#217). Dashed border = stub / planned.

```mermaid
flowchart TB
    subgraph wf["Temporal workflows (internal/workflow)"]
        sdlc["SDLCWorkflow<br/>[Go, Temporal]<br/>Entry for agent chains; starts ChainWorkflow (or TaskRunWorkflow when Gate=nil)"]
        chain["ChainWorkflow<br/>[Go, Temporal]<br/>Handoff routing, gates, run budget, return-to-sender (S06)"]
        run["RunWorkflow<br/>[Go, Temporal]<br/>Single writer of runs.status; SDLC state loop (S02)"]
        task["TaskRunWorkflow<br/>[Go, Temporal]<br/>Sanitize phase + AgentStep loop (S03)"]
        wg["WaitGate<br/>[Go, Temporal]<br/>Gate check, approval create; signal / poll / deadline (used by Run + Chain)"]
    end

    subgraph act["Activities (internal/activity)"]
        agentact["AgentStep activity<br/>[Go]<br/>One agent step; budget + loop state returned in StepResult"]
        auditact["AuditRecord + BudgetDailyCheck<br/>[Go]<br/>Hash-chained audit events; daily budget check"]
        runact["Run activities<br/>[Go]<br/>CreateRun, UpdateRunStatus/Outcome, CreateStageRun, UpdateStageRunStatus, CreateTaskRun, UpdateTaskRunStatus, CleanupRun, GetRun, LoadSDLCContract"]
        gateact["Gate / Approval activities<br/>[Go]<br/>GateCheck, ApprovalCreate / Poll / Expire / Decide"]
        evt["Run event publisher<br/>[Go, NATS]<br/>PublishRunEvent (internal/runevents)"]
    end

    subgraph dom["Orchestration domain"]
        sm["State machine contract<br/>[Go (statemachine)]<br/>Parse sdlc_transitions.json; Next(), Order(); validates commands"]
        hr["Handoff router + team resolver<br/>[Go (handoff)]<br/>Next receiver, reviewers, edge gates"]
        rstore["Runs store<br/>[Go, pgx]<br/>Guarded UPDATE with optimistic lock; stage / task runs"]
        greg["Gate registry + evaluators<br/>[Go (gates)]<br/>11 gates: auto (facts), agent_review (P9), human_approval"]
        astore["Approvals store<br/>[Go, pgx]<br/>approvals table: create, poll, decide, expire"]
    end

    subgraph rt["Agent runtime (internal/agent)"]
        loop["ReAct executor<br/>[Go]<br/>One step: context → LLM → tools or handoff"]
        bg["BudgetGuard<br/>[Go]<br/>Steps then cost; 80% warning; snapshot between steps"]
        ld["Loop detector<br/>[Go]<br/>SHA-256(tool+args), window 3; non-retryable"]
        hb["Handoff builder + validator<br/>[Go, JSON Schema]<br/>Final answer → HandoffPackage; validate"]
        pr["Prompts + tool filter<br/>[Go]<br/>Sanitize / incoming prompts, allow-list, read-only filter"]
    end

    subgraph cl["Context + clients (internal/context, client)"]
        ctx["Context builder<br/>[Go]<br/>Subgraph depth 1→2 + knowledge top-5; size-limited"]
        llmc["LLM client<br/>[Go, HTTP]<br/>Chat with profile, run/task/agent attribution, idempotency header"]
        semc["Semantic client<br/>[Go, HTTP]<br/>GetSubgraph(root, depth)"]
        knc["Knowledge client<br/>[Go, HTTP]<br/>Search(query, k); degrades to 'unavailable'"]
        toolc["Tool client<br/>[Go, MCP over HTTP]<br/>tools/call with _meta.idempotency_key and task_run_id"]
    end

    llmgw["LLM Gateway [Container]<br/>:8040"]
    sem["Semantic Service [Container]<br/>:8010"]
    kb["Knowledge Service [Container]<br/>stub; :8000 default, worker :8020"]
    toolgw["Tool Gateway [Container]<br/>:8030"]
    temporal["Temporal Server [Container]<br/>:7233"]
    nats["NATS JetStream [Message bus]"]
    pg[("PostgreSQL [Database]<br/>runs, approvals, audit_log (RLS)")]

    sdlc -->|"child"| chain
    chain -->|"child"| task
    run -->|"child (agent states)"| task
    run --> wg
    chain --> wg
    chain -->|"audit"| auditact
    task -->|"AgentStep"| agentact
    run --> runact
    wg --> gateact
    runact -.->|"load contract"| sm
    chain -.->|"route"| hr
    gateact -->|"evaluate"| greg
    gateact --> astore
    runact --> rstore
    agentact --> loop
    loop --> ctx
    loop --> llmc
    loop --> toolc
    ctx --> semc
    ctx --> knc
    llmc -->|"HTTP"| llmgw
    semc -->|"HTTP"| sem
    knc -.->|"HTTP"| kb
    toolc -->|"MCP"| toolgw
    sdlc & chain & run & task & wg -->|"workflow execution, signals, timers"| temporal
    evt -->|"run events"| nats
    rstore & astore -->|"SQL"| pg
    auditact -->|"audit"| pg

    classDef planned stroke-dasharray: 5 5
    class kb planned
```

Reading the diagram: workflows call activities; activities use domain logic and stores; AgentStep runs the ReAct executor, which calls the LLM, Tool, Semantic and Knowledge services. BudgetGuard, loop detector and handoff validator are in-process guards (no LLM involved).
