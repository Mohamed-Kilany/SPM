-- Rollback: 028_repository_sync
DROP INDEX IF EXISTS git_tags_repository_idx;
DROP TABLE IF EXISTS git_tags;
DROP INDEX IF EXISTS git_repositories_sync_idx;
ALTER TABLE git_branches
    DROP COLUMN IF EXISTS protected,
    DROP COLUMN IF EXISTS commit_message;
ALTER TABLE git_repositories
    DROP COLUMN IF EXISTS provider_updated_at,
    DROP COLUMN IF EXISTS last_sync_error,
    DROP COLUMN IF EXISTS last_synced_at,
    DROP COLUMN IF EXISTS last_sync_attempt_at,
    DROP COLUMN IF EXISTS sync_status,
    DROP COLUMN IF EXISTS default_branch_protected,
    DROP COLUMN IF EXISTS default_branch_sha,
    DROP COLUMN IF EXISTS provider_full_name,
    DROP COLUMN IF EXISTS provider_repo_id;
