-- Migration: 027_argo_reconciliation
-- DEL-02: Argo CD is the only source of deployment state. Deployments gain the
-- exact application state Argo reports (sync, target vs live revision, source
-- manifest and images), and an append-only sync history records every observed
-- transition. Nothing here accepts a user-entered deployment result.

ALTER TABLE deployments
    ADD COLUMN IF NOT EXISTS sync_status VARCHAR(20) NOT NULL DEFAULT 'unknown'
        CHECK (sync_status IN ('unknown', 'synced', 'out_of_sync')),
    ADD COLUMN IF NOT EXISTS target_revision VARCHAR(255) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS source_repo_url VARCHAR(2048) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS source_path VARCHAR(1024) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS images JSONB NOT NULL DEFAULT '[]'::jsonb
        CHECK (jsonb_typeof(images) = 'array'),
    ADD COLUMN IF NOT EXISTS last_observed_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS observed_via VARCHAR(32) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS deployments_sync_idx ON deployments (project_id, sync_status);
CREATE INDEX IF NOT EXISTS deployments_observed_idx ON deployments (project_id, last_observed_at DESC);

CREATE TABLE IF NOT EXISTS deployment_syncs (
    id               UUID PRIMARY KEY DEFAULT uuidv7(),
    deployment_id    UUID NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
    app_name         VARCHAR(255) NOT NULL DEFAULT '',
    sync_status      VARCHAR(20) NOT NULL DEFAULT 'unknown'
                     CHECK (sync_status IN ('unknown', 'synced', 'out_of_sync')),
    health_status    VARCHAR(20) NOT NULL DEFAULT 'unknown'
                     CHECK (health_status IN ('unknown', 'healthy', 'degraded', 'unhealthy')),
    revision         VARCHAR(255) NOT NULL DEFAULT '',
    target_revision  VARCHAR(255) NOT NULL DEFAULT '',
    source_repo_url  VARCHAR(2048) NOT NULL DEFAULT '',
    source_path      VARCHAR(1024) NOT NULL DEFAULT '',
    images           JSONB NOT NULL DEFAULT '[]'::jsonb
                     CHECK (jsonb_typeof(images) = 'array'),
    details          JSONB NOT NULL DEFAULT '{}'::jsonb,
    observed_via     VARCHAR(32) NOT NULL DEFAULT '',
    observed_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS deployment_syncs_deployment_idx
    ON deployment_syncs (deployment_id, observed_at DESC);
