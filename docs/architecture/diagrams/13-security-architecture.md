# 13 — Security Architecture

**ai-sdlc-factory — Security architecture: trust zones, controls and the R0–R3 authorization decision**

Source: `A04-security-architecture.drawio`, verified against `packages/policy/*.rego`, `apps/tool-gateway`, `apps/api` IAM and `deploy/compose` (#217). Principles: least privilege, deny wins, verification independent of the author, human approval for irreversible actions, evidence over trust. Dashed border = stub / planned.

```mermaid
flowchart TB
    subgraph tz["Trust zones and defence in depth"]
        subgraph z1["Zone 1 — Untrusted input"]
            z1a["Web / tickets / docs<br/>research results, issue text,<br/>repository contents"]
            z1b["LLM output<br/>text and tool calls are<br/>proposals, not commands"]
            z1c["Upstream agent handoff<br/>free text may carry<br/>injected instructions"]
            z1d["End users (UI)<br/>authenticated, RBAC"]
        end
        subgraph z2["Zone 2 — Agent runtime (no secrets, no network, no direct side effects)"]
            c1["1 Capability separation<br/>No single agent holds all of:<br/>private data · untrusted content ·<br/>outbound channel (lethal trifecta)"]
            c2["2 Two-phase sanitize<br/>write-capable receiver first runs a<br/>read-only extraction step;<br/>&lt;untrusted_data&gt; framing; any tool call → abort"]
            c3["3 Runtime guards<br/>role allow-list · loop detector ·<br/>BudgetGuard · max steps / cost<br/>(no LLM in the guard)"]
            c4["4 Contracts<br/>JSON Schema handoff;<br/>incomplete → return to sender;<br/>specs_snapshot pins team/process/role versions"]
        end
        subgraph z3["Zone 3 — Control plane gateways (the only way out)"]
            c5["5 LLM Gateway<br/>pinned model versions · profiles<br/>idempotency · per-call attribution<br/>cost + budgets · no key in agents"]
            c6["6 Tool Gateway<br/>MCP · identity · OPA decision for<br/>every call · deny wins · R3 needs<br/>second person · result sanitize"]
            c7["7 Credential brokering<br/>Vault KV secrets fetched by the gateway<br/>(short in-memory cache TTL);<br/>secrets redacted in logs"]
            c8["8 Four-eyes + gates<br/>approver ≠ author (registry,<br/>approvals, R3); reviewer ≠ author;<br/>human gates on irreversible steps"]
        end
        subgraph z4["Zone 4 — Isolated execution and evidence"]
            c9["9 Sandbox<br/>gVisor (runsc; runc in local-dev) · non-root · read-only rootfs<br/>limits · no secrets · server-side<br/>workspace path"]
            c10["10 Egress control<br/>internal network; outbound only<br/>via Squid allowlist + access log"]
            c11["11 Docker API firewall<br/>docker-socket-proxy default-deny:<br/>only CONTAINERS + POST + EXEC + VERSION;<br/>no docker.sock in Sandbox Manager"]
            c12["12 Audit hash chain<br/>append-only SHA-256 chain,<br/>secrets redacted before hashing;<br/>verify endpoint"]
        end
        ti["Tenant isolation: workspace_id + PostgreSQL RLS on every tenant table (global LLM catalog and llm_attempts excepted; llm_attempts carries no workspace_id/RLS and is scoped via llm_logical_calls) · JWT carries workspace and role (local users; OIDC/SSO planned, see 01) · registry versions immutable once approved"]
    end

    subgraph authz["Tool Gateway authorization decision (OPA: autonomy.rego, risk_levels.rego)"]
        f0["tools/call {role, tool, args}"]
        f1{"Role has the tool in the role × tool matrix<br/>AND in the role schema allow-list?"}
        f2{"Tool in static deny-list / role deny-list?<br/>(deny always wins)"}
        f3{"Risk level = higher of declared (MCP schema)<br/>and risk_levels.rego classification"}
        f4["R0 / R1 read, low-impact → allow"]
        f5{"R2 (writes: deploy.staging, deploy.rollback,<br/>merge.release, ...) autonomy ≥ R2?"}
        f6{"R3 (deploy.prod, destructive)<br/>approver set and ≠ author?"}
        f7["DENY (reason in result)<br/>audit: action tool_call, result denied"]
        f8["ALLOW → idempotency claim → Vault → execute → sanitize"]
        f9["Audit: tool_executed / tool_replayed<br/>in hash chain (replay re-checks policy)"]
    end

    f0 --> f1
    f1 -->|yes| f2
    f1 -->|no| f7
    f2 -->|no| f3
    f2 -->|yes| f7
    f3 -->|"R0/R1"| f4
    f3 -->|R2| f5
    f3 -->|R3| f6
    f4 --> f8
    f5 -->|yes| f8
    f6 -->|yes| f8
    f5 -.->|no| f7
    f6 -.->|no| f7
    f8 --> f9
```

Role matrix examples (`packages/policy/autonomy.rego`): `software-engineer` — git.clone/branch/commit/push/open_pr/diff/read, sandbox.exec, fs.read/write/delete, lsp.diagnostics, test.run, tracker.comment, kb.search, slpr.search, sem.query · `qa-engineer` — git.clone/read, sandbox.exec, test.run, test.report, bug.open, pr.block, pr.comment, kb.search, slpr.search, sem.query · `code-reviewer` — git.diff/read, pr.review/approve/request_changes, sem.query, kb.search, slpr.search (no write tools) · `devops-engineer` — ci.trigger/status, deploy.staging/prod/rollback, git.read, kb.search · `viewer` — read-only tools (git.diff/read, fs.read, lsp.diagnostics, kb.search, slpr.search, sem.query, ci.status) · static deny: `secrets.read`, `git.push_protected` for every role, `deploy.prod` for every role except devops-engineer; `admin` bypasses the role matrix (`role_allowed`). R3 requires an approver different from the author. Auth: JWT HS256 with `workspace_id` and `role` claims; `ALLOW_LEGACY_AUTH=true` enables the legacy `X-Workspace-ID` bypass only in local-dev (`apps/api/internal/config/config.go:65-67`).
