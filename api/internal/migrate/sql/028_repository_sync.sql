-- Migration: 028_repository_sync
-- COD-01: Gitea remains the source of repository metadata, branches, tags and
-- commits. SPM stores a bounded provider cache plus explicit last-sync state so
-- deleted or renamed repositories are surfaced instead of staying silently
-- stale. Expand-only: no existing column or row is dropped.

ALTER TABLE git_repositories
    ADD COLUMN IF NOT EXISTS provider_repo_id BIGINT,
    ADD COLUMN IF NOT EXISTS provider_full_name VARCHAR(512) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS default_branch_sha VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS default_branch_protected BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS sync_status VARCHAR(20) NOT NULL DEFAULT 'never'
        CHECK (sync_status IN ('never', 'ok', 'missing', 'renamed', 'error')),
    ADD COLUMN IF NOT EXISTS last_sync_attempt_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS last_synced_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS last_sync_error TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS provider_updated_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS git_repositories_sync_idx
    ON git_repositories (project_id, sync_status);

ALTER TABLE git_branches
    ADD COLUMN IF NOT EXISTS commit_message TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS protected BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE IF NOT EXISTS git_tags (
    id              UUID PRIMARY KEY DEFAULT uuidv7(),
    repository_id   UUID NOT NULL REFERENCES git_repositories(id) ON DELETE CASCADE,
    name            VARCHAR(255) NOT NULL,
    commit_sha      VARCHAR(64) NOT NULL DEFAULT '',
    message         TEXT NOT NULL DEFAULT '',
    tagger_name     VARCHAR(255) NOT NULL DEFAULT '',
    tagger_email    VARCHAR(255) NOT NULL DEFAULT '',
    tagged_at       TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (repository_id, name)
);

CREATE INDEX IF NOT EXISTS git_tags_repository_idx
    ON git_tags (repository_id, name);
