-- Migration: 033_delivery_promotion_rollback
-- DEL-03: environment approval policies, freeze windows with audited
-- exceptions, controlled environment promotions and rollback records.
-- Expand-only. Argo CD remains the only deployment writer; promotions and
-- rollbacks are control records whose provider outcome is settled from Argo
-- observations.

ALTER TABLE environments
    ADD COLUMN IF NOT EXISTS required_approvals INTEGER NOT NULL DEFAULT 0
        CHECK (required_approvals BETWEEN 0 AND 20),
    ADD COLUMN IF NOT EXISTS approver_roles JSONB NOT NULL DEFAULT '["owner","maintainer"]'::jsonb
        CHECK (jsonb_typeof(approver_roles) = 'array'),
    ADD COLUMN IF NOT EXISTS allow_self_approval BOOLEAN NOT NULL DEFAULT FALSE;

UPDATE environments
SET required_approvals = 1
WHERE requires_approval = TRUE AND required_approvals = 0;

CREATE TABLE IF NOT EXISTS deployment_freeze_windows (
    id             UUID PRIMARY KEY DEFAULT uuidv7(),
    project_id     UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    environment_id UUID REFERENCES environments(id) ON DELETE CASCADE,
    name           VARCHAR(255) NOT NULL,
    reason         VARCHAR(2000) NOT NULL DEFAULT '',
    starts_at      TIMESTAMPTZ NOT NULL,
    ends_at        TIMESTAMPTZ NOT NULL,
    created_by     UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (ends_at > starts_at)
);

CREATE INDEX IF NOT EXISTS deployment_freeze_windows_project_idx
    ON deployment_freeze_windows (project_id, starts_at DESC);
CREATE INDEX IF NOT EXISTS deployment_freeze_windows_env_idx
    ON deployment_freeze_windows (environment_id, starts_at DESC);
CREATE INDEX IF NOT EXISTS deployment_freeze_windows_created_by_idx
    ON deployment_freeze_windows (created_by);

CREATE TABLE IF NOT EXISTS delivery_promotions (
    id                     UUID PRIMARY KEY DEFAULT uuidv7(),
    project_id             UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    target_environment_id  UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    source_environment_id  UUID REFERENCES environments(id) ON DELETE SET NULL,
    source_deployment_id   UUID REFERENCES deployments(id) ON DELETE SET NULL,
    current_deployment_id  UUID REFERENCES deployments(id) ON DELETE SET NULL,
    release_id             UUID REFERENCES releases(id) ON DELETE SET NULL,
    build_id               UUID REFERENCES builds(id) ON DELETE SET NULL,
    requested_by           UUID REFERENCES users(id) ON DELETE SET NULL,
    requested_by_name      VARCHAR(255) NOT NULL DEFAULT '',
    requested_by_role      VARCHAR(32) NOT NULL DEFAULT '',
    reason                 VARCHAR(1000) NOT NULL DEFAULT '',
    candidate_version      VARCHAR(255) NOT NULL DEFAULT '',
    candidate_revision     VARCHAR(255) NOT NULL DEFAULT '',
    current_version        VARCHAR(255) NOT NULL DEFAULT '',
    current_revision       VARCHAR(255) NOT NULL DEFAULT '',
    version_diff           JSONB NOT NULL DEFAULT '{}'::jsonb
                           CHECK (jsonb_typeof(version_diff) = 'object'),
    policy_checks          JSONB NOT NULL DEFAULT '[]'::jsonb
                           CHECK (jsonb_typeof(policy_checks) = 'array'),
    status                 VARCHAR(24) NOT NULL DEFAULT 'pending_approval'
                           CHECK (status IN ('blocked', 'pending_approval', 'approved',
                                             'executing', 'completed', 'failed',
                                             'rejected', 'cancelled')),
    required_approvals     INTEGER NOT NULL DEFAULT 0
                           CHECK (required_approvals BETWEEN 0 AND 20),
    approver_roles         JSONB NOT NULL DEFAULT '[]'::jsonb
                           CHECK (jsonb_typeof(approver_roles) = 'array'),
    allow_self_approval    BOOLEAN NOT NULL DEFAULT FALSE,
    freeze_blocked         BOOLEAN NOT NULL DEFAULT FALSE,
    freeze_window_ids      JSONB NOT NULL DEFAULT '[]'::jsonb
                           CHECK (jsonb_typeof(freeze_window_ids) = 'array'),
    outcome                TEXT NOT NULL DEFAULT '',
    observed_deployment_id UUID REFERENCES deployments(id) ON DELETE SET NULL,
    executed_by            UUID REFERENCES users(id) ON DELETE SET NULL,
    executed_at            TIMESTAMPTZ,
    completed_at           TIMESTAMPTZ,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS delivery_promotions_project_idx
    ON delivery_promotions (project_id, created_at DESC);
CREATE INDEX IF NOT EXISTS delivery_promotions_target_idx
    ON delivery_promotions (target_environment_id, created_at DESC);
CREATE INDEX IF NOT EXISTS delivery_promotions_source_environment_idx
    ON delivery_promotions (source_environment_id);
CREATE INDEX IF NOT EXISTS delivery_promotions_source_deployment_idx
    ON delivery_promotions (source_deployment_id);
CREATE INDEX IF NOT EXISTS delivery_promotions_current_deployment_idx
    ON delivery_promotions (current_deployment_id);
CREATE INDEX IF NOT EXISTS delivery_promotions_release_idx
    ON delivery_promotions (release_id);
CREATE INDEX IF NOT EXISTS delivery_promotions_build_idx
    ON delivery_promotions (build_id);
CREATE INDEX IF NOT EXISTS delivery_promotions_requested_by_idx
    ON delivery_promotions (requested_by);
CREATE INDEX IF NOT EXISTS delivery_promotions_observed_deployment_idx
    ON delivery_promotions (observed_deployment_id);
CREATE INDEX IF NOT EXISTS delivery_promotions_executed_by_idx
    ON delivery_promotions (executed_by);

CREATE TABLE IF NOT EXISTS delivery_promotion_approvals (
    id            UUID PRIMARY KEY DEFAULT uuidv7(),
    project_id    UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    promotion_id  UUID NOT NULL REFERENCES delivery_promotions(id) ON DELETE CASCADE,
    approver_id   UUID REFERENCES users(id) ON DELETE SET NULL,
    approver_name VARCHAR(255) NOT NULL DEFAULT '',
    approver_role VARCHAR(32) NOT NULL DEFAULT '',
    decision      VARCHAR(16) NOT NULL CHECK (decision IN ('approved', 'rejected')),
    comment       VARCHAR(2000) NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS delivery_promotion_approvals_project_idx
    ON delivery_promotion_approvals (project_id, created_at);
CREATE INDEX IF NOT EXISTS delivery_promotion_approvals_promotion_idx
    ON delivery_promotion_approvals (promotion_id, created_at);
CREATE INDEX IF NOT EXISTS delivery_promotion_approvals_approver_idx
    ON delivery_promotion_approvals (approver_id);
CREATE UNIQUE INDEX IF NOT EXISTS delivery_promotion_approvals_unique_idx
    ON delivery_promotion_approvals (promotion_id, approver_id)
    WHERE approver_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS delivery_promotion_freeze_exceptions (
    id              UUID PRIMARY KEY DEFAULT uuidv7(),
    project_id      UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    promotion_id    UUID NOT NULL REFERENCES delivery_promotions(id) ON DELETE CASCADE,
    window_ids      JSONB NOT NULL DEFAULT '[]'::jsonb
                    CHECK (jsonb_typeof(window_ids) = 'array'),
    reason          VARCHAR(2000) NOT NULL,
    granted_by      UUID REFERENCES users(id) ON DELETE SET NULL,
    granted_by_name VARCHAR(255) NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS delivery_promotion_freeze_exceptions_project_idx
    ON delivery_promotion_freeze_exceptions (project_id, created_at);
CREATE INDEX IF NOT EXISTS delivery_promotion_freeze_exceptions_promotion_idx
    ON delivery_promotion_freeze_exceptions (promotion_id, created_at);
CREATE INDEX IF NOT EXISTS delivery_promotion_freeze_exceptions_granted_by_idx
    ON delivery_promotion_freeze_exceptions (granted_by);

CREATE TABLE IF NOT EXISTS deployment_rollbacks (
    id                     UUID PRIMARY KEY DEFAULT uuidv7(),
    project_id             UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    environment_id         UUID NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    deployment_id          UUID NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
    target_deployment_id   UUID NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
    requested_by           UUID REFERENCES users(id) ON DELETE SET NULL,
    requested_by_name      VARCHAR(255) NOT NULL DEFAULT '',
    reason                 VARCHAR(2000) NOT NULL,
    impact                 JSONB NOT NULL DEFAULT '{}'::jsonb
                           CHECK (jsonb_typeof(impact) = 'object'),
    status                 VARCHAR(24) NOT NULL DEFAULT 'executing'
                           CHECK (status IN ('executing', 'completed', 'failed')),
    outcome                TEXT NOT NULL DEFAULT '',
    observed_deployment_id UUID REFERENCES deployments(id) ON DELETE SET NULL,
    executed_by            UUID REFERENCES users(id) ON DELETE SET NULL,
    executed_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at           TIMESTAMPTZ,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS deployment_rollbacks_project_idx
    ON deployment_rollbacks (project_id, created_at DESC);
CREATE INDEX IF NOT EXISTS deployment_rollbacks_environment_idx
    ON deployment_rollbacks (environment_id, created_at DESC);
CREATE INDEX IF NOT EXISTS deployment_rollbacks_deployment_idx
    ON deployment_rollbacks (deployment_id);
CREATE INDEX IF NOT EXISTS deployment_rollbacks_target_idx
    ON deployment_rollbacks (target_deployment_id);
CREATE INDEX IF NOT EXISTS deployment_rollbacks_requested_by_idx
    ON deployment_rollbacks (requested_by);
CREATE INDEX IF NOT EXISTS deployment_rollbacks_observed_idx
    ON deployment_rollbacks (observed_deployment_id);
CREATE INDEX IF NOT EXISTS deployment_rollbacks_executed_by_idx
    ON deployment_rollbacks (executed_by);
