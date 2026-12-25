-- Rollback: 029_pull_request_projection
DROP INDEX IF EXISTS pull_requests_repository_head_sha_idx;
DROP INDEX IF EXISTS pull_requests_repository_author_idx;
DROP INDEX IF EXISTS pull_requests_repository_state_idx;
ALTER TABLE pull_requests
    DROP COLUMN IF EXISTS merged_by,
    DROP COLUMN IF EXISTS closed_at,
    DROP COLUMN IF EXISTS mergeable,
    DROP COLUMN IF EXISTS draft,
    DROP COLUMN IF EXISTS comments_count,
    DROP COLUMN IF EXISTS changed_files,
    DROP COLUMN IF EXISTS deletions,
    DROP COLUMN IF EXISTS additions,
    DROP COLUMN IF EXISTS html_url,
    DROP COLUMN IF EXISTS source_branch,
    DROP COLUMN IF EXISTS base_sha,
    DROP COLUMN IF EXISTS head_sha,
    DROP COLUMN IF EXISTS requested_reviewers,
    DROP COLUMN IF EXISTS labels;
