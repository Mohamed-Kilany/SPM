-- Rollback companion for 034_delivery_dora_outbox (never embedded).
DROP TABLE IF EXISTS sse_updates;
DROP INDEX IF EXISTS event_outbox_dedupe_idx;
DROP INDEX IF EXISTS event_outbox_project_idx;
DROP INDEX IF EXISTS event_outbox_pending_idx;
DROP TABLE IF EXISTS event_outbox;
