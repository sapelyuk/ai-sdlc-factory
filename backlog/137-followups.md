# Follow-up backlog for #137 — kill switch in scope

Artifact produced by the docs-only PR for #137. The owner can copy these blocks
into GitHub issues or add them as sub-items of #137. No issues are created by
this PR.

---

## Follow-up 1: expire pending approvals when a run is killed

**Blocked by** #137 (needs kill endpoint).
**Labels:** `p3`, `blocked`

When a run is killed, its pending approvals rows stay pending; an approver
acting on them hits a completed workflow (signal lost). Decide: expire pending
approvals for the killed run (API-owned domain, no single-writer conflict) vs
leave and tolerate.

**Refs:** #137, ADR-028 §5.

---

## Follow-up 2: cleanup: mark stage_runs/task_runs as cancelled on run kill

**Labels:** `p3`

Kill (Option A, #137) propagates cancellation to Temporal children, but DB
`stage_runs` / `task_runs` rows stay running. Add a cleanup writer/flow or
document as a known limitation permanently.

**Refs:** #137, ADR-027 §1 (single-writer), ADR-028 §5.

---

## Follow-up 3: runs: write terminal outcome (succeeded/failed) on normal completion

**Labels:** `p2`

Pre-existing gap: `runs.outcome` is never written after insert — not even
`succeeded` / `failed`. Only the new kill path (Option A, #137) will write
`cancelled`. Implement the terminal-outcome write in the `RunWorkflow`
completion/failure paths (ADR-027 §3). Board and any outcome-filtered queries
depend on it.

**Refs:** ADR-027 §3.

---

## Follow-up 4: web(board): surface run outcome (cancelled) on the kanban board

**Labels:** `p3`

Board cards render `runs.status` only; a killed run (`outcome = cancelled`)
remains in its last SDLC column, so kill is invisible to the user. Add an
outcome indicator (e.g. terminal overlay/badge reading `runs.outcome`).

**Refs:** #137, ADR-027 §3.
