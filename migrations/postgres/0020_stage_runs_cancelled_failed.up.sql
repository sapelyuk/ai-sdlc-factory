-- Name: 0020_stage_runs_cancelled_failed
-- Description: add 'cancelled' and 'failed' to stage_runs.status
-- References: ADR-027 (run state authority), ADR-028 §5, issue #212
-- FR-ORCH, NFR-2
--
-- The stage status lifecycle needs two terminal states beyond the state
-- machine outcomes: 'cancelled' when a run is killed and open stage rows are
-- closed by the worker cleanup, and 'failed' when the run aborts on an error,
-- panic or budget breach. This extends the CHECK constraint from migration
-- 0002; task_runs.status is unchanged.

BEGIN;

ALTER TABLE stage_runs DROP CONSTRAINT stage_runs_status_check;
ALTER TABLE stage_runs ADD CONSTRAINT stage_runs_status_check
    CHECK (status IN ('pending', 'running', 'approved', 'rejected', 'skipped', 'cancelled', 'failed'));

COMMIT;
