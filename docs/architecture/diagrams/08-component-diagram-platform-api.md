# 08 — Component Diagram: Platform API (C4 Level 3)

**ai-sdlc-factory — Component Diagram: Platform API (C4 Level 3)**

Source: `C4-3-platform-api-components.drawio` (`apps/api/internal/{transport,iam,registry,runs,approvals,telemetry,identity}`; repository code, SYSTEM_DESIGN.md, ADR.md), verified against code (#217). Dashed border = stub / planned (not implemented yet; none in this diagram); dashed arrows = public route, read path, or telemetry.

```mermaid
flowchart TB
    subgraph api["Platform API (apps/api)"]
        mw["Middleware chain<br/>[Component: Go, chi]<br/>RequestID, OTel, metrics, recover, timeout 60 s, CORS"]
        auth["JWT + tenant + RBAC<br/>[Component: Go]<br/>JWTAuth, TenantContext, wrapRBAC (viewer → operator → admin → owner; legacy auth bypasses RBAC)"]
        login["Auth handler<br/>[Component: Go]<br/>POST /api/v1/auth/login"]
        jwt["JWT service<br/>[Component: Go]<br/>Issue / verify (workspace_id, role)"]
        usr["User repository<br/>[Component: Go, pgx]<br/>users table, password hash"]
        tel["Telemetry<br/>[Component: OTel, Prometheus]<br/>Traces, /metrics"]
        rh["Registry handlers<br/>[Component: Go]<br/>Create, list, get, update spec/status, clone, revert for roles / teams / processes (no delete)"]
        rnh["Run handler<br/>[Component: Go]<br/>Create (deterministic run ID; 409 duplicate), list, get, stages / tasks, transitions, kill"]
        ah["Approval handler<br/>[Component: Go]<br/>List / get (viewer); approve / reject (admin)"]
        rv["Spec validation<br/>[Component: Go + JSON Schema]<br/>JSON Schema checks (role/team/process specs); no MCP catalog cross-check"]
        rr["Registry repository<br/>[Component: Go, pgx]<br/>Immutable versions; four-eyes approval"]
        res["Registry resolver<br/>[Component: Go]<br/>Highest approved team + process (fallback: highest overall) → specs_snapshot + budget"]
        sm["Transition validator<br/>[Component: Go (statemachine)]<br/>Validate transitions vs sdlc_transitions.json; reject scheduled initiator"]
        tc["Temporal client<br/>[Component: Go, Temporal SDK]<br/>ExecuteWorkflow run-ID; SignalWorkflow; CancelWorkflow (kill)"]
        ar["Approval repository<br/>[Component: Go, pgx]<br/>decide(): FOR UPDATE, approver ≠ requester; audit fail-closed"]
    end

    b2["Web UI<br/>[Container]<br/>REST / JSON"]
    b3[("PostgreSQL<br/>[Database]<br/>RLS by workspace")]
    b4["Temporal Server<br/>[Container]"]
    b5["OTel Collector<br/>[Container]"]

    b2 --> mw
    mw --> auth
    auth -.->|"public route"| login
    login --> jwt
    jwt --> usr
    auth --> rh
    auth --> rnh
    auth --> ah
    rh --> rv
    rh --> rr
    rnh --> res
    rnh --> sm
    rnh --> tc
    res -.->|"reads versions"| rr
    ah --> ar
    tc -->|"start / signal / cancel"| b4
    rr --> b3
    ar --> b3
    usr -.-> b3
    tel -.->|"OTLP"| b5
```

Reading the diagram: requests pass through the chi middleware chain and JWT/tenant/RBAC layer, then fan out to registry, runs, and approvals handlers. Registry specs are validated with JSON Schema and stored as immutable approved versions with four-eyes approval; run creation resolves the highest approved team and process (falling back to the highest version overall), validates transitions against `sdlc_transitions.json`, and drives Temporal with start, signal, and cancel calls. Approval decisions lock the row, reject self-approval, and require a fail-closed audit record.
