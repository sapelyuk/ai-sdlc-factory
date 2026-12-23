# 09 — Component Diagram: Sandbox Manager + Semantic Service (C4 Level 3)

**ai-sdlc-factory — Component Diagram: Sandbox Manager and Semantic Service (C4 Level 3)**

Source: `C4-3-sandbox-and-semantic-components.drawio` (`apps/sandbox-manager/internal/{sandbox,transport}` and `apps/semantic/{transport,service,repository,domain,seed}`; repository code, SYSTEM_DESIGN.md, ADR.md), verified against code (#217). Dashed border = stub / planned (not implemented yet); both services are implemented, so the service frames are solid and no stub components remain; dashed arrows = indirect / conditional path.

```mermaid
flowchart TB
    subgraph sbxsvc["Sandbox Manager (:8060)"]
        tm["HTTP + tenant middleware<br/>[Component: Go]<br/>POST /v1/sandboxes/exec; /healthz, /readyz"]
        mg["Sandbox manager<br/>[Component: Go]<br/>Create / Exec / Destroy; path validation (clean absolute)"]
        lim["Limits + hardening<br/>[Component: Go]<br/>user 1000:1000, read-only rootfs, 512 MB, 0.5 CPU, pids 100, cap drop ALL; RUNTIME=runsc in Compose (code default runc)"]
        buf["Output limiter<br/>[Component: Go]<br/>stdout/stderr cap + timeout"]
        aud["Audit emitter<br/>[Component: sdk-go audit]<br/>sandbox_create / sandbox_destroy; create-audit failure removes container"]
    end

    subgraph sem["Semantic Service (:8010)"]
        mh["HTTP handler + middleware<br/>[Component: Go net/http]<br/>POST/GET/PATCH /v1/nodes; POST/DELETE /v1/edges; subgraph via GET /v1/nodes (root, depth); tenant middleware"]
        ns["Node service<br/>[Component: Go]<br/>Create / List / Update; version field; plain JSON; JSON Schema validation on create (no JSON-LD)"]
        es["Edge service<br/>[Component: Go]<br/>Temporal edges (valid_from / valid_to, FK integrity); hard delete"]
        nr["Node repository<br/>[Component: Go, pgx]<br/>sem_nodes JSONB + GIN; recursive CTE subgraph; pgvector sem_embeddings table exists (not used by node repo)"]
        er["Edge repository<br/>[Component: Go, pgx]<br/>sem_edges (Create / Delete); recursive CTE subgraph lives in NodeRepository.List; p95 target not enforced"]
        sd["SLP seed loader<br/>[Component: Go (cmd/seed-slp)]<br/>Loads ontology packages/ontology/slp"]
    end

    x_tg["Tool Gateway<br/>[Container]<br/>caller (sandbox.exec)"]
    x_dsp["docker-socket-proxy<br/>[Container]<br/>whitelist-only Docker API (CONTAINERS, POST, EXEC, VERSION)"]
    x_sbx["Sandbox container<br/>[Container]<br/>gVisor runsc (Compose default) on sandbox-net"]
    x_pg[("PostgreSQL<br/>[Database]<br/>audit")]
    x_wk["Worker<br/>[Container]<br/>context builder (depth 1 → 2)"]
    x_pg2[("PostgreSQL<br/>[Database]<br/>RLS")]

    x_tg -->|"exec"| tm
    tm --> mg
    mg -->|"apply"| lim
    mg --> buf
    mg --> aud
    mg -->|"Docker API"| x_dsp
    x_dsp -.->|"create / exec"| x_sbx
    aud --> x_pg
    x_wk -->|"GET subgraph"| mh
    mh --> ns
    mh --> es
    ns --> nr
    es --> er
    sd -->|"seed"| ns
    nr --> x_pg2
    er --> x_pg2
```

Reading the diagram: Tool Gateway calls Sandbox Manager's tenant-scoped exec endpoint; the manager creates a hardened container, applies limits, runs the command with capped output and timeout, destroys the container, and writes sandbox audit events. Worker reads semantic context through the Semantic Service HTTP API; node and edge services use PostgreSQL repositories with RLS, recursive subgraph traversal, and the SLP seed loader. External containers are shown outside the service frames because the source frames enclosed them geometrically.
