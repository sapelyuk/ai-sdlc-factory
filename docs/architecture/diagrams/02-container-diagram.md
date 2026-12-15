# 02 — Container Diagram (C4 Level 2)

**ai-sdlc-factory — Container Diagram (C4 Level 2)**

v1.2 | 16.10.2026 | Control Plane / Execution Plane / Data Plane

Migrated from `02-container-diagram.drawio` to Mermaid (#202); diagram content unchanged.

```mermaid
flowchart TB
    subgraph cp["Control Plane (Go)"]
        ui["Web UI<br/>TypeScript, React<br/><br/>Team builder, run console, semantic browser"]
        api["Platform API<br/>Go, chi/echo, OpenAPI 3.1<br/><br/>Single entry point, auth, validation"]
        reg["Registry<br/>Go, PostgreSQL<br/><br/>Catalog of roles, teams, processes, JSON-Schema"]
        pol["Policy & Approval<br/>OPA / Cedar<br/><br/>Policy-as-code, approval queues"]
        iam["Auth, RBAC, Secrets<br/>Go + Vault<br/><br/>Roles: owner / admin / operator / viewer"]
        sem["Semantic Service<br/>Go + PostgreSQL property graph<br/><br/>SLP + SLPr + AM, traversal, validation, export"]
    end

    subgraph ep["Execution Plane (Go)"]
        orc["Orchestrator<br/>Temporal (Go SDK)<br/><br/>Run → StageRun → TaskRun → AgentStep"]
        rt["Agent Runtime<br/>Go on top of Temporal activities<br/><br/>Agent loop, context, semantic snapshot"]
        gw["LLM Gateway<br/>Go; opt. LiteLLM backend<br/><br/>Profiles, fallback, accounting, tool calling"]
        tg["Tool Gateway (MCP)<br/>Go, MCP servers<br/><br/>Tool registry, permissions, audit"]
        sbx["Sandbox Manager<br/>Go + Docker/gVisor<br/><br/>Ephemeral environments, limits, isolation"]
        diag["Diagram Service<br/>Go + structurizr-cli, mermaid-cli, plantuml-server<br/><br/>DSL rendering, publishing, self-correction"]
        sidx["Semantic Indexer<br/>Go + tree-sitter<br/><br/>AST indexing, drift detection"]
    end

    subgraph dp["Data Plane"]
        pg[("PostgreSQL 18<br/>+ pgvector<br/><br/>Semantic graph, KB, artifacts,<br/>llm_logical_calls + llm_attempts")]
        nats["NATS JetStream<br/><br/>Event bus, KV, Object Store"]
        silo[("Silo (S3)<br/><br/>Artifacts, diagrams, logs, snapshots")]
        kb["Knowledge Service<br/>Go, PG + pgvector<br/><br/>Ingest, hybrid search, versions, ACL"]
        otel["OTel Collector<br/>+ Jaeger (always)<br/><br/>Run → Step traces, routing"]
        lf["Langfuse<br/>[observability profile]<br/><br/>LLM tracing, evals, quality dashboards"]
        prom["Prometheus + Grafana<br/>[observability profile]<br/><br/>Metrics, dashboards"]
    end

    ui --> api
    api --> orc
    orc --> rt
    rt --> gw
    rt --> sbx
    rt --> sem
    diag --> kb
    sidx --> sem
    sem --> pg
    kb --> pg
    rt -.-> nats
    rt -.-> otel
    otel -.-> lf

    classDef blue fill:#dae8fc,stroke:#6c8ebf,color:#333333
    classDef yellow fill:#fff2cc,stroke:#d6b656,color:#333333
    classDef green fill:#d5e8d4,stroke:#82b366,color:#333333
    classDef red fill:#f8cecc,stroke:#b85450,color:#333333
    classDef purple fill:#e1d5e7,stroke:#9673a6,color:#333333
    classDef obs fill:#fff2cc,stroke:#d6b656,color:#333333,stroke-dasharray: 5 5
    class ui,api,reg,orc,rt,gw blue
    class pol,iam,tg,otel yellow
    class sem,diag,sidx,kb green
    class sbx,pg,silo red
    class nats purple
    class lf,prom obs

    style cp fill:#f5f5f5,stroke:#666666
    style ep fill:#f5f5f5,stroke:#666666
    style dp fill:#f5f5f5,stroke:#666666
```