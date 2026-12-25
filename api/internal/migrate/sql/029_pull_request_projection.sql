-- Migration: 029_pull_request_projection
-- COD-03: pull request list, detail and checks. Gitea remains the read-only
-- provider for review state; SPM stores the provider projection needed for
-- filtered lists, offline cache fallback and snapshots. Expand-only: no
-- existing column or row is dropped.

ALTER TABLE pull_requests
    ADD COLUMN IF NOT EXISTS labels JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS requested_reviewers JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS head_sha VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS base_sha VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS source_branch VARCHAR(255) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS html_url VARCHAR(2048) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS additions INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS deletions INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS changed_files INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS comments_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS draft BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS mergeable BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS closed_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS merged_by VARCHAR(255) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS pull_requests_repository_state_idx
    ON pull_requests (repository_id, status, updated_at DESC);

CREATE INDEX IF NOT EXISTS pull_requests_repository_author_idx
    ON pull_requests (repository_id, author);

CREATE INDEX IF NOT EXISTS pull_requests_repository_head_sha_idx
    ON pull_requests (repository_id, head_sha);
