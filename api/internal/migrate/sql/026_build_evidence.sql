-- Migration: 026_build_evidence
-- DEL-01: Gitea Actions runs are the only source of build evidence. Builds
-- gain traceability and freshness columns plus normalized job, step and
-- artifact tables. Nothing here accepts a user-entered result.

ALTER TABLE builds
    ADD COLUMN IF NOT EXISTS pull_request_id UUID REFERENCES pull_requests(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS work_item_id UUID REFERENCES work_items(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS attempt INTEGER NOT NULL DEFAULT 1 CHECK (attempt > 0),
    ADD COLUMN IF NOT EXISTS trigger_event VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS trigger_actor VARCHAR(255) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS duration_ms BIGINT,
    ADD COLUMN IF NOT EXISTS last_seen_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS evidence_synced_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS evidence_status VARCHAR(20) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS builds_pull_request_idx ON builds (pull_request_id);
CREATE INDEX IF NOT EXISTS builds_work_item_idx ON builds (work_item_id);
CREATE INDEX IF NOT EXISTS builds_repository_external_idx ON builds (repository_id, external_id);
CREATE INDEX IF NOT EXISTS builds_last_seen_idx ON builds (project_id, status, last_seen_at);

CREATE TABLE IF NOT EXISTS build_jobs (
    id           UUID PRIMARY KEY DEFAULT uuidv7(),
    build_id     UUID NOT NULL REFERENCES builds(id) ON DELETE CASCADE,
    external_id  VARCHAR(64) NOT NULL DEFAULT '',
    name         VARCHAR(255) NOT NULL DEFAULT '',
    status       VARCHAR(20) NOT NULL DEFAULT 'queued'
                 CHECK (status IN ('queued', 'running', 'success', 'failure', 'cancelled', 'timed_out')),
    conclusion   VARCHAR(64) NOT NULL DEFAULT '',
    runner_name  VARCHAR(255) NOT NULL DEFAULT '',
    head_sha     VARCHAR(64) NOT NULL DEFAULT '',
    logs_url     VARCHAR(2048) NOT NULL DEFAULT '',
    started_at   TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    duration_ms  BIGINT,
    metadata     JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (build_id, external_id)
);

CREATE INDEX IF NOT EXISTS build_jobs_build_idx ON build_jobs (build_id, external_id);

CREATE TABLE IF NOT EXISTS build_steps (
    id           UUID PRIMARY KEY DEFAULT uuidv7(),
    job_id       UUID NOT NULL REFERENCES build_jobs(id) ON DELETE CASCADE,
    number       INTEGER NOT NULL DEFAULT 0,
    name         VARCHAR(255) NOT NULL DEFAULT '',
    status       VARCHAR(20) NOT NULL DEFAULT 'queued'
                 CHECK (status IN ('queued', 'running', 'success', 'failure', 'cancelled', 'timed_out')),
    conclusion   VARCHAR(64) NOT NULL DEFAULT '',
    started_at   TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    duration_ms  BIGINT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (job_id, number)
);

CREATE INDEX IF NOT EXISTS build_steps_job_idx ON build_steps (job_id, number);

CREATE TABLE IF NOT EXISTS build_artifacts (
    id          UUID PRIMARY KEY DEFAULT uuidv7(),
    build_id    UUID NOT NULL REFERENCES builds(id) ON DELETE CASCADE,
    job_id      UUID REFERENCES build_jobs(id) ON DELETE SET NULL,
    external_id VARCHAR(64) NOT NULL DEFAULT '',
    name        VARCHAR(255) NOT NULL DEFAULT '',
    size_bytes  BIGINT NOT NULL DEFAULT 0,
    download_url VARCHAR(2048) NOT NULL DEFAULT '',
    expired     BOOLEAN NOT NULL DEFAULT FALSE,
    expires_at  TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (build_id, external_id)
);

CREATE INDEX IF NOT EXISTS build_artifacts_build_idx ON build_artifacts (build_id, external_id);
CREATE INDEX IF NOT EXISTS build_artifacts_job_idx ON build_artifacts (job_id);
