# 12 — SDLC State Machine

**ai-sdlc-factory — SDLC state machine: 15 states, initiators and quality gates**

Source: `A03-sdlc-state-machine.drawio`, verified against `packages/contracts/state-machine/sdlc_transitions.json`, `SDLC_STATE_MACHINE.md` §3–4 and `ADR-027` §8 (#217). Transition IDs follow the contract (3.x). Dashed edge = scheduled feedback trigger.

```mermaid
flowchart TB
    subgraph sm["15 SDLC states (runs.status)"]
        s_idea["Idea<br/>agent"]
        s_research["Research<br/>agent"]
        s_requirements["Requirements<br/>agent"]
        s_requirements_review["RequirementsReview<br/>human gate"]
        s_design["Design<br/>agent"]
        s_architecture["Architecture<br/>agent"]
        s_architecture_review["ArchitectureReview<br/>human gate"]
        s_planning["Planning<br/>agent"]
        s_in_dev["InDev<br/>agent"]
        s_code_review["CodeReview<br/>agent review"]
        s_qa["QA<br/>agent"]
        s_build["Build<br/>external evidence (CI)"]
        s_release["Release<br/>human gate"]
        s_deploy["Deploy<br/>external evidence"]
        s_monitoring["Monitoring<br/>scheduled"]
    end

    subgraph legend["State colours"]
        lg1["Agent state (TaskRunWorkflow child)"]:::agent
        lg2["Human review state / human_approval gate"]:::human
        lg3["Agent-review gate (reviewer ≠ author, ≤ 3 rounds)"]:::review
        lg4["Waits for external evidence (CI, deploy monitor)"]:::external
        lg5["Scheduled"]:::scheduled
    end

    s_idea -->|"3.1 run_workflow"| s_research
    s_research -->|"3.2 run_workflow"| s_requirements
    s_requirements -->|"3.3 run_workflow"| s_requirements_review
    s_requirements_review -->|"3.4 human_approval ◆ requirements_approved"| s_design
    s_design -->|"3.5 run_workflow"| s_architecture
    s_architecture -->|"3.6 run_workflow ◆ semantic_valid (auto)"| s_architecture_review
    s_architecture_review -->|"3.7 human_approval ◆ architecture_approved"| s_planning
    s_planning -->|"3.8 run_workflow"| s_in_dev
    s_in_dev -->|"3.9 external_evidence ◆ ci_green (auto)"| s_code_review
    s_code_review -->|"3.10 run_workflow ◆ review_approved (agent_review)"| s_qa
    s_qa -->|"3.12 run_workflow ◆ qa_passed (auto)"| s_build
    s_build -->|"3.11 external_evidence ◆ sbom_signed (auto)"| s_release
    s_release -->|"3.15 human_approval ◆ prod_approved"| s_deploy
    s_deploy -->|"3.13 external_evidence ◆ deploy_healthy (auto)"| s_monitoring
    s_monitoring -.->|"3.14 scheduled feedback (not API-forwardable: 409, #184)"| s_research

    classDef agent fill:#d5e8d4
    classDef human fill:#ffe6cc
    classDef review fill:#f8cecc
    classDef external fill:#e1d5e7
    classDef scheduled fill:#f5f5f5
    class s_idea,s_research,s_requirements,s_design,s_architecture,s_planning,s_in_dev,s_qa agent
    class s_requirements_review,s_architecture_review,s_release human
    class s_code_review review
    class s_build,s_deploy external
    class s_monitoring scheduled
```

Gate types (11 in the registry, `apps/worker/internal/gates/registry.go`): `human_approval` — requirements_approved, architecture_approved, prod_approved (approver ≠ requester, deadline 24 h, status pending / approved / rejected / expired); `agent_review` — review_approved, kb_published (independent reviewer, max 3 rounds); `auto` (pure rules over evidence facts, no LLM) — semantic_valid, ci_green, qa_passed, sbom_signed, deploy_healthy, conformance_ok.

Rules: a rejected or failed gate does not change status (audited `stay_in_state`) · illegal commands are rejected with an audit event · the status update is a guarded `UPDATE` (optimistic lock, ≤ 3 retries) · agent transitions escalate on max steps or cost · `specs_snapshot` pins team, process and role versions at run start (ADR-027 §6).

Writers (ADR-027 §8, #212): `runs.status` and `runs.outcome` — `RunWorkflow` only; `stage_runs.status` — `RunWorkflow` through the `CreateStageRun` / `UpdateStageRunStatus` activities; `task_runs` — `TaskRunWorkflow` through the `CreateTaskRun` / `UpdateTaskRunStatus` activities. The API is read-only for these tables; `approvals` is the exception (API writer, #188). Terminal cleanup via `CleanupRun`: kill → open stage/task rows `cancelled`; error, panic or budget abort (`outcome = failed`) → `failed`; feedback-deadline stop (`outcome = succeeded`) → the open monitoring row `approved` and open task rows `completed`. A gate rejection is not terminal: no cleanup. Transition 3.14 (`scheduled`) is rejected by the API with 409 before signalling (#184).
