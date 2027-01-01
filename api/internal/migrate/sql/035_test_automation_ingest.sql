-- Migration: 035_test_automation_ingest
-- TST-05: idempotent CI result ingestion, unmatched result reporting, exact
-- result evidence links, and feature coverage exception register.
-- Expand-only; existing imports keep their rows and read as empty metadata.

ALTER TABLE test_runs
    ADD COLUMN IF NOT EXISTS import_run_id VARCHAR(255) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS import_commit VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS import_key VARCHAR(300) NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS test_runs_import_key_unique_idx
    ON test_runs (project_id, import_key)
    WHERE import_key <> '';

CREATE INDEX IF NOT EXISTS test_runs_import_commit_idx
    ON test_runs (project_id, import_commit)
    WHERE import_commit <> '';

ALTER TABLE test_results
    ADD COLUMN IF NOT EXISTS evidence_url VARCHAR(2048) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS import_metadata JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(import_metadata) = 'object');

CREATE TABLE IF NOT EXISTS test_import_unmatched (
    id              UUID PRIMARY KEY DEFAULT uuidv7(),
    project_id      UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    test_run_id     UUID NOT NULL REFERENCES test_runs(id) ON DELETE CASCADE,
    suite           VARCHAR(1024) NOT NULL DEFAULT '',
    classname       VARCHAR(1024) NOT NULL DEFAULT '',
    name            VARCHAR(1024) NOT NULL DEFAULT '',
    automation_ref  VARCHAR(1024) NOT NULL DEFAULT '',
    identity        VARCHAR(2048) NOT NULL DEFAULT '',
    status          VARCHAR(20) NOT NULL DEFAULT 'not_run'
                    CHECK (status IN ('not_run', 'passed', 'failed', 'blocked', 'skipped')),
    reason          VARCHAR(255) NOT NULL DEFAULT '',
    metadata        JSONB NOT NULL DEFAULT '{}'::jsonb
                    CHECK (jsonb_typeof(metadata) = 'object'),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS test_import_unmatched_project_idx
    ON test_import_unmatched (project_id, created_at DESC);
CREATE INDEX IF NOT EXISTS test_import_unmatched_run_idx
    ON test_import_unmatched (test_run_id, created_at);

CREATE TABLE IF NOT EXISTS test_coverage_exceptions (
    id          UUID PRIMARY KEY DEFAULT uuidv7(),
    project_id  UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    feature_id  UUID NOT NULL REFERENCES features(id) ON DELETE CASCADE,
    reason      VARCHAR(500) NOT NULL CHECK (char_length(btrim(reason)) >= 3),
    created_by  UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (feature_id)
);

CREATE INDEX IF NOT EXISTS test_coverage_exceptions_project_idx
    ON test_coverage_exceptions (project_id);
CREATE INDEX IF NOT EXISTS test_coverage_exceptions_created_by_idx
    ON test_coverage_exceptions (created_by);
