# 06 — Component Diagram: Tool Gateway (C4 Level 3)

**ai-sdlc-factory — Component Diagram: Tool Gateway (MCP server) (C4 Level 3)**

Source: `C4-3-tool-gateway-components.drawio` (`apps/tool-gateway/internal/{transport,mcp,catalog,policy,credentials,audit,identity}`; repository code, SYSTEM_DESIGN.md, ADR.md), verified against code (#217). Request flows left → right on top, then into the handler hub. Dashed border = stub / planned (not implemented yet; none in this diagram); dashed arrows = conditional path.

```mermaid
flowchart TB
    subgraph tg["Tool Gateway (apps/tool-gateway)"]
        router["HTTP router<br/>[Component: Go net/http]<br/>POST/GET/DELETE /mcp, /healthz, /readyz, /audit, /audit/verify, /admin/audit/verify"]
        idm["Identity middleware<br/>[Component: Go]<br/>workspace, agent, role, approver, author from request context"]
        pm["Policy middleware<br/>[Component: Go]<br/>Pre-authorizes tools/call (single and JSON-RPC batches)"]
        opac["OPA authorizer<br/>[Component: Go, HTTP]<br/>Decision (allow, risk_level, reason); fail closed"]
        srv["Tool handler pipeline<br/>[Component: mcp-go server]<br/>policy middleware pre-authorizes; handler: identity → idempotency → authorize → credentials → execute → sanitize → audit"]
        cred["Credential broker<br/>[Component: Go, Vault API]<br/>Scoped credentials per call; agent never sees tokens"]
        ex["Executor interface<br/>[Component: Go]<br/>Stub fallback (default without MCP_UPSTREAMS), upstream proxy, sandbox executor"]
        prox["Upstream proxy executor<br/>[Component: mcp-go ProxyTool]<br/>MCP_UPSTREAMS tool=url routing"]
        sbx["Sandbox executor<br/>[Component: Go, HTTP]<br/>sandbox.exec → Sandbox Manager"]
        stub["Stub executor<br/>[Component: Go]<br/>Fallback when MCP_UPSTREAMS is empty; audit result stub only when wired directly"]
        cat["Tool catalog<br/>[Component: Go + JSON Schema]<br/>Tools, risk levels, input schemas (packages/contracts/mcp-schemas)"]
        idem["Idempotency cache<br/>[Component: sdk-go, Redis]<br/>Claim 60 s / Complete 1 h / MarkFailed; fail-open"]
        red["Redactor<br/>[Component: Go]<br/>Strips secrets from errors and results"]
        alog["Audit logger<br/>[Component: Go, pgx]<br/>global audit_log + hash chain; actions tool_call / tool_executed / tool_replayed; results success / denied / error / stub"]
        ver["Chain verifier<br/>[Component: Go]<br/>Recompute SHA-256 chain per workspace (admin)"]
    end

    b2["Worker / agent runtime<br/>[Container]<br/>caller"]
    b3["OPA<br/>[Container]<br/>autonomy.rego, risk_levels.rego"]
    b4["Vault<br/>[Container]<br/>secrets"]
    b5["MCP upstream servers<br/>[External]<br/>Git, CI, tracker, design"]
    b6["Sandbox Manager<br/>[Container]<br/>:8060"]
    b7[("Redis<br/>[Cache]<br/>idempotency keys")]
    b8[("PostgreSQL<br/>[Database]<br/>audit chain (RLS)")]

    b2 -->|"POST /mcp"| router
    router --> idm
    idm --> pm
    pm -->|"authorize"| opac
    opac -->|"HTTP POST /v1/data/ai_sdlc_factory/autonomy/decision"| b3
    pm -->|"allowed"| srv
    srv -->|"broker"| cred
    cred --> b4
    srv -->|"execute"| ex
    ex --> prox
    ex --> sbx
    ex --> stub
    prox -->|"MCP"| b5
    sbx -->|"HTTP"| b6
    srv -->|"lookup"| cat
    srv -->|"claim"| idem
    srv -->|"sanitize"| red
    srv -->|"audit"| alog
    idem -->|"SET NX EX"| b7
    alog -->|"SQL"| b8
    ver -->|"SQL"| b8
```

Reading the diagram: HTTP middleware chain (router → identity → policy) pre-authorizes tools/call against OPA; the mcp-go handler then runs idempotency, credential brokering, executor selection, sanitization and audit. The executor routes `sandbox.exec` to Sandbox Manager, optional upstream tools through `MCP_UPSTREAMS`, and falls back to the stub executor when no upstreams are configured. Audit records are appended to the platform-wide hash-chained `audit_log`.
