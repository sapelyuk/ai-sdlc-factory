# 11 — Data Model (PostgreSQL)

**ai-sdlc-factory — Data model (PostgreSQL): tables by domain and key relations**

Source: `A02-data-model.drawio`, verified against `migrations/postgres/0001–0020` (#217). Tenant tables carry `workspace_id` and row-level security (`app.current_workspace_id`) except `llm_attempts`, which carries no `workspace_id`/RLS and is tenant-scoped through `llm_logical_calls`; `llm_model_profiles` and `model_health` are the global (non-workspace-scoped) catalog. Columns shown are the main ones.

```mermaid
flowchart TB
    subgraph iam["Tenancy / IAM"]
        t_workspaces["workspaces<br/>id PK · name · owner_id<br/>created_at, updated_at"]
        t_users["users<br/>id PK · workspace_id (logical, no FK)<br/>email · password_hash<br/>role: owner|admin|operator|viewer<br/>created_at"]
        t_model_profiles["model_profiles (workspace-scoped)<br/>id PK · workspace_id FK<br/>name · provider · model_name<br/>capability · max_tokens · temperature"]
    end

    subgraph reg["Registry (versioned specs)"]
        t_roles["roles<br/>id PK · workspace_id FK<br/>name, version · spec JSONB (model, tools, limits)<br/>status: draft|approved|deprecated<br/>author_id, approver_id"]
        t_teams["teams<br/>id PK · workspace_id FK<br/>name, version · spec JSONB (roles, handoff graph)<br/>status, author_id, approver_id"]
        t_processes["processes<br/>id PK · workspace_id FK<br/>name, version · spec JSONB (stages, gates)<br/>status, author_id, approver_id"]
        t_squads["squads<br/>id PK · workspace_id FK<br/>name · description"]
        t_agents["agents<br/>id PK · workspace_id FK · squad_id FK<br/>model_profile_id FK · role_version<br/>autonomy_level · max_steps · max_cost_usd"]
    end

    subgraph runs["Runs"]
        t_runs["runs<br/>id PK = UUIDv5(ws, idempotency_key)<br/>workspace_id FK · name<br/>status (15 SDLC states) · outcome: running|succeeded|failed|cancelled<br/>process_version, team_version, slp_version (unused)<br/>specs_snapshot JSONB (immutable)"]
        t_stage_runs["stage_runs<br/>id PK · run_id FK · workspace_id FK<br/>name, stage_order<br/>status: pending|running|approved|rejected|skipped|cancelled|failed<br/>started_at, completed_at"]
        t_task_runs["task_runs<br/>id PK · stage_run_id FK · workspace_id FK<br/>agent_id FK · status · step_count · cost_usd<br/>branch_name · pr_url · workspace_path"]
        t_approvals["approvals<br/>id PK · workspace_id FK · run_id (SET NULL)<br/>stage_run_id, task_run_id<br/>gate_name · risk_level · status: pending|approved|rejected|expired<br/>requested_by, approved_by, comment<br/>deadline_at, decided_at, workflow_id · context JSONB"]
    end

    subgraph llm["LLM gateway + cost"]
        t_llm_model_profiles["llm_model_profiles (global)<br/>profile_name, provider, model_id PK<br/>priority · cost_per_mtok_in/out · enabled"]
        t_model_health["model_health (global)<br/>provider, model_id PK<br/>consecutive_failures · cooldown_until<br/>last_error_at/type · last_success_at"]
        t_llm_logical_calls["llm_logical_calls<br/>id PK · workspace_id, run_id, task_id, agent_id<br/>profile_name · model_id_used · provider_used<br/>status · attempt_count<br/>final_tokens_in/out, final_cost_usd<br/>total_tokens_in/out, total_cost_usd"]
        t_llm_attempts["llm_attempts<br/>id PK · logical_call_id FK<br/>attempt_num · provider · model_id · status<br/>error_message · tokens_in/out · cost_usd · latency_ms"]
        t_llm_calls["llm_calls (legacy, unused)<br/>id PK · workspace_id · task_run_id · agent_id<br/>model_name · total_tokens · cost_usd · status"]
    end

    subgraph aud["Audit (tamper-evident)"]
        t_audit_log["audit_log<br/>id PK · workspace_id (FK dropped, outlives workspace)<br/>actor_id · action · resource_id<br/>details JSONB (secrets redacted)<br/>idempotency_key UNIQUE per ws · prev_hash, hash (SHA-256 chain)<br/>created_at"]
        t_tool_call_audit_log["tool_call_audit_log<br/>id PK · workspace_id · agent_id<br/>tool_name · risk_level · result: success|denied|error|stub<br/>error_message · hash_chain UNIQUE · created_at"]
    end

    subgraph kn["Knowledge, semantic, architecture"]
        t_kb_sources["kb_sources<br/>id PK · workspace_id FK<br/>name · source_type: file|url|git · config JSONB"]
        t_kb_documents["kb_documents<br/>id PK · workspace_id FK · source_id FK<br/>title · content · chunk_index · status"]
        t_kb_embeddings["kb_embeddings<br/>document_id PK · workspace_id FK<br/>embedding VECTOR(1536) · model_name"]
        t_sem_nodes["sem_nodes<br/>id PK · workspace_id FK<br/>layer: SLP|SLPr|AM · kind · label<br/>props JSONB (GIN) · version · status"]
        t_sem_edges["sem_edges<br/>id PK · workspace_id FK · src_id, dst_id FK → sem_nodes<br/>kind · props JSONB · valid_from, valid_to"]
        t_sem_embeddings["sem_embeddings<br/>node_id PK · workspace_id FK<br/>embedding VECTOR(1536) · model_name"]
        t_arch["architecture_models / diagrams / adrs<br/>versioned architecture artifacts (design tables)"]
    end

    t_users -->|"workspace_id (no FK)"| t_workspaces
    t_agents --> t_squads
    t_agents --> t_model_profiles
    t_stage_runs -->|"1..n"| t_runs
    t_task_runs -->|"1..n"| t_stage_runs
    t_approvals --> t_task_runs
    t_llm_attempts -->|"1..n"| t_llm_logical_calls
    t_kb_documents --> t_kb_sources
    t_kb_embeddings --> t_kb_documents
    t_sem_edges --> t_sem_nodes
    t_sem_embeddings --> t_sem_nodes
```

Cross-cutting rules: tenant tables carry `workspace_id` plus an RLS policy except `llm_attempts` (no `workspace_id`/RLS; tenant-scoped through `llm_logical_calls`); `llm_model_profiles` and `model_health` are global; `runs.specs_snapshot` pins team, process and role versions (ADR-027 §6); `audit_log` is append-only with `hash = SHA-256(prev_hash ‖ fields)` and secrets redacted before hashing; `llm_logical_calls.total_* ≥ final_*` (retries); `runs.slp_version` exists but is never written; `llm_calls` is legacy and not written by current code.
