-- Migration: 032_review_workflow
-- COD-04: review teams, first-class reviewer assignments, suggestion text on
-- inline review comments and team reviewer requests. Expand-only: existing
-- pull requests and review comments keep their data; existing requested
-- reviewer logins are backfilled into assignment rows idempotently.

ALTER TABLE pull_requests
    ADD COLUMN IF NOT EXISTS requested_reviewer_teams JSONB NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE pr_review_comments
    ADD COLUMN IF NOT EXISTS suggestion TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS review_teams (
    id          UUID PRIMARY KEY DEFAULT uuidv7(),
    project_id  UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name        VARCHAR(100) NOT NULL,
    slug        VARCHAR(100) NOT NULL,
    description VARCHAR(500) NOT NULL DEFAULT '',
    created_by  UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (project_id, slug)
);

CREATE INDEX IF NOT EXISTS review_teams_project_idx
    ON review_teams (project_id);

CREATE INDEX IF NOT EXISTS review_teams_created_by_idx
    ON review_teams (created_by);

CREATE TABLE IF NOT EXISTS review_team_members (
    team_id    UUID NOT NULL REFERENCES review_teams(id) ON DELETE CASCADE,
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    added_by   UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (team_id, user_id)
);

CREATE INDEX IF NOT EXISTS review_team_members_user_idx
    ON review_team_members (user_id);

CREATE INDEX IF NOT EXISTS review_team_members_added_by_idx
    ON review_team_members (added_by);

CREATE TABLE IF NOT EXISTS pr_review_assignments (
    id              UUID PRIMARY KEY DEFAULT uuidv7(),
    pull_request_id UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    reviewer_id     UUID REFERENCES users(id) ON DELETE SET NULL,
    reviewer        VARCHAR(255) NOT NULL DEFAULT '',
    reviewer_name   VARCHAR(255) NOT NULL DEFAULT '',
    team_id         UUID REFERENCES review_teams(id) ON DELETE SET NULL,
    team_name       VARCHAR(255) NOT NULL DEFAULT '',
    assigned_by     UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS pr_review_assignments_pull_request_idx
    ON pr_review_assignments (pull_request_id);

CREATE INDEX IF NOT EXISTS pr_review_assignments_reviewer_idx
    ON pr_review_assignments (reviewer_id);

CREATE INDEX IF NOT EXISTS pr_review_assignments_team_idx
    ON pr_review_assignments (team_id);

CREATE INDEX IF NOT EXISTS pr_review_assignments_assigned_by_idx
    ON pr_review_assignments (assigned_by);

CREATE UNIQUE INDEX IF NOT EXISTS pr_review_assignments_user_unique
    ON pr_review_assignments (pull_request_id, lower(reviewer))
    WHERE team_name = '';

CREATE UNIQUE INDEX IF NOT EXISTS pr_review_assignments_team_unique
    ON pr_review_assignments (pull_request_id, lower(team_name))
    WHERE team_name <> '';

INSERT INTO pr_review_assignments (
    pull_request_id, reviewer_id, reviewer, reviewer_name, assigned_by, created_at
)
SELECT
    p.id,
    u.id,
    TRIM(item.login),
    COALESCE(NULLIF(u.display_name, ''), TRIM(item.login)),
    NULL,
    p.created_at
FROM pull_requests p
CROSS JOIN LATERAL jsonb_array_elements_text(
    CASE WHEN jsonb_typeof(p.requested_reviewers) = 'array'
         THEN p.requested_reviewers
         ELSE '[]'::jsonb END
) AS item(login)
LEFT JOIN users u ON lower(u.username) = lower(TRIM(item.login))
WHERE TRIM(item.login) <> ''
ON CONFLICT DO NOTHING;
