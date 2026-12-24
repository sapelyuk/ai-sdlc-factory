# 10 — Layered Architecture Map

**ai-sdlc-factory — Layered architecture map: control, execution, security, data and observability planes**

Source: `A01-layered-architecture.drawio`, verified against repository code, `SYSTEM_DESIGN.md`, `ADR.md` and `SDLC_STATE_MACHINE.md` (#217). Containers are Go services unless noted. Dashed border = stub / planned.

```mermaid
flowchart TB
    user["Users<br/>Admin · Operator · Viewer<br/>(browser)"]
    ext["External systems<br/>LLM providers (Anthropic, OpenAI-compatible, Ollama)<br/>Git / CI · MCP upstream servers · allowlisted hosts"]

    subgraph cp["CONTROL PLANE — configuration, identity, knowledge"]
        ui["Web UI<br/>React + nginx<br/>login · registry · runs board (approvals UI planned)"]
        api["Platform API :8000<br/>chi · OpenAPI 3.1 · JWT · RBAC<br/>registry (roles/teams/processes, versions)<br/>runs · approvals · transitions"]
        sem["Semantic Service :8010<br/>property graph in PostgreSQL<br/>SLP / SLPr / AM · subgraphs"]
        kb["Knowledge Service<br/>:8000 default (worker config :8020)<br/>hybrid search (BM25 + vector, RRF)<br/>stub — planned"]
        diag["Diagram Service<br/>validate / render diagrams<br/>stub — planned"]
        sidx["Semantic Indexer<br/>embeddings, drift detection<br/>stub — planned"]
    end

    subgraph ep["EXECUTION PLANE — agents, models, tools"]
        worker["Worker (Temporal worker)<br/>RunWorkflow · SDLCWorkflow · ChainWorkflow · TaskRunWorkflow<br/>gates · handoff router · budgets<br/>agent runtime: ReAct, loop detector, BudgetGuard, sanitize"]
        llmgw["LLM Gateway :8040<br/>profiles → (provider, model)<br/>fallback · cooldown · idempotency<br/>logical call vs attempts · cost"]
        toolgw["Tool Gateway :8030<br/>MCP server (mcp-go)<br/>RBAC · OPA R0–R3 · Vault brokering<br/>idempotency · sanitize · audit"]
        sbxm["Sandbox Manager :8060<br/>per task-run container lifecycle<br/>limits · output cap · audit"]
        sbx["Sandbox containers<br/>gVisor (runsc; runc in local-dev), non-root, read-only rootfs<br/>no secrets · egress only via proxy"]
    end

    subgraph psp["POLICY & SECURITY PLANE — decisions, secrets, isolation, evidence"]
        opa["OPA<br/>autonomy.rego · risk_levels.rego<br/>R0–R3, deny wins"]
        vault["Vault<br/>credential brokering<br/>agents never see secrets"]
        audit["Audit hash chain<br/>SHA-256 per workspace<br/>append-only, tamper-evident"]
        dsp["docker-socket-proxy<br/>Docker API default-deny<br/>CONTAINERS, POST, EXEC, VERSION allowed"]
        egress["egress-proxy (Squid)<br/>allowlist, access log"]
    end

    subgraph dspg["DATA & STATE PLANE"]
        temporal["Temporal Server :7233<br/>durable workflow state, timers, signals"]
        pg[("PostgreSQL 18 + pgvector<br/>RLS by workspace_id · all business data")]
        redis[("Redis 7<br/>idempotency keys (best effort)")]
        nats["NATS JetStream<br/>run events"]
        silo[("Silo (S3)<br/>KB documents")]
    end

    subgraph obs["OBSERVABILITY"]
        otel["OTel Collector<br/>OTLP in"]
        jaeger["Jaeger<br/>traces (always on)"]
        langfuse["Langfuse<br/>LLM traces (profile)"]
        prometheus["Prometheus<br/>metrics (profile)"]
        grafana["Grafana<br/>dashboards (profile)"]
    end

    note["Not drawn (to keep it readable): services persist in PostgreSQL (stub services do not yet); only the API server exports OTLP traces today; gateways call external systems (LLM providers, MCP upstream, allowlisted hosts)."]

    user -->|HTTPS| ui
    ui -->|"REST / JSON"| api
    api -->|"Temporal: start workflow, signal transition"| temporal
    worker -->|chat| llmgw
    worker -->|MCP| toolgw
    worker -->|"subgraph query (GET /v1/nodes?root&depth)"| sem
    toolgw -->|sandbox.exec| sbxm
    sbxm -->|exec| sbx

    classDef planned stroke-dasharray: 5 5
    class kb,diag,sidx,langfuse,prometheus,grafana planned
```

Cross-cutting notes: only the API server exports OTLP traces today; other Go services are not instrumented yet. Stub services (`knowledge`, `diagram`, `semantic-indexer`) do not write to PostgreSQL yet. `llm_model_profiles` and `model_health` are the only global (non-workspace-scoped) tables.
