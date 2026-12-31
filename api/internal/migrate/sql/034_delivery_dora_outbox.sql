-- Migration: 034_delivery_dora_outbox
-- DEL-04: transactional event outbox with dead-letter state and the durable SSE
-- update log used for ordered, deduplicated reconnect replay.
-- Expand-only. Event writing remains provider/domain local; the relay is the
-- only writer that moves outbox rows to NATS.

CREATE TABLE IF NOT EXISTS event_outbox (
    id            BIGSERIAL PRIMARY KEY,
    project_id    UUID,
    kind          VARCHAR(24) NOT NULL DEFAULT 'event'
                  CHECK (kind IN ('event', 'sse_update')),
    event_type    VARCHAR(255) NOT NULL,
    subject       VARCHAR(512) NOT NULL DEFAULT '',
    payload       BYTEA NOT NULL,
    headers       JSONB NOT NULL DEFAULT '{}'::jsonb
                  CHECK (jsonb_typeof(headers) = 'object'),
    result_sequence BIGINT,
    dedupe_key    VARCHAR(255),
    status        VARCHAR(16) NOT NULL DEFAULT 'pending'
                  CHECK (status IN ('pending', 'published', 'dead')),
    attempts      INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    max_attempts  INTEGER NOT NULL DEFAULT 10 CHECK (max_attempts BETWEEN 1 AND 100),
    available_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_error    TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    published_at  TIMESTAMPTZ,
    dead_at       TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS event_outbox_pending_idx
    ON event_outbox (status, available_at, id);
CREATE INDEX IF NOT EXISTS event_outbox_project_idx
    ON event_outbox (project_id, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS event_outbox_dedupe_idx
    ON event_outbox (dedupe_key)
    WHERE dedupe_key IS NOT NULL;

CREATE TABLE IF NOT EXISTS sse_updates (
    project_id   UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    sequence_id  BIGINT NOT NULL CHECK (sequence_id > 0),
    event_type   VARCHAR(255) NOT NULL,
    patch        JSONB NOT NULL DEFAULT '[]'::jsonb
                 CHECK (jsonb_typeof(patch) = 'array'),
    occurred_at  TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (project_id, sequence_id)
);
