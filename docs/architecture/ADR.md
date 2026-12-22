# Architecture Decision Records (ADR) — ai-sdlc-factory

**Version 1.14 · 08.12.2026**

Format: MADR. Statuses: `proposed` | `accepted` | `superseded` | `deprecated` | `requires_review`.

---

## ADR-001. Go as primary backend language

**Status:** accepted.

**Context.** Requires performance, low memory consumption, simple deployment, good concurrency support.

**Decision.** All `ai-sdlc-factory` backend — in Go: Platform API, Registry, Orchestrator wrapper, Agent Runtime, LLM Gateway, Tool Gateway, Sandbox Manager, Semantic Service, Knowledge Service, Diagram Service.

**Consequences.** Temporal Go SDK; for LLM providers without Go SDK — HTTP adapters or LiteLLM.

**References:** FR-TEAM, NFR-3, NFR-6.

---

## ADR-002. Temporal as durable execution engine

**Status:** accepted.

**Context.** Long SDLC processes (hours-days), pauses for human approval, retries on LLM API failure.

**Decision.** Temporal (Go SDK). **Run**, **StageRun**, **TaskRun** — workflows. **AgentStep** and tool calls — activities with idempotency keys.

**Consequences.** Pros: restarts, timers, signals, long waits. Cons: Temporal operational complexity, deterministic workflow code requirement.

**References:** NFR-2, NFR-7.

---

## ADR-003. Semantic layer as property graph in PostgreSQL

**Status:** accepted.

**Context.** Need a knowledge graph for SLP/SLPr/AM with versioning, temporality, ACID, and minimal infrastructure.

**Decision.** Property graph in PostgreSQL: `sem_nodes`, `sem_edges`, `sem_embeddings` (pgvector). GIN on props, btree on kind/project_id.

**Consequences.** Single DB simplifies operations; complex traversals — via recursive CTEs.

**References:** FR-SEM-1…FR-SEM-6, NFR-10.

---

## ADR-003b. Deferred: graph DB as read replica

**Status:** proposed (deferred to v2).

---

## ADR-004. Model capability profiles instead of names

**Status:** accepted.

**Decision.** Roles and agents request a profile: `code-strong`, `code-fast`, `reasoning-strong`, `reasoning-fast`, `long-context`, `vision-capable`, `cheap-bulk`, `local-private`.

**References:** FR-TEAM-3, NFR-9.

---

## ADR-005. MCP as tool protocol

**Status:** accepted.

**Decision.** All agent external capabilities — MCP servers. Role tool schemas — in `packages/contracts/mcp-schemas/`.

**References:** FR-TEAM, NFR-6.

---

## ADR-006. Diagrams as code with KB publication

**Status:** accepted.

**Decision.** Canonical sources — Structurizr DSL (C4, primary), Mermaid, PlantUML. Rendering — in Diagram Service. Publication — in Knowledge Service.

**References:** FR-ARCH-1…FR-ARCH-7.

---

## ADR-007. Project code is not indexed as documents

**Status:** accepted.

**Decision.** Agents read the repo with tools in the sandbox; for large repos — symbol indexing on tree-sitter.

**References:** FR-KB-3.

---

## ADR-008. LLM Gateway in Go

**Status:** accepted.

**Decision.** Own Go service with provider adapters, unified tool calling, fallback, token and cost accounting.

**References:** NFR-9, FR-OPS-2.

---

## ADR-009. Sandboxes on gVisor (v1) → Firecracker/Kata (v2)

**Status:** accepted.

**Decision.** Kernel isolation; no secrets inside; network allowlist via egress-proxy.

**References:** NFR-1, NFR-5.

---

## ADR-010. Separation of control, execution, and data planes

**Status:** accepted.

**Decision.** Strict contracts (API, events) between planes.

---

## ADR-011. Platform ontology (SLP) versioned as API

**Status:** accepted.

**Decision.** SLP — public contract; semver; instance migrations; old runs read their version.

**References:** FR-SEM-1, FR-SEM-6.

---

## ADR-012. ADR as a first-class artifact

**Status:** accepted.

**Decision.** ADR — Markdown (MADR), versioned in Git, indexed in KB, linked to SLPr/AM.

**References:** FR-ARCH-7, FR-KB-4.

---

## ADR-013. Autonomy levels R0–R3

**Status:** accepted.

**Decision.** R0 (read) — auto; R1 (local write) — auto; R2 (significant) — per profile; R3 (irreversible) — always human approval.

**References:** FR-OPS-1, NFR-5.

---

## ADR-014. Semantic slice in agent context

**Status:** accepted.

**Decision.** Agent Runtime requests a subgraph of depth 1–2 around task entities before the loop and includes it in context as JSON-LD.

**References:** FR-SEM-4, FR-SEM-5.

---

## ADR-015. Unified service name `ai-sdlc-factory`

**Status:** accepted.

**Decision.** Name `ai-sdlc-factory` used uniformly: platform name, `apiVersion`, ontology namespace, root directory, container prefix.

---

## ADR-016. AST code indexing and drift detection

**Status:** accepted.

**Decision.** Worker `semantic-indexer` parses code via tree-sitter on every commit. Worker `drift_detector` compares the actual dependency graph with the approved AM.

**References:** FR-ARCH-6, FR-SEM-2, NFR-10.

---

## ADR-017. Self-correction loop for architectural diagrams

**Status:** accepted.

**Decision.** Before saving a diagram, the Go validator performs 4 steps: DSL syntax, node existence in AM, contract conflicts, forbidden dependencies. Maximum 3 iterations.

**References:** FR-ARCH-2, FR-ARCH-3, FR-ARCH-4, ADR-006.

---

## ADR-018. Switching observability via deployment profiles

**Status:** accepted.

**Decision.** Langfuse remains part of the architecture under the `observability` profile. `local-dev` does not activate observability. OTel Collector routes: always to Jaeger, in `local-full` — additionally to Langfuse.

**References:** FR-OPS-2, NFR-4, NFR-7, NFR-8.

---

## ADR-019. Migration to PostgreSQL 18

**Status:** accepted.

**Context.** PostgreSQL 17 lacks `uuidv7()` function (not part of the core). M0 migrations use `uuidv7()` as a native function, which contradicts actual PG17 behavior (tests failed with `ERROR: function uuidv7() does not exist`).

**Decision.** Upgrade target PostgreSQL version to 18. In PG 18, `uuidv7()` is a native core function, aligning with property graph architecture and ADR-003.

**Consequences.**
- ✅ Native `uuidv7()` without extensions.
- ✅ +33% B-tree index performance on UUIDv7 (timestamp-based ordering).
- ✅ Compatibility with `pgvector/pgvector:pg18`.
- ⚠️ Requires updating images in Compose, Dockerfiles, CI.
- ⚠️ ADR-003, ADR-003b unchanged (property graph remains).

**References:** SYSTEM_DESIGN.md §12, ONTOLOGY_SPEC.md §6.1.

---

## ADR-020. Replacing MinIO with Silo

**Status:** accepted.

**Context.** Official MinIO Docker images (`minio/minio`, `quay.io/minio/minio`) removed from public registries. The project lost its S3-compatible storage. A replacement compatible with existing S3 API, `MINIO_*` variables, and data is required.

**Decision.** Use **Silo** (`docker.io/pgsty/silo`) — a community fork of MinIO, maintained by Pigsty.

- S3 API, SigV4, SDK, presigned URL — unchanged.
- `MINIO_*` env vars, `/minio/*` routes, `x-minio-*` headers, `minio_*` metrics — unchanged.
- Data format (`.minio.sys`, erasure coding, object layouts) — compatible.
- Client `mcli` (instead of `mc`).
- Healthcheck: `silo healthcheck ready`.

**Consequences.**
- Applications (`api`, `worker`, `knowledge`) require no code changes.
- Compose files updated: `minio` → `silo`, `minio-init` → `silo-init`.
- Documentation updated.
- Volume `minio-data` preserved (data compatible, no migration required).
- If Silo becomes unavailable in the future — can revert to MinIO (if image available) or switch to another S3-compatible service (e.g., RustFS) with minimal changes.

**References:** Issue #3, ADR-018.

---

## ADR-021. LLM Gateway: routing, fallback per (provider, model), cost attribution

**Status:** accepted.

**Context.**

LLM Gateway must route requests by capability profiles (`code-strong`, `reasoning-strong`, etc.), provide fallback on failures, and account for cost for NFR-9. Naive design leads to three problems:

1. **Floating alias** (`claude-sonnet-4-latest`) can be repinned by the provider, silently changing the profile contract. An agent expecting one behavior will get another without warning.
2. **`404` on one model** does not mean the whole provider is unavailable. Parking the whole provider on `404` — turning a deterministic error (config defect) into a flapping signal.
3. **Retries and mid-stream failover** within a single logical call must not triple `cost_usd` — otherwise NFR-9 overstates spend by the amount of retries.

**Decision.**

1. **Profiles pin the version.** `model_profiles` stores `model_id` with a specific version (`claude-sonnet-4-20250101`), not an alias (`-latest`). Model change is an R2 action (PR to `model_profiles`). The actual table is `llm_model_profiles` (global) to avoid conflict with the workspace-scoped `model_profiles` from migration 0001.
2. **Fallback per `(provider, model)`.** Health tracking is per `(provider, model_id)` pair. Error classification:
   - `404` (model not found) → config defect, no cooldown, alert.
   - `401` / `403` → auth defect, no cooldown, alert.
   - `400` → bad request, no cooldown, log.
   - `429` / `5xx` / `timeout` → availability, cooldown with exponential backoff (60s → 4h max, jitter). After cooldown — a probe request.
3. **Cost at two levels.**
   - `llm_logical_calls` — one row per logical request (attributed by `run_id`/`task_id`).
   - `llm_attempts` — N rows per HTTP attempt (actual spend).
   - `llm_logical_calls` stores `final_cost_usd` (successful attempt = what produced the result) and `total_cost_usd` (sum of all attempts = actual spend).

**Consequences.**

- NFR-9 (cost) is correctly accounted: attribution by logical ID is not doubled by retries.
- Model change via alias cannot silently change profile behavior.
- `404` does not trigger cascading cooldown of the whole provider.
- DB schema is more complex: two tables instead of one (`llm_calls` → `llm_logical_calls` + `llm_attempts`). Historical migration `0007_init_audit_and_cost` is not rewritten; separation is introduced by a new migration.
- Streaming — in v2; on mid-stream failover we will capture partial usage by `usage.completion_tokens` from the provider, not by the client counter.

**References:** FR-OPS-2, NFR-9, ADR-004, ADR-008, ADR-013, `SYSTEM_DESIGN.md` §8.5, §11.4, Issue #73.

---

## ADR-022. Selection of `mark3labs/mcp-go` for Tool Gateway (MCP proxy)

**Status:** accepted.

**Context.**
Tool Gateway must provide agents with a single MCP endpoint, federate multiple upstream MCP servers, apply OPA policies (R0–R3), audit calls, and perform credential brokering via Vault. A "from scratch" Go implementation would take months and require constant maintenance of the evolving MCP spec. Alternatives considered:

- **AgentGateway** (Rust, Apache 2.0) — powerful data plane, but overkill: LLM-routing and CEL-RBAC are not needed for the MCP layer; introduces Rust into a Go monorepo.
- **IBM ContextForge** (Python, Apache 2.0) — full enterprise functionality (OAuth, RBAC, admin UI), but ~150K lines of code; porting to Go is not worthwhile, running a separate Python service complicates operations.
- **Official `modelcontextprotocol/go-sdk`** — Tier 1, but API still evolves; lacks a ready `ProxyTool` mechanism for proxying upstream servers.
- **`github.com/mark3labs/mcp-go`** — community SDK, MIT, ~9.2k stars, active development; supports stdio, SSE, Streamable HTTP; **contains `ProxyTool`** and is used in the reference `mcpproxy-go` for proxying MCP servers. At the time of decision, stable version was `v1.1.1`.

**Decision.**
Use **`github.com/mark3labs/mcp-go`** as the library for MCP server and MCP client in `apps/tool-gateway`. Own Go layer adds:

- loading tools from `packages/contracts/mcp-schemas/*.json`;
- OPA check before every call (R0–R3 levels per ADR-013);
- audit with hash chain;
- credential brokering via Vault/OpenBao (agent does not see tokens);
- proxying calls to upstream MCP servers via `ProxyTool`.

Library version is pinned in `go.mod` (at time of writing — `v1.1.1` or later stable).

**Consequences.**
- **Pros:** Go-native stack, MIT license (compatible with AGPLv3), ready transports (stdio/SSE/Streamable HTTP), `ProxyTool` for federation, active community, easy integration with OPA and Vault.
- **Cons:** dependency on a community project; if migration to official `modelcontextprotocol/go-sdk` is needed, an adapter is required (protocol boundary is small, estimated ~1 day).
- **Limitations:** Tool Gateway does not implement its own LLM-routing (LLM Gateway does that per ADR-021); AgentGateway and ContextForge are not used.

**References:** ADR-005 (MCP as tool protocol), ADR-008 (LLM Gateway in Go), ADR-013 (R0–R3 levels), ADR-021 (LLM Gateway routing/fallback/cost), NFR-5 (security), NFR-6 (extensibility), FR-TEAM.

---

## ADR-023. Sandbox isolation boundary: docker-socket-proxy, egress allowlist, and gVisor

**Status:** accepted.

**Context.**
Implementing the Sandbox Manager (Issue #13) requires a secure boundary between the service and the host's container runtime. If the Sandbox Manager mounts `/var/run/docker.sock` directly, a compromise of the service (e.g., via a malicious payload in `sandbox.exec`) grants the attacker full control over the host's Docker daemon, violating NFR-1 (isolation) and NFR-5 (security).

Additionally, the sandbox containers must be able to fetch dependencies (Go, npm, pip, git) while remaining protected from exfiltration. Using `network_mode: none` breaks normal build workflows, while leaving them on an unrestricted network creates a prompt-injection exfiltration risk.

**Decision.**

1. **Docker Socket Boundary:**
   - The Sandbox Manager **MUST NOT** mount `/var/run/docker.sock`.
   - The Sandbox Manager interacts with the Docker daemon exclusively via `docker-socket-proxy` (e.g., `tecnativa/docker-socket-proxy`).
   - The proxy operates with a **default-deny** policy. Only specific endpoints are allowed:
     - `CONTAINERS=1` (create, start, stop, exec, remove)
     - `POST=1` (required for container creation)
     - `EXEC=1`
     - `VERSION=1` (required by Docker API version negotiation)
     - All other endpoints (`IMAGES`, `VOLUMES`, `NETWORKS`, `BUILD`, `SYSTEM`, `SWARM`, `AUTH`) are **denied** (`0`).

2. **Network Boundary (Egress):**
   - Sandbox containers are attached to a dedicated bridge network, not `none`.
   - Containers are injected with `HTTP_PROXY` and `HTTPS_PROXY` environment variables pointing to an `egress-proxy` (Squid or Envoy).
   - The egress proxy enforces an allowlist of destinations (e.g., `proxy.golang.org`, `registry.npmjs.org`, `pypi.org`, `github.com`).
   - All requests through the egress proxy are logged for audit.
   - *Note:* In `local-dev`, if the egress proxy is not deployed, `network_mode: none` is permitted for strict isolation, but this must be explicitly documented as a dev-only limitation.

3. **Runtime Isolation:**
   - In production (and CI), sandbox containers **MUST** use the `runsc` (gVisor) runtime to prevent kernel escapes.
   - In `local-dev` (especially on Windows/macOS where `runsc` is unavailable), the system MAY fall back to `runc`, but **MUST** log a loud warning: `WARN: gVisor (runsc) not available. Falling back to runc. Do not use with untrusted code.`

4. **Container Constraints:**
   - Non-root user (`1000:1000`).
   - `ReadonlyRootfs: true` (with tmpfs for `/tmp` and `/workspace`).
   - Resource limits: CPU, Memory, Pids (to prevent fork bombs).
   - No secrets inside the container; credential brokering is handled by Tool Gateway upstream.

**Implementation defaults (v1, subject to future revision):**
- Disk limit per sandbox: 2 GB (`SANDBOX_DISK_LIMIT_BYTES` env override).
- `sandbox.exec` requires `task_run_id` (uuid). Workspace path is resolved server-side from `task_runs.workspace_path` and validated against `X-Workspace-ID`. The agent never passes a host path.

**Consequences.**
- **Pros:** Defense in depth. A compromise of Sandbox Manager does not lead to host root access. Egress is auditable and restricted. gVisor provides a strong barrier against kernel exploits.
- **Cons:** Additional infrastructure (`docker-socket-proxy`, `egress-proxy`). Slightly more complex `docker-compose.yml`. Local development on Windows/macOS runs with weaker isolation (`runc`).
- **Rejected alternatives:**
  - *Direct `/var/run/docker.sock` mount:* Too risky (root compromise).
  - *`network_mode: none`:* Breaks package installation and git clone.
  - *Podman rootless:* Incompatible with the existing `docker compose` stack.
  - *Runner on host (systemd):* Over-engineering for v1; breaks Docker Compose portability.

**References:** Issue #13, NFR-1, NFR-5, ADR-009 (Sandbox gVisor), ADR-010 (Plane isolation).

---

## ADR-024. Data-only migrations require a reversible schema change

**Status:** accepted.

**Context.**
Migration 0015 (seed providers) is the first data-only migration in the repository: it inserts rows into `llm_model_profiles` without changing schema. The existing test policy (`TestDownSQLDropTableIfExists`) requires every `.down.sql` to contain a reversible schema change (`DROP TABLE IF EXISTS` or `DROP INDEX IF EXISTS`). A pure `DELETE FROM` cannot satisfy this policy without weakening the test, and weakening tests is R3 (`AGENTS.md` rule 4).

**Decision.**
Every data-only migration MUST contain a reversible schema change that is used by production code. For migration 0015, this is a partial index used by `catalog.Load`:

```sql
CREATE INDEX IF NOT EXISTS idx_llm_model_profiles_enabled
  ON llm_model_profiles (profile_name, priority)
  WHERE enabled = true;
```

This index is:
- directly useful for the actual query (`WHERE enabled = true ORDER BY profile_name, priority`);
- reversible (`DROP INDEX IF EXISTS` in `.down.sql`);
- a genuine schema change that satisfies `TestDownSQLDropTableIfExists` without weakening it.

If a future data-only migration cannot justify a useful schema change, its design is questioned before implementation. Either:
- the migration is folded into a feature migration (with a real schema change), or
- the test policy is amended via a new ADR.

**Consequences.**
- No weakening of the test policy.
- Data-only seeds are reversible and have a performance rationale.
- Future data migrations must follow this pattern.

**References:** ADR-002, `AGENTS.md` rule 4 (no weakening tests), Issue #113, Issue #110.

---

## ADR-025. Model pinning exceptions for providers without version pinning

**Status:** accepted.

**Context.**
ADR-021 requires `model_id` in `llm_model_profiles` to be a pinned version (e.g., `claude-sonnet-4-20250101`), not a floating alias (`-latest`). This protects the capability contract from silent changes by the provider.

However, DeepSeek and Groq do not expose pinned model versions — only stable aliases (`deepseek-chat`, `deepseek-reasoner`, `llama-3.3-70b-versatile`, `llama-3.1-8b-instant`). These aliases are documented by the providers as stable identifiers, but they can change underlying model weights without notice.

**Decision.**
Pinning is required where the provider supports it. For providers that do not expose pinned versions, the stable alias is used as the `model_id`, and the following applies:
- The alias is treated as an opaque stable identifier.
- The risk of capability drift is documented in `Known Limitations` of the PR that adds the provider.
- Regression evals (per role) MUST run when a provider's alias changes behavior — a follow-up for M2 once evals land.
- If a provider later exposes pinned versions, the `model_id` is updated to the pinned form via a new migration.

Currently affected providers: DeepSeek, Groq. Any future provider that does not support pinning falls under this ADR.

**Consequences.**
- DeepSeek and Groq can be used without violating ADR-021.
- The risk of capability drift is accepted and documented.
- Evals become a mandatory control once they exist (M2).

**References:** ADR-004, ADR-021, Issue #113.

---

## ADR-026. Redis for idempotency caches in LLM and Tool Gateways

**Status:** accepted.

**Context.**
Agent Runtime (#104) forwards `idempotency_key` to LLM Gateway (`X-Idempotency-Key`) and Tool Gateway (MCP `_meta.idempotency_key`). Issue #106 requires persistent caching keyed by these values so retries do not double-bill (LLM) or duplicate side effects (Tool). The cache must:
- Provide **atomic claim** for concurrent requests with the same key.
- Support **per-entry TTL** without a background cleanup job.
- Have **sub-millisecond latency** on hit (cache hit should not dominate call latency).
- Be **shared** across multiple gateway instances.

**Decision.**
Use **Redis 7** (`docker.io/library/redis:7-alpine`, pinned by digest) as the backing store for both idempotency caches.
- **Single Redis instance** per environment. Key namespacing (not multiple logical databases):
  - LLM: `idem:llm:<workspace_id>:<idempotency_key>`
  - Tool: `idem:tool:<workspace_id>:<idempotency_key>`
- **Claim** uses `SET key <pending-value> NX EX <short-ttl>`. Atomic by design; concurrent request with the same key receives `409 Conflict` while the first is in flight.
- **Short pending TTL (60s)** for the in-flight marker, **long completed TTL** for the cached response (LLM 24h, Tool 1h). If the provider call crashes, the pending marker expires after 60s and a retry can claim fresh.
- **Fail-open:** if Redis is unreachable, the gateway proceeds **without** cache. The upstream call happens; the response is returned; the cache write is skipped; a WARN is logged and a metric incremented. Availability over consistency for idempotency cache.
- **Persistence:** `appendonly yes` + `appendfsync everysec`. If Redis restarts, up to 1s of recent writes can be lost; retries within that window may double-call. Accepted risk for cache semantics (see Consequences).

**Alternatives considered.**
- **PostgreSQL table** (rejected):
  - Needs `expires_at` column + query filter + background cleanup job.
  - Claim requires `INSERT ... ON CONFLICT DO NOTHING` + SELECT fallback, two statements in a transaction, less atomic for concurrent case.
  - Latency: ~1–5ms per hit vs Redis ~0.1–0.5ms.
  - Pros retained: same DB as `llm_logical_calls`, RLS reuse. Cons outweighed by TTL + atomicity.
- **In-memory LRU per gateway instance** (rejected):
  - Not shared across instances — retry may hit a different instance, cache miss, double-call.
  - Lost on restart — violates "persistent cache" requirement.
- **NATS JetStream KV** (rejected):
  - Stack already has NATS (see README.md), but KV semantics in JetStream provide at-most-once per key by default; implementing true idempotency semantics requires a separate consumer pattern, more complex than Redis `SET NX`.
  - TTL handling in JetStream KV is less ergonomic than Redis `EX`.

**Consequences.**
- New infrastructure dependency (`redis` service in `deploy/compose/`, CI job, prod deployment). One more thing to monitor, secure (no external port exposure), and back up (though the cache is ephemeral — no restore from backup is meaningful).
- No RLS: workspace isolation is enforced by **key prefix**, not row-level policy. Tests MUST verify cross-workspace isolation (`RLSCrossWorkspaceIsolation` equivalent).
- Cache durability is best-effort: Redis restart / AOF loss / fail-open means occasionally an idempotency key will be re-processed. This is acceptable — idempotency cache reduces double calls, not eliminates them (full exactly-once needs transactional coordination between gateway and provider, out of scope).
- Concurrent claim latency: the second request gets 409 immediately, no wait-loop. If the caller retries, it hits the completed entry after the first finishes. Issue acceptance requires **sequential** retry correctness; concurrent wait-loop is a future enhancement.
- ADR-024 (data-only migrations) not applicable: no schema change on PostgreSQL side.

**References:** NFR-9, ADR-019 (PostgreSQL), ADR-021 (LLM attribution), Issue #106, `SYSTEM_DESIGN.md` §8.5.

---

## ADR-027. Run state authority and persistence

**Status:** accepted.

**Context.**
`runs.status` is the single source of truth for where a run is in the SDLC
state machine (`SDLC_STATE_MACHINE.md` §2, §3). Today no production code
writes `runs.status`: the board uses a fixture client, the API has no run
endpoints, and the gate path stops at the handoff. Issues #169, #163 and #164
add the write path, so the authority and persistence rules must be fixed
before any code is written. Without a single writer, an API request, a retried
activity and a workflow replay could each update the row and produce a status
that does not match the executed transition.

**Decision.**

1. **Single writer.** Only `RunWorkflow` updates `runs.status`. The API and
   every other service send a command or a Temporal signal; they never execute
   `UPDATE runs SET status = ...`. The workflow validates the transition
   against the machine-readable table
   (`packages/contracts/state-machine/sdlc_transitions.json`), evaluates the
   gate, and only then persists the new status.
2. **Optimistic locking.** The status update is guarded:
   `UPDATE runs SET status = $to, updated_at = now() WHERE id = $1 AND status = $from`.
   A zero-row result is a conflict: the workflow re-reads the row, re-evaluates
   the transition and does not retry the same write blindly. Re-reads are
   bounded: after 3 unresolved conflicts `RunWorkflow` fails with an error that
   routes to human escalation (issue #40). The escalation path itself is out of
   scope for Stage 3 of #169.
3. **Outcome is separate from status.** `runs.outcome` records how the run
   ended: `running`, `succeeded`, `failed` or `cancelled` (`TEXT` with a CHECK
   constraint, default `running`). The `runs.status` CHECK constraint is not
   changed: the 15 SDLC states remain the only values. The column is added by
   an additive migration in Stage 2 of #169. The workflow also writes
   `cancelled` when a run is killed via the kill endpoint (CancelWorkflow,
   ADR-028 §5).
   `RunWorkflow` writes the terminal outcome on every exit path: `succeeded`
   when the run body completes normally and `failed` when it returns an error
   (issue #190) or panics (issue #198). Every write goes through the same
   `UpdateRunOutcome` activity and the same guard, `WHERE id = $1 AND outcome =
   'running'`, so the first terminal outcome wins and a later writer affects
   zero rows — it must then log the rejection and not retry, because a
   terminal outcome is immutable.
   The write never touches `runs.status` and is awaited before `RunWorkflow`
   returns, while the execution is still open, so the kill endpoint's
   `outcome != 'running'` pre-check cannot observe a stale `running` for a run
   that has already ended. `RunWorkflow` does not close while the terminal
   outcome has not been applied: the `UpdateRunOutcome` retries are uncapped
   with a bounded backoff (initial 1s, doubling to a 1-minute cap), so a
   transient database error blocks completion — and the kill path, which shares
   the same writer — until the write lands. A guard rejection (`Applied ==
   false`, a terminal outcome is already stored) is accepted as first-writer-wins
   and is not an error; only a non-retryable validation error, which can never
   be applied, is logged. This supersedes the 3-attempt-then-swallow policy of
   PR #192 for the shared writer.
   Panic handling (issue #198): the body coroutine wraps its work in a deferred
   `recover` that records `failed` through the same `recordOutcome` writer
   before re-panicking unchanged, so Temporal's workflow-task failure semantics
   are preserved. The writer's disconnected context and awaited activity keep
   the write alive through the panic unwinding while the execution is still
   open in the history; the recover and the outcome activity call replay
   deterministically from history. If the kill already recorded `cancelled`,
   the store guard rejects the `failed` write, `recordOutcome` logs the
   rejection (`Applied == false`) and the re-panic proceeds unchanged.
4. **Transition history comes from the audit log.** Every accepted transition
   writes an `audit_log` row with action `run_status_changed` and details
   `{run_id, stage_run_id, from, to, actor, gate, reason}`, aligned with the
   `StageTransitionPayload` of `run_events.proto`. There is no separate
   `run_transitions` table. The audit log is append-only, hash-chained and
   workspace-scoped, so it already provides tamper-evident history.
    A gate rejection or a stage-deadline expiry does not change `runs.status`;
    it is recorded as a `stay_in_state` record where `from` is the current
    state and `to` is the requested (rejected) target state — the two differ,
    but the run status does not change because the transition is not applied.
    The record carries the same field set with the rejection or deadline
    `reason`. The idempotency key of every record is
    `<run_id>:<transition sequence>` (with a `:rejected`, `:cmd_rejected` or
    `:deadline` suffix for the non-transition records). The sequence is a
    one-based ordinal incremented before each record — accepted transitions and
    `stay_in_state` records alike — so two rejections of the same state never
    collide on the key.
5. **Who starts a run.** The run-start endpoint lands in #163. `apps/api`
   obtains a Temporal client and starts `RunWorkflow`; it does not create the
   run row itself. The workflow owns the run lifecycle from the first status
   write.
6. **Version snapshots (amended 2026-12-18, issue #185).** `runs.specs_snapshot`
   (JSONB) stores the pinned versions the run executes against, per
   `SDLC_STATE_MACHINE.md` §9. The pinned field set is exactly the set the
   registry resolver can currently resolve (the `specsSnapshot` type in
   `apps/api/internal/runs/handler/handler.go`): `team_version`, `process_version`,
   `role_versions[]`. These are the three keys `buildSnapshot` serializes.
   The fields previously listed here are deferred with explicit reasons:
   - `model_profiles[]` — no source in the schema or code: `model_profiles` is
     a workspace-scoped, unversioned table (migration 0001) with no team or
     role mapping.
   - `knowledge_snapshot_id` — no knowledge-base snapshot concept exists in
     the schema (migration 0003).
   - `slp_version`, `slpr_version`, `am_version` — semantic layers have
     per-node versions only; there is no layer-wide version contract to pin.

   The registry read model supplies none of the missing fields and is not
   extended by this amendment (the Option B/C alternatives are rejected).
   `runs.slp_version` exists as a column but is never written: the worker's
   `CreateRun` insert omits it (`apps/worker/internal/runs/store_postgres.go`).
   It is documented here as an unused column; no code or schema change is made.
   The snapshot is written once at run start and is immutable for the life of
   the run: the worker's `CreateRun` insert uses `ON CONFLICT (id) DO NOTHING`
   (`id` is the UUIDv5 derived from the workspace and idempotency key; the
   table has no `idempotency_key` column), so the first write is the only
   writer. A replay is not served as "the existing run": `POST /api/v1/runs`
   with a repeated `idempotency_key` returns `409 Conflict` (the run id is
   deterministic) and does not overwrite the pinned snapshot. Snapshot equality
   is canonical/semantic JSON equality, not byte-identical comparison:
   PostgreSQL JSONB normalizes key order and spacing (the worker store test
   compares with `require.JSONEq`).
7. **StageRun granularity.** `stage_runs` is 1:1 with the 15 SDLC statuses:
   one StageRun per state, not one per `Process.stages[]` entry. A
   `Process.stages` entry may map to one or several SDLC statuses; the mapping
   is deferred until the Registry exposes a process-to-SDLC mapping. That
   mapping is the explicit revisit condition for this decision. One SDLC state
   may therefore have several `stage_runs` rows for the same run across
   feedback cycles; `(run_id, status)` is not unique, ordering is by creation
   time.
8. **Row writers and terminal cleanup (issue #212).** `runs.status` and
   `runs.outcome`: `RunWorkflow`. `stage_runs.status`: `RunWorkflow` through the
   `CreateStageRun`/`UpdateStageRunStatus` activities. `task_runs` create and
   status: `TaskRunWorkflow` through the `CreateTaskRun`/`UpdateTaskRunStatus`
   activities; task rows exist only for `RunWorkflow`-driven children (the
   chain/SDLC launch sites are dormant and take the skip-create path), and an FK
   rejection on create stays retryable per the store mapper. Cancellation
   cleanup: `RunWorkflow` terminal paths through one `CleanupRun` store method
   and activity, awaited on a disconnected context with uncapped,
   bounded-backoff retries (the `recordOutcome` pattern). The API stays
   read-only for these tables; `approvals` is the exception (API writer via
   #188). Cleanup is guarded terminal-state
   transitions only, never deletion (cascades remain the only removal path):
   kill → open stage/task rows `cancelled`; error, panic or budget abort
   (`outcome = 'failed'`) → `failed`; feedback-deadline stop (`outcome =
   'succeeded'`) → the open monitoring row `approved`, any open task row
   `completed`. A gate rejection (`stay_in_state`) is not terminal: no cleanup.

**Consequences.**
- The API is stateless with respect to run status and cannot diverge from the
  workflow. A failed API call does not leave a half-written run.
- A concurrent status change is detected by the guarded `UPDATE` and resolved
  by re-reading the row. The workflow never overwrites a status it did not
  observe. Re-reads are bounded to keep a persistently conflicting run from
  spinning: an unresolved conflict fails the workflow and is escalated to a
  human (issue #40).
- `runs.outcome` can be set without touching the status CHECK, so the 15-state
  contract stays stable while terminal outcomes become queryable.
- Transition history has the same retention and tamper-evidence as the rest of
  the audit log; no new table and no new retention policy are introduced.
- `specs_snapshot` makes a run reproducible after role, team or process
  versions move on.
- The 1:1 StageRun granularity is an explicit v1 simplification. If
  `Process.stages` needs a different mapping, it is revisited with a new ADR
  rather than silently changing the row model.

**References:** `SDLC_STATE_MACHINE.md` §2, §3, §4, §9; `SYSTEM_DESIGN.md`
§7.1, §8.1; ADR-002 (Temporal), ADR-010 (plane separation), ADR-013 (R0-R3),
ADR-028 (kill switch, §5); issues #169, #163, #164, #40, #137.

---

## ADR-028. Runs/Transitions REST API

**Status:** accepted.

**Context.**

The platform has no REST endpoint for listing runs or recording state transitions. The SDLC kanban board (`apps/web`, issue #24) currently renders from an in-memory fixture (`apps/web/src/lib/tasks.ts`), and the API has no run read/transition endpoints. The `runs.status` column is written only by the Temporal workflow (`RunWorkflow`, ADR-027 point 1), so the board cannot display real data until #40 is resolved. The kill switch (`POST /api/v1/runs/{id}/kill`) is declared in OpenAPI but not wired (tracked in #137).

**Decision.**

1. **Option A — Temporal client in `apps/api`.** The Platform API obtains a Temporal client and starts `RunWorkflow` directly. No separate orchestrator service is introduced for v1. This keeps the run lifecycle (create, transition, kill) within the same process that serves the board.
2. **RBAC split.** Read endpoints (`GET /api/v1/runs`, `GET /api/v1/runs/{id}`, `GET /api/v1/runs/{id}/stages`, `GET /api/v1/stages/{id}/tasks`) require `viewer` or higher. Write endpoints (`POST /api/v1/runs`, `POST /api/v1/runs/{id}/transitions`) require `operator` or higher. The kill switch (`POST /api/v1/runs/{id}/kill`) requires `owner` or `admin` (R3, ADR-013) and is already declared in OpenAPI as contract-only.
3. **Create-run body.** `POST /api/v1/runs` accepts `name`, `goal`, `team_name`, `process_name`, and a **required** `idempotency_key`. Because the run UUID is derived from the key via `runs.RunID(workspace, idempotency_key)`, the key cannot be optional: a missing key is rejected with `422 ValidationError` rather than replaced by a server-generated UUID (which would break the derivation). The API resolves the team and process from the registry, builds the `specs_snapshot` (ADR-027 point 6), derives the run UUID, and passes it as `RunInput.RunID` to `RunWorkflow`. A resolution failure — an unknown `team_name` or `process_name` — is also rejected with `422 ValidationError`. This is the **defense-in-depth** guard: the workflow validates that the pinned `RunID` matches the store derivation (R0-fix, PR #181).
4. **Transition endpoint.** `POST /api/v1/runs/{id}/transitions` accepts `to` (target SDLC state), optional `reason`, and optional `actor` (audit identity `human:<uuid>` or `agent:<id>`; defaults to the authenticated principal and is recorded in the `run_status_changed` audit event). The API validates the transition against `sdlc_transitions.json` (same contract the workflow uses, ADR-027 point 2) and, if legal, signals the Temporal workflow. If illegal, returns 409 Conflict.
   **API channel policy (issue #184).** The channel rule keys off the
   transition `initiator` (not the state `worker`): the API rejects a transition
   whose initiator is `scheduled` (transition 3.14, monitoring → research) with
   409 Conflict **before** signalling — zero signals, same response path and
   audit semantics as an illegal pair. Only the `scheduled` initiator is
   rejected; all other initiators stay API-forwardable. The rule lives in the
   contract initiator data plus one API predicate (`IsAPIForwardable`); the
   worker is unchanged and keeps accepting a direct Temporal
   `transition_request` signal for scheduled states.
   Accepted consequence: after this change no production producer of
   monitoring → research exists (the API was the only one; the feedback
   deadline ends the run as `succeeded`), and the owner files a follow-up issue
   for the future producer. Known limitation (out of scope): a signal buffered
   for an earlier state can still leak into a later state for non-scheduled
   initiators.
5. **Kill switch — design.** Option A: the API sends `CancelWorkflow` to
   `RunWorkflow`. The workflow's cancellation handler
   (`workflow.NewDisconnectedContext`) writes `runs.outcome = 'cancelled'` via
   a new `UpdateRunOutcome` activity; the workflow remains the single writer of
   the run row (ADR-027 §1, §3).
   Response semantics: `202 Accepted` with `{status: "terminating", run_id}`;
   `409 Conflict` for "run already completed, cannot kill" (including a
   Temporal `NotFound` on a closed workflow, mirroring `CreateTransition`);
   `503 ServiceUnavailable` when Temporal is unavailable. A repeated kill during
   the terminating window returns `202` (the `Cancel` call is idempotent).
   Audit: `run_killed` is written **before** the `Cancel` call and is
   fail-closed — an audit failure returns `500` and no kill is sent. The actor
   is the authenticated principal (`human:<uuid>`), never taken from the
   request body; the idempotency key is `run_killed:<run_id>`.
   Expiry: only after `CancelWorkflow` succeeds, the API expires the run's
   pending approvals (`status = 'expired'`, conditional on `pending` so decided
   rows are untouched and a repeated kill in the terminating window is an
   idempotent no-op) and appends one `approval_expired` audit event per expired
   row (actor `system:api`, idempotency key `approval_expired:<approval_id>`,
   details `run_id`, `workflow_id`, `gate_name`, `requested_by`, `risk_level`,
   `previous_status: "pending"`, `trigger: "run_killed"`,
   `kill_idempotency_key: "run_killed:<run_id>"`, `killed_by: <human actor>`).
   A failed cancel (`503`) never expires approvals. The expiry audit is
   appended after the expiry transaction commits (approvals-repository
   precedent) and is not fail-closed: its failure is logged and does not undo
   the accepted kill.
   Deadline expiry (worker): when the workflow's human_approval deadline timer
   fires, `WaitGate` calls `ApprovalExpire`; the store write is a single
   `UPDATE approvals SET status = 'expired' WHERE id = $1 AND status = 'pending'
   RETURNING ...` that returns `expired` plus the row snapshot (the predicate
   is unchanged, so the transition is authoritative and race-free). The
   activity returns `{expired, snapshot}` to the workflow, and only when
   `expired = true` does the worker append one `approval_expired` audit event
   through the existing `AuditRecord` activity (`recordAudit` precedent):
   actor `system:worker`, idempotency key `approval_expired:<approval_id>`,
   `resource_id = approval_id`, details `approval_id`, `run_id` (`""` when
   NULL, as for ChainWorkflow-raised approvals), `workflow_id`, `gate_name`,
   `requested_by`, `risk_level` (copied verbatim from the row; `""` for
   RunWorkflow-raised approvals — never fabricated as `"R3"`),
   `previous_status: "pending"`, `trigger: "deadline"`; there are no
   `kill_idempotency_key` or `killed_by` fields. Audit failure semantics
   follow `recordAudit`: the append is logged and swallowed after retries and
   does not change the timeout outcome; the fixed idempotency key makes
   retries safe because the audit store dedupes on
   `(workspace_id, idempotency_key)`. Zero events are emitted when
   `expired = false` (the API kill or a decision won the race, or the row was
   already expired/decided), and when the expiry activity errors: a missing
   row surfaces as `ErrNotFound`, which reaches the warning branch and emits
   no event. The poll path that discovers an already-expired row
   (`workflow/gates.go`) does not call `Expire` and emits no event, and
   neither do `GateOutcome` timeouts without a fired deadline. Race
   semantics: the single conditional UPDATE decides which transition of
   `pending` wins — if the API kill or a decision got there first, the worker
   expiry is a no-op with `expired = false` and only the winning path's audit
   event exists.
   Stage and task rows: the kill closes the run's open `stage_runs` and
   `task_runs` rows as `cancelled` (ADR-027 point 8). The kill path expires
   pending approvals, but non-kill terminal paths (error, panic, budget abort)
   leave them pending; cancellation is cooperative (delivered only when the
   worker is up — the run cannot progress without it).
   Delivery plan: two PRs — the worker PR first (cancellation handler +
   `UpdateRunOutcome`), the API PR second (#137 is the umbrella issue).
   Temporal environment: reuse `TEMPORAL_HOST` and the default namespace (as
   in #163); no dedicated namespace.
6. **Who starts a run.** Point 5 of ADR-027 already states: `apps/api` starts
   `RunWorkflow`; it does not create the run row itself. The workflow owns the
   run lifecycle from the first status write.
7. **Read surface.** `GET /api/v1/runs/{id}` returns `RunDetail`: the base `Run` plus the pinned `specs_snapshot` (nullable, ADR-027 point 6) and `pending_gate` (nullable — the newest `approvals` row with status `pending`). `GET /api/v1/runs/{id}/stages` returns the run's `StageRun` rows, and `GET /api/v1/stages/{id}/tasks` returns a stage's `TaskRun` rows (ADR-027 point 7: `stage_runs` is 1:1 with the 15 SDLC states and may repeat a state across feedback cycles).
8. **Transition response.** A legal transition returns `202 Accepted` with `TransitionAccepted` = `{status: "accepted", run_id, to}`. The prior state is not echoed back: the client already holds it, and the workflow is the single writer of `runs.status` (ADR-027 point 1).

**Consequences.**

- The board can render real data once #40 is resolved; the fixture seam (`apps/web/src/lib/tasks.ts`) is swapped to the HTTP client without UI changes.
- The API is stateless with respect to run status: it delegates to the workflow. A failed API call does not leave a half-written run.
- The `RunInput.RunID` defense-in-depth guard prevents phantom writes from UUID derivation mismatches (PR #181).
- RBAC follows the existing hierarchical model: `viewer` (1) → `operator` (2) → `admin` (3) → `owner` (4).

**References:** ADR-002 (Temporal), ADR-027 (run state authority), ADR-013 (R0-R3), ADR-026 (idempotency), SDLC_STATE_MACHINE.md §2, §3, `SYSTEM_DESIGN.md` §7.1, §8.1; issues #24, #40, #137, #163; PR #181 (R0-fix).

---

## Document changes

| Version | Date | Changes |
|---|---|---|
| 1.22 | 21.12.2026 | ADR-027 §8: explicit row writers (`runs`/`stage_runs`/`task_runs`/cleanup), API read-only with the `approvals` exception, terminal cleanup matrix (kill → `cancelled`, failure exits → `failed`, succeeded stop → `approved`/`completed`, gate rejection not terminal), guarded first-writer-wins transitions, never deletion (issue #212). ADR-028 §5: kill closes open stage/task rows as `cancelled`, limitation dropped. |
| 1.21 | 18.12.2026 | ADR-028 §5: extended `approval_expired` coverage to the worker deadline path — `ApprovalExpire` returns `{expired, snapshot}` from the conditional UPDATE ... RETURNING, `WaitGate` emits the audit via `AuditRecord` only on a transitioned row (actor `system:worker`, key `approval_expired:<approval_id>`, trigger `deadline`, verbatim `run_id`/`risk_level` including `""`), documented race/no-event semantics and replay dedupe (issue #211). |
| 1.20 | 18.12.2026 | ADR-027 §6: amended the `specs_snapshot` field set to the resolvable set (`team_version`, `process_version`, `role_versions[]`), deferred `model_profiles[]`, `knowledge_snapshot_id` and `slp_version`/`slpr_version`/`am_version` with reasons, documented `runs.slp_version` as an unused column, corrected replay semantics to `409 Conflict` and snapshot equality to canonical/semantic JSON equality (issue #185). |
| 1.19 | 18.12.2026 | ADR-028 §4: API channel policy — the API rejects transitions whose initiator is `scheduled` with 409 before signalling (contract initiator data + one API predicate, worker unchanged); documents the accepted consequence (no production producer of monitoring → research) and the buffered-signal limitation for non-scheduled initiators (issue #184). |
| 1.18 | 16.12.2026 | ADR-028 §5: kill switch expires pending approvals of the killed run after a successful `CancelWorkflow` (pending-only, idempotent, `approval_expired` audit) and documents non-kill terminal paths as the remaining limitation (issue #188). |
| 1.17 | 16.12.2026 | ADR-027 §3: panic handling — a deferred `recover` in the `RunWorkflow` body coroutine records `failed` through the same guarded `recordOutcome` writer on a disconnected context before re-panicking unchanged; replay is deterministic; if the kill already recorded `cancelled`, the store guard rejects the `failed` write and the re-panic proceeds (issue #198). |
| 1.16 | 13.12.2026 | ADR-027 §3: the terminal-outcome write is awaited with uncapped, bounded-backoff retries — `RunWorkflow` (and the kill path) does not close while the outcome is unapplied; a guard rejection is first-writer-wins and not an error. Supersedes PR #192's 3-attempt swallow for the shared writer (issue #190). |
| 1.15 | 12.12.2026 | ADR-027 §3: `RunWorkflow` writes the terminal outcome on every exit path — `succeeded` on normal completion, `failed` on failure completion (issue #190), through the same `UpdateRunOutcome` activity and `WHERE outcome = 'running'` guard, awaited before the workflow returns; synced SDLC_STATE_MACHINE.md §10. |
| 1.14 | 08.12.2026 | ADR-028 §5: kill switch design (Option A — `CancelWorkflow` + `UpdateRunOutcome`, 202/409/503, audit-before-cancel, known limitations, two-PR plan, `TEMPORAL_HOST`/default namespace); ADR-027 §3: the workflow also writes `cancelled` on kill. |
| 1.13 | 06.12.2026 | ADR-028 revision 2: required `idempotency_key` (missing → 422), registry resolution failure → 422, read surface (`RunDetail`, `StageRun`, `TaskRun`, stage/task endpoints), transition `actor`, and `TransitionAccepted` response. |
| 1.12 | 06.12.2026 | Added ADR-028 (runs/transitions REST API). |
| 1.11 | 03.12.2026 | Bounded conflict retries (§2), stay_in_state semantics for rejection/deadline (§4), replay immutability for specs_snapshot (§6). |
| 1.10 | 26.11.2026 | Added ADR-027 (run state authority and persistence). |
| 1.9 | 16.11.2026 | Added ADR-026 (Redis for idempotency caches). |
| 1.8 | 30.10.2026 | Added ADR-024 (data-only migrations) and ADR-025 (pinning exceptions). |
| 1.7 | 27.10.2026 | Added ADR-023 (Sandbox isolation boundary) (#101) |
| 1.6 | 22.10.2026 | Added ADR-022 (selection of `mark3labs/mcp-go` for Tool Gateway) (#83) |
| 1.5 | 22.10.2026 | Added ADR-021 (LLM Gateway: routing, fallback, cost attribution) (#73) |
| 1.4 | 19.10.2026 | Added ADR-020 (MinIO → Silo) |
| 1.3 | 17.10.2026 | Added ADR-019 |
| 1.2 | 16.10.2026 | Added ADR-018 |
| 1.1 | 16.10.2026 | Added ADR-016, ADR-017 |
| 1.0 | 16.10.2026 | Initial ADR registry ADR-001…ADR-015 |
