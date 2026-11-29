-- Name: 0019_runs_outcome_and_specs_snapshot
-- Description: additive runs.outcome and runs.specs_snapshot columns
-- References: ADR-027 (run state authority and persistence), SDLC_STATE_MACHINE.md §9
-- FR-ORCH, NFR-2
--
-- Additive only. The runs.status CHECK constraint (the 15 SDLC states from
-- packages/contracts/state-machine/sdlc_transitions.json) is intentionally
-- not touched: outcome records how a run ended, independently of the state
-- machine (ADR-027 point 3), and specs_snapshot pins the versions a run
-- executes against (ADR-027 point 6). No backfill and no reindex: every
-- existing row gets the 'running' default, and specs_snapshot stays NULL
-- until Stage 3 writes the snapshot at run start.

BEGIN;

ALTER TABLE runs
    ADD COLUMN outcome TEXT NOT NULL DEFAULT 'running'
    CONSTRAINT runs_outcome_check CHECK (outcome IN ('running', 'succeeded', 'failed', 'cancelled'));

ALTER TABLE runs
    ADD COLUMN specs_snapshot JSONB NULL;

COMMIT;
