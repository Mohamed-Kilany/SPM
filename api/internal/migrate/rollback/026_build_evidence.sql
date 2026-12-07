-- Rollback: 026_build_evidence
DROP TABLE IF EXISTS build_artifacts;
DROP TABLE IF EXISTS build_steps;
DROP TABLE IF EXISTS build_jobs;
DROP INDEX IF EXISTS builds_last_seen_idx;
DROP INDEX IF EXISTS builds_repository_external_idx;
DROP INDEX IF EXISTS builds_work_item_idx;
DROP INDEX IF EXISTS builds_pull_request_idx;
ALTER TABLE builds
    DROP COLUMN IF EXISTS evidence_status,
    DROP COLUMN IF EXISTS evidence_synced_at,
    DROP COLUMN IF EXISTS last_seen_at,
    DROP COLUMN IF EXISTS duration_ms,
    DROP COLUMN IF EXISTS trigger_actor,
    DROP COLUMN IF EXISTS trigger_event,
    DROP COLUMN IF EXISTS attempt,
    DROP COLUMN IF EXISTS work_item_id,
    DROP COLUMN IF EXISTS pull_request_id;
