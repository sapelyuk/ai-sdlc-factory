-- Name: 0019_runs_outcome_and_specs_snapshot (down)
-- Description: drop runs.specs_snapshot and runs.outcome
-- References: ADR-027
--
-- Reverses the additive migration. Dropping outcome also drops its CHECK
-- constraint. runs.status and all other existing columns are untouched.

BEGIN;

ALTER TABLE runs DROP COLUMN IF EXISTS specs_snapshot;
ALTER TABLE runs DROP COLUMN IF EXISTS outcome;

COMMIT;
