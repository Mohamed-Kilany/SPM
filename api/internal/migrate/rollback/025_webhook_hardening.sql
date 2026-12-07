-- Rollback companion for 025_webhook_hardening.
UPDATE webhook_deliveries SET status = 'failed' WHERE status = 'dead';
ALTER TABLE webhook_deliveries DROP CONSTRAINT IF EXISTS webhook_deliveries_status_check;
ALTER TABLE webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_status_check
    CHECK (status IN ('processing', 'completed', 'failed'));
DROP INDEX IF EXISTS webhook_deliveries_status_idx;
ALTER TABLE webhook_deliveries DROP COLUMN IF EXISTS event_id;
ALTER TABLE webhook_deliveries DROP COLUMN IF EXISTS last_attempt_at;
ALTER TABLE webhook_deliveries DROP COLUMN IF EXISTS attempts;
DROP INDEX IF EXISTS git_repositories_webhook_token_previous_idx;
ALTER TABLE git_repositories DROP COLUMN IF EXISTS webhook_token_previous_expires_at;
ALTER TABLE git_repositories DROP COLUMN IF EXISTS webhook_token_previous;
