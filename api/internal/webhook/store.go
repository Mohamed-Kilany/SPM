package webhook

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store implements the exactly-once webhook delivery state machine.
type Store struct {
	pool *pgxpool.Pool
}

// Delivery is the administrative projection of one webhook delivery attempt.
type Delivery struct {
	Source        string     `json:"source"`
	DeliveryID    string     `json:"delivery_id"`
	EventID       string     `json:"event_id,omitempty"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	ReceivedAt    time.Time  `json:"received_at"`
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	Error         string     `json:"error,omitempty"`
	Retryable     bool       `json:"retryable"`
}

// NewStore creates a webhook delivery store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Claim tries to take ownership of a delivery. It returns false when the
// delivery was already completed or is a dead letter. Failed deliveries and
// stale processing claims may be retried.
func (s *Store) Claim(ctx context.Context, source, deliveryID string) (bool, error) {
	return s.ClaimEvent(ctx, source, deliveryID, "")
}

// ClaimEvent is Claim with the provider's event identity recorded for audit
// visibility. The delivery id remains the idempotency key.
func (s *Store) ClaimEvent(ctx context.Context, source, deliveryID, eventID string) (bool, error) {
	if s == nil || s.pool == nil {
		return true, nil
	}
	const insert = `
		INSERT INTO webhook_deliveries
			(source, delivery_id, status, received_at, attempts, last_attempt_at, event_id)
		VALUES ($1, $2, 'processing', NOW(), 1, NOW(), NULLIF($3, ''))
		ON CONFLICT (source, delivery_id) DO NOTHING`
	tag, err := s.pool.Exec(ctx, insert, source, deliveryID, eventID)
	if err != nil {
		return false, fmt.Errorf("webhook: claim delivery: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}

	const reclaim = `
		UPDATE webhook_deliveries
		SET status = 'processing', received_at = NOW(), completed_at = NULL, error = NULL,
			attempts = attempts + 1, last_attempt_at = NOW(),
			event_id = COALESCE(NULLIF($3, ''), event_id)
		WHERE source = $1 AND delivery_id = $2
		  AND (status = 'failed' OR (status = 'processing' AND received_at < $4))
		RETURNING delivery_id`
	var id string
	err = s.pool.QueryRow(ctx, reclaim, source, deliveryID, eventID, time.Now().Add(-5*time.Minute)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("webhook: reclaim delivery: %w", err)
	}
	return true, nil
}

// Complete marks a delivery as successfully handled.
func (s *Store) Complete(ctx context.Context, source, deliveryID string) error {
	if s == nil || s.pool == nil {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE webhook_deliveries
		SET status = 'completed', completed_at = NOW(), error = NULL
		WHERE source = $1 AND delivery_id = $2`, source, deliveryID)
	return err
}

// Release marks a delivery failed and retryable until it exhausts the attempt
// budget, at which point it becomes a dead letter that requires an explicit
// administrator requeue.
func (s *Store) Release(ctx context.Context, source, deliveryID string, cause error) error {
	if s == nil || s.pool == nil {
		return nil
	}
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE webhook_deliveries
		SET status = CASE WHEN attempts >= $4 THEN 'dead' ELSE 'failed' END,
			error = $3, last_attempt_at = NOW()
		WHERE source = $1 AND delivery_id = $2`, source, deliveryID, message, maxWebhookAttempts)
	return err
}

// List returns deliveries newest first for the admin visibility endpoint. The
// before/beforeID pair is the composite keyset cursor so deliveries that share
// a timestamp are never skipped.
func (s *Store) List(ctx context.Context, source, status string, before *time.Time, beforeID string, limit int) ([]Delivery, error) {
	if s == nil || s.pool == nil {
		return []Delivery{}, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT source, delivery_id, COALESCE(event_id, ''), status, attempts, received_at,
		       completed_at, last_attempt_at, COALESCE(error, '')
		FROM webhook_deliveries
		WHERE ($1 = '' OR source = $1)
		  AND ($2 = '' OR status = $2)
		  AND ($3::timestamptz IS NULL OR (received_at, delivery_id) < ($3, $4))
		ORDER BY received_at DESC, delivery_id DESC
		LIMIT $5`, source, status, before, beforeID, limit)
	if err != nil {
		return nil, fmt.Errorf("webhook: list deliveries: %w", err)
	}
	defer rows.Close()

	deliveries := make([]Delivery, 0, limit)
	for rows.Next() {
		var delivery Delivery
		if err := rows.Scan(&delivery.Source, &delivery.DeliveryID, &delivery.EventID,
			&delivery.Status, &delivery.Attempts, &delivery.ReceivedAt,
			&delivery.CompletedAt, &delivery.LastAttemptAt, &delivery.Error); err != nil {
			return nil, fmt.Errorf("webhook: scan delivery: %w", err)
		}
		delivery.Retryable = delivery.Status == "failed" || delivery.Status == "dead"
		deliveries = append(deliveries, delivery)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("webhook: read deliveries: %w", err)
	}
	return deliveries, nil
}

// Get returns one delivery or pgx.ErrNoRows.
func (s *Store) Get(ctx context.Context, source, deliveryID string) (Delivery, error) {
	if s == nil || s.pool == nil {
		return Delivery{}, pgx.ErrNoRows
	}
	var delivery Delivery
	err := s.pool.QueryRow(ctx, `
		SELECT source, delivery_id, COALESCE(event_id, ''), status, attempts, received_at,
		       completed_at, last_attempt_at, COALESCE(error, '')
		FROM webhook_deliveries
		WHERE source = $1 AND delivery_id = $2`, source, deliveryID).
		Scan(&delivery.Source, &delivery.DeliveryID, &delivery.EventID,
			&delivery.Status, &delivery.Attempts, &delivery.ReceivedAt,
			&delivery.CompletedAt, &delivery.LastAttemptAt, &delivery.Error)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Delivery{}, pgx.ErrNoRows
		}
		return Delivery{}, fmt.Errorf("webhook: get delivery: %w", err)
	}
	delivery.Retryable = delivery.Status == "failed" || delivery.Status == "dead"
	return delivery, nil
}

// Requeue resets the attempt budget for a failed or dead delivery so the
// provider's next redelivery can reclaim it.
func (s *Store) Requeue(ctx context.Context, source, deliveryID string) (bool, error) {
	if s == nil || s.pool == nil {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE webhook_deliveries
		SET status = 'failed', attempts = 0
		WHERE source = $1 AND delivery_id = $2 AND status IN ('failed', 'dead')`,
		source, deliveryID)
	if err != nil {
		return false, fmt.Errorf("webhook: requeue delivery: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
