-- Migration: 030_pr_reviews
-- GOV-03: reviewer identity, anti-self-approval, stale approvals, review threads
-- and merge policy truth. Reviews are first-class rows tied to a reviewer and
-- commit SHA; provider reviews are synchronized into the same table. Expand-
-- only: existing tables and rows are preserved.

ALTER TABLE pull_requests
    ADD COLUMN IF NOT EXISTS author_id UUID REFERENCES users(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS pull_requests_author_id_idx
    ON pull_requests (author_id);

CREATE TABLE IF NOT EXISTS pr_reviews (
    id               UUID PRIMARY KEY DEFAULT uuidv7(),
    pull_request_id  UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    reviewer_id      UUID REFERENCES users(id) ON DELETE SET NULL,
    reviewer         VARCHAR(255) NOT NULL DEFAULT '',
    reviewer_name    VARCHAR(255) NOT NULL DEFAULT '',
    provider         VARCHAR(32) NOT NULL DEFAULT 'spm',
    provider_id      BIGINT,
    state            VARCHAR(24) NOT NULL DEFAULT 'commented'
                     CHECK (state IN ('approved', 'changes_requested', 'commented', 'dismissed')),
    body             TEXT NOT NULL DEFAULT '',
    commit_sha       VARCHAR(64) NOT NULL DEFAULT '',
    stale            BOOLEAN NOT NULL DEFAULT FALSE,
    dismissed_by     UUID REFERENCES users(id) ON DELETE SET NULL,
    dismissed_at     TIMESTAMPTZ,
    dismissal_reason TEXT NOT NULL DEFAULT '',
    submitted_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS pr_reviews_pull_request_idx
    ON pr_reviews (pull_request_id, submitted_at DESC);

CREATE INDEX IF NOT EXISTS pr_reviews_reviewer_idx
    ON pr_reviews (reviewer_id);

CREATE INDEX IF NOT EXISTS pr_reviews_dismissed_by_idx
    ON pr_reviews (dismissed_by);

CREATE UNIQUE INDEX IF NOT EXISTS pr_reviews_provider_unique
    ON pr_reviews (pull_request_id, provider, provider_id)
    WHERE provider_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS pr_review_threads (
    id              UUID PRIMARY KEY DEFAULT uuidv7(),
    pull_request_id UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    path            VARCHAR(1024) NOT NULL DEFAULT '',
    line            INT NOT NULL DEFAULT 0 CHECK (line >= 0),
    commit_sha      VARCHAR(64) NOT NULL DEFAULT '',
    resolved        BOOLEAN NOT NULL DEFAULT FALSE,
    resolved_by     UUID REFERENCES users(id) ON DELETE SET NULL,
    resolved_at     TIMESTAMPTZ,
    created_by      UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS pr_review_threads_pull_request_idx
    ON pr_review_threads (pull_request_id, resolved, created_at);

CREATE INDEX IF NOT EXISTS pr_review_threads_resolved_by_idx
    ON pr_review_threads (resolved_by);

CREATE INDEX IF NOT EXISTS pr_review_threads_created_by_idx
    ON pr_review_threads (created_by);

CREATE TABLE IF NOT EXISTS pr_review_comments (
    id              UUID PRIMARY KEY DEFAULT uuidv7(),
    thread_id       UUID NOT NULL REFERENCES pr_review_threads(id) ON DELETE CASCADE,
    pull_request_id UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    review_id       UUID REFERENCES pr_reviews(id) ON DELETE SET NULL,
    author_id       UUID REFERENCES users(id) ON DELETE SET NULL,
    author          VARCHAR(255) NOT NULL DEFAULT '',
    author_name     VARCHAR(255) NOT NULL DEFAULT '',
    body            TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS pr_review_comments_thread_idx
    ON pr_review_comments (thread_id, created_at);

CREATE INDEX IF NOT EXISTS pr_review_comments_pull_request_idx
    ON pr_review_comments (pull_request_id, created_at);

CREATE INDEX IF NOT EXISTS pr_review_comments_review_idx
    ON pr_review_comments (review_id);

CREATE INDEX IF NOT EXISTS pr_review_comments_author_idx
    ON pr_review_comments (author_id);
