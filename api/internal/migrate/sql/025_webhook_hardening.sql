-- Migration: 025_webhook_hardening
-- Webhook secret rotation, delivery attempt accounting and dead-letter state.
--
-- Repository tokens rotate with an overlap window: the previous token stays
-- valid until webhook_token_previous_expires_at so a provider can be updated
-- without dropping deliveries. Delivery attempts are counted so repeated
-- failures become a dead letter that an administrator must requeue explicitly.

ALTER TABLE git_repositories
    ADD COLUMN IF NOT EXISTS webhook_token_previous VARCHAR(255),
    ADD COLUMN IF NOT EXISTS webhook_token_previous_expires_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS git_repositories_webhook_token_previous_idx
    ON git_repositories (webhook_token_previous)
    WHERE webhook_token_previous IS NOT NULL;

ALTER TABLE webhook_deliveries
    DROP CONSTRAINT IF EXISTS webhook_deliveries_status_check;

ALTER TABLE webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_status_check
    CHECK (status IN ('processing', 'completed', 'failed', 'dead'));

ALTER TABLE webhook_deliveries
    ADD COLUMN IF NOT EXISTS attempts INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS last_attempt_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS event_id VARCHAR(255);

CREATE INDEX IF NOT EXISTS webhook_deliveries_status_idx
    ON webhook_deliveries (status, received_at DESC);
