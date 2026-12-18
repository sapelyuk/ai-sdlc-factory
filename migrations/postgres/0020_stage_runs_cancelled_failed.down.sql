-- Name: 0020_stage_runs_cancelled_failed (down)
-- Description: revert stage_runs.status to the 0002 value set
-- References: ADR-027, issue #212
--
-- Restores the original 0002 CHECK constraint. Rows holding 'cancelled' or
-- 'failed' must be resolved before rolling back, as with any CHECK narrowing.

BEGIN;

ALTER TABLE stage_runs DROP CONSTRAINT stage_runs_status_check;
ALTER TABLE stage_runs ADD CONSTRAINT stage_runs_status_check
    CHECK (status IN ('pending', 'running', 'approved', 'rejected', 'skipped'));

COMMIT;
