# 03 — Component Diagram: Orchestrator & Agent Runtime (C4 Level 3)

**ai-sdlc-factory — Component Diagram: Orchestrator & Agent Runtime (C4 Level 3)**

v1.2 | 16.10.2026 | SDLC Workflow + Agent Step

Migrated from `03-component-diagram-orchestrator.drawio` to Mermaid (#202); diagram content unchanged. Content accuracy is tracked separately in #201.

```mermaid
flowchart LR
    subgraph orc["Orchestrator (Temporal Go SDK)"]
        wf["sdlc_workflow<br/>Temporal Workflow<br/><br/>Idea → Research → Requirements → Design → Architecture → Planning → Development → QA → Build → Release → Deploy → Monitoring"]
        stage["StageRun<br/>Child Workflow<br/><br/>One SDLC stage, gates, exit criteria"]
        task["TaskRun<br/>Child Workflow<br/><br/>One agent's task, handoff packet, budget"]
        review["review_gate_workflow<br/>Child Workflow<br/><br/>Cross-review, max_rounds=3"]
        drift["drift_check_workflow<br/>Child Workflow<br/><br/>AM ↔ AST comparison, report and block"]
        turn["agent_turn_activity<br/>Temporal Activity<br/><br/>One agent step: plan → tool_call → observe"]
    end

    subgraph rt["Agent Runtime (Go)"]
        ctx["Context Builder<br/><br/>Context assembly: prompt + task + handoff + semantic snapshot + knowledge + summary"]
        llm["LLM Caller<br/><br/>Call LLM Gateway, process tool_calls, retry, fallback"]
        tools["Tool Executor<br/><br/>Call Tool Gateway, policy check, credential brokering"]
        budget["Budget Guard<br/><br/>Step limits, loop detector, escalation"]
        handoff["Handoff Builder<br/><br/>Forming handoff packet: goal, context_refs, criteria"]
        memory["Memory<br/><br/>Working (task), episodic (run), long-term (KB + SL)"]
    end

    ext_sem["Semantic Service"]
    ext_kb["Knowledge Service"]
    ext_gw["LLM Gateway"]
    ext_tg["Tool Gateway"]
    ext_sbx["Sandbox Manager"]
    ext_diag["Diagram Service"]

    wf --> stage
    stage --> task
    task --> turn
    turn -->|"Launch"| ctx
    ctx -->|"Prompt"| llm
    llm -->|"tool_call"| tools
    tools -->|"Check"| budget
    budget -->|"OK"| handoff
    handoff -->|"Persist"| memory

    ctx -.-> ext_sem
    ctx -.-> ext_kb
    llm -.-> ext_gw
    tools -.-> ext_tg
    tools -.-> ext_sbx
    turn -.-> ext_diag

    classDef blue fill:#dae8fc,stroke:#6c8ebf,color:#333333
    classDef yellow fill:#fff2cc,stroke:#d6b656,color:#333333
    classDef green fill:#d5e8d4,stroke:#82b366,color:#333333
    classDef red fill:#f8cecc,stroke:#b85450,color:#333333
    classDef purple fill:#e1d5e7,stroke:#9673a6,color:#333333

    class wf,stage,task,llm,memory blue
    class review,tools yellow
    class drift,budget red
    class turn,ctx,handoff green
    class ext_sem,ext_kb,ext_gw,ext_tg,ext_sbx,ext_diag purple

    style orc fill:#f5f5f5,stroke:#666666
    style rt fill:#f5f5f5,stroke:#666666
```