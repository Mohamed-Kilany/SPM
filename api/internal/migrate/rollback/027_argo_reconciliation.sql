-- Rollback: 027_argo_reconciliation
DROP TABLE IF EXISTS deployment_syncs;
DROP INDEX IF EXISTS deployments_observed_idx;
DROP INDEX IF EXISTS deployments_sync_idx;
ALTER TABLE deployments
    DROP COLUMN IF EXISTS observed_via,
    DROP COLUMN IF EXISTS last_observed_at,
    DROP COLUMN IF EXISTS images,
    DROP COLUMN IF EXISTS source_path,
    DROP COLUMN IF EXISTS source_repo_url,
    DROP COLUMN IF EXISTS target_revision,
    DROP COLUMN IF EXISTS sync_status;
