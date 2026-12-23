# 02 — Container Diagram (C4 Level 2)

**ai-sdlc-factory — Container Diagram (C4 Level 2)**

Control plane / execution plane / data plane. Absorbed `C4-2-containers.drawio` into the canonical diagram (#217), verified against code. Dashed border = stub / planned; dashed edge = stub, infra persistence or planned.

```mermaid
flowchart TB
    user["Admin / Operator / Viewer<br/>[Person]<br/>Browser"]

    subgraph cp["Control plane"]
        ui["Web UI<br/>[TypeScript, React, nginx]<br/>Login, registry, runs board (approvals UI planned)"]
        api["Platform API<br/>[Go, chi, OpenAPI 3.1 :8000]<br/>JWT, RBAC, registry, runs, approvals; starts workflows"]
        sem["Semantic Service<br/>[Go :8010]<br/>Property graph (SLP, SLPr, AM), subgraph queries"]
        kb["Knowledge Service<br/>[Go, stub]<br/>Hybrid search (planned); default :8000, worker config :8020"]
        diag["Diagram Service<br/>[Go, stub]<br/>Diagram validation (planned)"]
        sidx["Semantic Indexer<br/>[Go, stub]<br/>Embeddings, drift detection (planned)"]
    end

    subgraph ep["Execution plane"]
        temporal["Temporal Server<br/>[temporalio 1.26 :7233]<br/>Durable workflows, timers, signals"]
        worker["Worker<br/>[Go, Temporal worker]<br/>RunWorkflow, ChainWorkflow, TaskRunWorkflow, ReAct, gates, handoff"]
        llmgw["LLM Gateway<br/>[Go :8040]<br/>Profiles, fallback, cooldown, cost accounting"]
        toolgw["Tool Gateway<br/>[Go, mcp-go :8030]<br/>MCP server: RBAC, OPA, credentials, audit"]
        sbxm["Sandbox Manager<br/>[Go :8060]<br/>Per-task isolated code execution"]
        sbx["Sandbox containers<br/>[gVisor runsc, sandbox-net]<br/>non-root, read-only rootfs"]
        opa["OPA<br/>[Policy engine]<br/>R0–R3 rego"]
        vault["Vault<br/>[Secrets]<br/>Credential brokering"]
        dsp["docker-socket-proxy<br/>[Proxy]<br/>Docker API default-deny"]
        egress["egress-proxy<br/>[Squid]<br/>Allowlisted outbound only"]
    end

    subgraph dp["Data plane"]
        pg[("PostgreSQL 18 + pgvector<br/>[Database]<br/>RLS by workspace; runs, registry, audit, cost, graph")]
        nats["NATS JetStream<br/>[Message bus]<br/>Run events"]
        redis[("Redis 7<br/>[Cache]<br/>Idempotency keys")]
        silo[("Silo (S3)<br/>[Object store]<br/>KB documents")]
        otel["OTel Collector → Jaeger<br/>[Observability]<br/>Langfuse / Prometheus / Grafana in local-full profile"]
    end

    llm["LLM Providers<br/>[External]<br/>Anthropic, OpenAI-compatible (OpenAI, Google, DeepSeek, Groq), Ollama"]
    mcp["MCP upstream servers<br/>[External]<br/>Git, CI, tracker, design (optional MCP_UPSTREAMS)"]
    hosts["Allowlisted hosts<br/>[External]<br/>git, package registries"]

    user -->|HTTPS| ui
    ui -->|"REST / JSON, JWT"| api
    api -->|"start workflow, signal transition"| temporal
    worker -->|"poll queue"| temporal
    worker -->|"POST /v1/llm/chat, X-Idempotency-Key"| llmgw
    worker -->|"MCP tools/call"| toolgw
    worker -->|"GET /v1/nodes?root&depth"| sem
    worker -.->|"search top-5"| kb
    worker -->|"run events"| nats
    llmgw -->|"chat (HTTPS)"| llm
    llmgw -->|"claim / complete"| redis
    toolgw -->|"claim / complete"| redis
    toolgw -->|"authorize"| opa
    toolgw -->|"broker secrets"| vault
    toolgw -->|"sandbox.exec"| sbxm
    toolgw -->|"proxy upstream tools"| mcp
    sbxm -->|"Docker API subset"| dsp
    sbxm -->|"exec"| sbx
    sbx -->|"HTTP(S) via proxy"| egress
    egress -->|"allowlist only"| hosts
    kb -.->|"documents"| silo
    api -->|"SQL"| pg
    worker -->|"SQL"| pg
    llmgw -->|"cost rows"| pg
    toolgw -->|"audit"| pg
    sem -->|"graph"| pg
    kb -.-> pg
    diag -.-> pg
    sidx -.-> pg
    sbxm -.->|"workspace lookup"| pg
    temporal -.->|"persistence"| pg
    api -->|"OTLP traces, /metrics"| otel
    worker -.->|"OTLP (planned)"| otel

    classDef planned stroke-dasharray: 5 5
    class kb,diag,sidx planned
```

Cross-cutting notes: only the API server exports OTLP traces today; other Go services are not instrumented yet. Stub services (`knowledge`, `diagram`, `semantic-indexer`) do not write to PostgreSQL yet. Audit events from API, worker, Tool Gateway and Sandbox Manager share one hash-chained log. Redis idempotency is implemented in LLM Gateway and Tool Gateway, but compose does not pass `REDIS_URL` to them yet, so they fall back to `redis://localhost:6379/0` inside the container.