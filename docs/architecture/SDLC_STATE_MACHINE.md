# SDLC State Machine — ai-sdlc-factory

**Version 1.12 · 21.12.2026**

## 1. Overview

```
[*] --> Idea --> Research --> Requirements --> RequirementsReview
RequirementsReview --> Design --> Architecture --> ArchitectureReview
ArchitectureReview --> Planning --> InDev --> CodeReview
CodeReview --> QA --> Build --> Release --> Deploy --> Monitoring
Monitoring --> [*]
Monitoring --> Research (feedback loop)
```

## 2. States

| State | Worker | Responsible | Input artifacts | Output artifacts |
|---|---|---|---|---|
| `Idea` | `agent` | PM | owner goal | problem description |
| `Research` | `agent` | Researcher | hypothesis | research report |
| `Requirements` | `agent` | PM + Analyst | research report | PRD, SLPr v1, user stories |
| `RequirementsReview` | `human` | Reviewer + human | PRD, SLPr v1 | approve / reject |
| `Design` | `agent` | Designer | PRD | mockups, prototypes |
| `Architecture` | `agent` | Architect | PRD, SLPr | AM v1, C4 diagrams, ADR |
| `ArchitectureReview` | `human` | Reviewer + Tech Lead | AM, ADR, diagrams | approve / reject |
| `Planning` | `agent` | PM + Architect | AM, PRD | epics, tasks, sprint |
| `InDev` | `agent` | Developer | tickets | branches, PRs, commits |
| `CodeReview` | `agent` | Reviewer + Architect | PR | approve / changes_requested |
| `QA` | `agent` | QA / SDET | PR + acceptance criteria | autotests, coverage report |
| `Build` | `external` | DevOps | merged PR | image, RC, SBOM |
| `Release` | `human` | Release Manager + human | RC | approve / reject |
| `Deploy` | `external` | DevOps | approve | deployed environment |
| `Monitoring` | `scheduled` | DevOps + PM | metrics | reports, feedback tasks |

### Worker classification (v1)

Every state declares `worker` in `packages/contracts/state-machine/sdlc_transitions.json`;
the column above mirrors it and the migration contract test fails on drift.
`worker` classifies the work inside the state and the contract is the single
source of truth for the `RunWorkflow` spawn decision: `RunWorkflow` derives
whether to spawn an agent child from the contract `worker` field:

- `agent` — `RunWorkflow` spawns an agent child (idea, research, requirements, design, architecture, planning, in_dev, code_review, qa).
- `human` — waits for a human decision in the approval queue (requirements_review, architecture_review, release).
- `external` — waits for external evidence such as CI or deploy health (build, deploy).
- `scheduled` — waits for a `transition_request` signal until the feedback deadline (monitoring).

`worker` is **not** the organizational `Responsible` role of the table above or
`slp-core.yaml` (which names the team role that owns the artifacts), and it is
**not** the transition `initiator` (which describes the outgoing transition
trigger). The two legitimately differ: `in_dev` has `worker = agent` (an agent
writes the code), while its outgoing transition 3.9 has
`initiator = external_evidence` (triggered by the CI result).

### Role I/O contract (v1)

Each role declares `spec.inputs` and `spec.outputs` as an array of
`{name, artifact_type, required, schema_ref?}` (see `packages/contracts/schemas/role.schema.json`).
Each role also declares `spec.tools_policy` (`read_only` | `write_capable`) to classify
its outbound capability for anti-injection enforcement (MCP_TOOLS.md §1, SYSTEM_DESIGN.md §10.2).
For write-capable roles, an incoming handoff is sanitized before the act phase is allowed to use
its full tool set.

- `artifact_type` refers to artifacts listed in the table above. In v1 it is a free string
  validated by pattern `^[a-z][a-z0-9_-]*$`; in v2 it will become an enum sourced from
  SLP `ArtifactType` (ONTOLOGY_SPEC.md §3.1, FR-SEM).
- `required` defaults to `true`. Set `false` for optional artifacts.
- `schema_ref` is optional. When present, handoff validation (SYSTEM_DESIGN.md §8.4, #21)
  uses it as `expected_output_schema` for the recipient.

## 3. Transitions and conditions

The authoritative machine-readable table is
`packages/contracts/state-machine/sdlc_transitions.json`. The table below
mirrors it; the migration contract test fails when the two drift. Section IDs
are stable references: the four pre-existing IDs (3.9, 3.10, 3.12, 3.15) are
preserved and the remaining IDs fill the gaps, so the numeric order is not the
reading order. The reading order follows the state order of section 2.

Every transition is executed by the run workflow (`RunWorkflow`), which is the
only writer of `runs.status` (ADR-027). A transition that does not satisfy its
condition or gate keeps the run in its current state, writes an audit event
and never moves the run. Every transition is additionally bounded by the
StageRun deadline and the circuit breakers of section 7.

| ID | Transition | Initiator | Condition | Gate | On error |
|---|---|---|---|---|---|
| 3.1 | Idea → Research | run workflow | Run started with the owner goal; the problem description is captured (§2). | — | Stay in Idea; audit; escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.2 | Research → Requirements | run workflow | Research report produced from the hypothesis; findings recorded (§2). | — | Stay in Research; audit; escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.3 | Requirements → RequirementsReview | run workflow | PRD, SLPr v1 and user stories produced (§2). | — | Stay in Requirements; audit; escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.4 | RequirementsReview → Design | human approval | `requirements_approved` passes: approve plus resolved comments (§4). A rejection returns the notes to the PM. | `requirements_approved` | Stay in RequirementsReview; audit; timeout blocks; no escalation. |
| 3.5 | Design → Architecture | run workflow | Mockups and prototypes produced (§2). | — | Stay in Design; audit; escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.6 | Architecture → ArchitectureReview | run workflow | AM v1, C4 diagrams and ADR produced (§2); the AM change passes the `semantic_valid` inference rules (§4). | `semantic_valid` | Stay in Architecture; audit; escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.7 | ArchitectureReview → Planning | human approval | `architecture_approved` passes: approve plus a valid AM (§4). A rejection returns the notes to the architect. | `architecture_approved` | Stay in ArchitectureReview; audit; timeout blocks; no escalation. |
| 3.8 | Planning → InDev | run workflow | Epics, tasks and the sprint plan produced (§2). | — | Stay in Planning; audit; escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.9 | InDev → CodeReview | external evidence | PR opened; `ci_green` passes: all CI checks green (§4); new code coverage >= 80%; Conventional Commits observed. | `ci_green` | Stay in InDev; audit; CI failure blocks (§5); escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.10 | CodeReview → QA | run workflow (reviewer agent) | `review_approved` passes: approval from a reviewer that is not the PR author (§4); `max_rounds=3` (§7). Changes requested return the notes to the author. | `review_approved` | Stay in CodeReview; audit; escalate after `max_rounds` (§6). |
| 3.12 | QA → Build | run workflow | `qa_passed` passes: all test levels green, coverage thresholds met, critical/high bugs closed (§4). Critical defects or test failures block the run (§5). | `qa_passed` | Stay in QA; audit; critical defects or test failure block (§5); escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.11 | Build → Release | external evidence | Image, RC and SBOM produced (§2); `sbom_signed` passes: SBOM present and image signed (§4). | `sbom_signed` | Stay in Build; audit; escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.15 | Release → Deploy | human approval | `prod_approved` passes: human approve (R3); release notes in KB; DB migrations verified (§4). A rejection returns the notes to the release manager. | `prod_approved` | Stay in Release; audit; timeout blocks; no escalation. |
| 3.13 | Deploy → Monitoring | external evidence | `deploy_healthy` passes: healthcheck plus metrics normal (§4). | `deploy_healthy` | Stay in Deploy; audit; escalate on `max_steps`/`max_cost_usd` (§6). |
| 3.14 | Monitoring → Research | scheduled | Monitoring reports produced feedback tasks; the scheduled feedback review starts the next Research cycle (same run: a new Research StageRun of the same run, not a new run; feedback loop of §1). | — | Stay in Monitoring; audit; no escalation. |

Error semantics in the table are the three dimensions of the contract:
`stay in state` (the run never moves on a rejected transition), `audit` (the
rejection is written to `audit_log`) and `escalate` (the condition that hands
the run to a human, per section 6). The machine-readable form encodes them as
`error.status`, `error.audit` and `error.escalation`.

## 4. Gates

| Gate | Type | Where applied | Criterion |
|---|---|---|---|
| `requirements_approved` | human_approval | RequirementsReview → Design | Approve + resolved comments |
| `architecture_approved` | human_approval | ArchitectureReview → Planning | Approve + valid AM |
| `ci_green` | auto | InDev → CodeReview | All CI checks green |
| `review_approved` | agent_review | CodeReview → QA | Approve from reviewer |
| `qa_passed` | auto | QA → Build | Tests green, coverage thresholds |
| `sbom_signed` | auto | Build → Release | SBOM + image signature |
| `prod_approved` | human_approval | Release → Deploy | Human approve (R3) |
| `deploy_healthy` | auto | Deploy → Monitoring | Healthcheck + metrics normal |
| `conformance_ok` | auto | On merge to main | Drift <= warning |
| `kb_published` | agent_review | Diagram → KB | Validator + review |
| `semantic_valid` | auto | All SLPr/AM changes | Inference rules §7 |

Implementation: `RunWorkflow` evaluates the gate via `WaitGate` (`run_workflow.go`) before applying the transition; a rejection keeps the run in the current state (`stay_in_state`) and starts a rework child for the producer agent (issue #126, #20, #169; `SYSTEM_DESIGN.md §8.1`).

## 5. Blocking conditions

A task is **blocked** when:
1. Presence of `critical` defects in QA.
2. CI or test failure.
3. Missing approval from required gate.
4. Budget exceeded.
5. `drift` of `critical` level detected.
6. Presence of `stale` diagrams.
7. Prompt injection detected.

## 6. Escalation

Escalation to human when:
- `max_rounds` exceeded in review loop (default 3);
- `max_steps` or `max_cost_usd` exceeded;
- repeated actions detector triggered;
- 3 iterations of self-correction loop rejected.

## 7. Circuit breakers

| Circuit breaker | Default value |
|---|---|
| `max_rounds` in review loop | 3 |
| `max_steps` per TaskRun | 60 |
| `max_cost_usd` per TaskRun | 3.0 |
| `max_wall_minutes` per TaskRun | 45 |
| `deadline` per StageRun | 24 hours |
| `max_conflict_rereads` per transition (ADR-027 §2) | 3 |

The idempotency cache (ADR-026) supports circuit-breaker recovery: when a transient provider failure triggers a retry, the cache ensures the provider is not double-billed (LLM) or the side effect not duplicated (Tool). See `SYSTEM_DESIGN.md` §8.5, §11.1.

Two of these breakers do not by themselves escalate to a human:

- A gate rejection records a `stay_in_state` audit record and starts a rework
  child; escalation happens only when `max_rounds` is exceeded (§6).
- A StageRun `deadline` that expires while the run waits for evidence records a
  `stay_in_state` audit record (`reason = "stage deadline exceeded"`) and stops
  waiting; it is not an escalation policy and does not change `runs.status`.
- A `scheduled` state (monitoring) waits for a `transition_request` signal
  until the feedback deadline, not for a time-based trigger. On deadline expiry
  without a signal it records the same `stay_in_state` audit record, stays in
  the scheduled state and ends the run as `succeeded` (§10).

## 8. Risk levels and autonomy

| Level | Actions | Gate |
|---|---|---|
| R0 | Read (KB, repo, web) | Automatic |
| R1 | Commit to working branch, comments, PR | Automatic |
| R2 | Merge to main, DB migrations, staging deploy | Per autonomy profile |
| R3 | Prod deploy, data deletion, permission changes | Always human approve |

## 9. Version snapshots for reproducibility

Each Run pins the resolvable snapshot set: `role_versions[]`, `team_version`,
`process_version` (ADR-027 §6, amended 2026-12-18). `model_profiles[]`,
`knowledge_snapshot_id`, `slp_version`, `slpr_version` and `am_version` are
deferred: the registry read model does not supply them, `model_profiles` is a
workspace-scoped unversioned table (migration 0001) with no team/role mapping,
no knowledge-base snapshot concept exists (migration 0003), and semantic layers
have per-node versions only with no layer-wide contract. `runs.slp_version`
exists as a column but is never written (unused column). Snapshot equality is
canonical/semantic JSON equality (JSONB normalizes key order and spacing), not
byte-identical comparison.

## 10. Persistence

The state machine is persisted in `runs.status` with a single writer
(`RunWorkflow`, ADR-027). A transition is a guarded
`UPDATE runs SET status = $to WHERE id = $1 AND status = $from`: a zero-row
result is a conflict, the workflow re-reads the run and re-evaluates instead of
retrying the same write. Re-reads are bounded to 3 (ADR-027 §2); an unresolved
conflict fails the workflow and is escalated to a human (issue #40).

- Every accepted transition appends an `audit_log` row with action
  `run_status_changed` and details `{run_id, stage_run_id, from, to, actor,
  gate, reason}`, and publishes `RUN_EVENT_TYPE_STAGE_TRANSITION` to the
  `AI_SDLC_FACTORY_RUN_EVENTS` JetStream stream (subject
  `ai-sdlc-factory.runs.<run_id>.events`). The idempotency key of both writes is
  `<run_id>:<transition sequence>`. The sequence is a one-based ordinal,
  incremented before each record — including the `stay_in_state` records below —
  so two rejections of the same state never share a key.
- A gate rejection or an expired StageRun deadline does not move the run; it
  appends a `stay_in_state` record where `from` is the current state and `to` is
  the requested (rejected) target state (the two differ; the run status is
  unchanged because the transition is not applied). Such a record adds a
  `status = "stay_in_state"` field to the 7-field set above and uses a
  `:rejected` / `:cmd_rejected` / `:deadline` key suffix.
- `stage_runs` is 1:1 with the 15 states; `(run_id, status)` is not unique
  because the Monitoring → Research feedback loop may repeat a state.
- `runs.specs_snapshot` pins the versions of section 9 at run start and is
  immutable: the first `CreateRun` insert is the only writer, and a repeated
  `idempotency_key` on `POST /api/v1/runs` returns `409 Conflict` without
  overwriting the pinned snapshot (ADR-027 §6). Equality is semantic JSON
  equality, not byte-identical comparison.
- The run outcome is persisted separately in `runs.outcome` (ADR-027 §3,
  issue #190): `RunWorkflow` writes `succeeded` on normal completion and
  `failed` on failure completion — including a panic, where a deferred recover
  records `failed` before re-panicking (issue #198) — through the guarded
  `UpdateRunOutcome` write (`WHERE outcome = 'running'`, so the first terminal
  outcome wins), and `cancelled` on a kill (ADR-028 §5). The workflow does not close while the
  terminal outcome has not been applied: the write retries are uncapped with a
  bounded backoff, and a guard rejection is accepted as first-writer-wins. A
  feedback-timeout exit (the Monitoring → Research loop stopping at its deadline,
  §7) is a designed normal stop, not an escalation failure, so it is recorded as
  `succeeded`. The outcome write never changes `runs.status`.
- Writers (ADR-027 §8, issue #212): `RunWorkflow` writes `runs.status`, `runs.outcome` and
  `stage_runs.status` (via activities); `TaskRunWorkflow` creates and transitions its own
  `task_runs` row. The API is read-only for them (`approvals` excepted). Terminal cleanup in
  `RunWorkflow`: kill → open stage/task rows `cancelled`, failure exit → `failed`, deadline
  stop → open monitoring row `approved` (any open task row `completed`); guarded
  non-terminal transitions only, never deletion; gate rejection is not terminal.
- A run-level or day-level budget abort in `RunWorkflow` (issue #197) is a
  failure exit: the abort error maps to `runs.outcome='failed'` (ADR-027 §3
  invariant). It happens before the next child starts and is audited as
  `budget_exceeded` (level `run` or `day`); it is distinct from the
  feedback-timeout stop above, which remains `succeeded`.

## Document changes

| Version | Date | Changes |
|---|---|---|
| 1.12 | 21.12.2026 | Section 10: stage/task writer assignment and the terminal cleanup matrix (kill → `cancelled`, failure exits → `failed`, feedback-deadline stop → `approved`/`completed`; guarded, never deletion; gate rejection not terminal) (#212, ADR-027 §8). |
| 1.11 | 18.12.2026 | Section 9: aligned the pinned snapshot set with the resolvable set (`role_versions[]`, `team_version`, `process_version`), deferred the remaining fields with reasons, documented `runs.slp_version` as an unused column; section 10: replay returns 409 Conflict and snapshot equality is semantic JSON equality (#185, ADR-027 §6). |
| 1.10 | 18.12.2026 | Sections 2 and 7: a `scheduled` state waits for a `transition_request` signal until the feedback deadline (not a time-based trigger); the API rejects transitions with the `scheduled` initiator with 409 before signalling (#184, ADR-028 §4). |
| 1.9 | 17.12.2026 | Section 2: per-state `worker` classification (`agent` / `human` / `external` / `scheduled`) mirrored in `sdlc_transitions.json`; documented its distinction from the organizational `Responsible` role and the transition `initiator` (#177). |
| 1.8 | 16.12.2026 | Section 10: `failed` also covers the `RunWorkflow` panic path (a deferred recover records `failed` before re-panicking, #198). |
| 1.7 | 15.12.2026 | Section 4: gate implementation is the `RunWorkflow` → `WaitGate` path (`run_workflow.go`); section 10: a run/day budget abort maps to `runs.outcome='failed'` (#197, ADR-027 §3). |
| 1.6 | 13.12.2026 | Section 10: outcome write invariant (no close while the outcome is unapplied, uncapped bounded-backoff retries, guard rejection is first-writer-wins); feedback-timeout exit recorded as `succeeded` (#190, ADR-027 §3). |
| 1.5 | 12.12.2026 | Section 10: `runs.outcome` terminal write on completion/failure (#190, ADR-027 §3). |
| 1.4 | 03.12.2026 | Section 10: bounded conflict re-reads, one-based transition sequence, stay_in_state records; section 7: max_conflict_rereads breaker and non-escalating deadline/rejection semantics (ADR-027) |
| 1.2 | 26.11.2026 | Completed section 3 with all 15 transitions and linked it to the machine-readable contract |
| 1.1 | 16.10.2026 | Added conformance_ok, semantic_valid gates |
| 1.0 | 16.10.2026 | Initial specification |
