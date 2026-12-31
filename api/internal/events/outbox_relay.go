package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"spm-platform/api/internal/metrics"
)

const (
	outboxRelayLockKey     int64 = 0x53504d4f55544258 // "SPMOUTBX"
	outboxRelayBatchLimit        = 200
	outboxRetryBase              = time.Second
	outboxRetryCap               = 5 * time.Minute
	outboxUnavailableRetry       = time.Second
)

type outboxRow struct {
	ID          int64
	ProjectID   *string
	Kind        string
	EventType   string
	Subject     string
	Payload     []byte
	Headers     map[string]string
	DedupeKey   string
	Status      string
	Attempts    int
	MaxAttempts int
	AvailableAt time.Time
	LastError   string
}

// Start launches the relay loop. It drains immediately and then on every
// enqueue/retry signal or fallback tick.
func (o *Outbox) Start(ctx context.Context) {
	if o == nil || o.store == nil || o.store.pool == nil {
		return
	}
	go o.run(ctx)
}

func (o *Outbox) run(ctx context.Context) {
	ticker := time.NewTicker(o.interval)
	defer ticker.Stop()
	o.drainWithLock(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-o.notify:
			o.drainWithLock(ctx)
		case <-ticker.C:
			o.drainWithLock(ctx)
		}
	}
}

func (o *Outbox) drainWithLock(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	conn, err := o.store.pool.Acquire(ctx)
	if err != nil {
		return
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, outboxRelayLockKey).Scan(&locked); err != nil || !locked {
		return
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, outboxRelayLockKey)
	}()

	for i := 0; i < outboxRelayBatchLimit; i++ {
		if ctx.Err() != nil {
			return
		}
		more, err := o.relayOnce(ctx, conn)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				log.Printf("outbox relay: %v", err)
			}
			return
		}
		if !more {
			return
		}
	}
}

// relayOnce publishes at most one due row. It returns false when the queue has
// no row ready to process (empty, waiting for retry backoff, or NATS offline).
// It runs its transaction on the connection holding the advisory lock so a
// single-connection pool cannot deadlock.
func (o *Outbox) relayOnce(ctx context.Context, conn *pgxpool.Conn) (bool, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(context.Background())
		}
	}()

	var row outboxRow
	var headerRaw []byte
	err = tx.QueryRow(ctx, `
		SELECT id, project_id::text, kind, event_type, subject, payload, headers,
		       COALESCE(dedupe_key, ''), status, attempts, max_attempts, available_at, last_error
		FROM event_outbox
		WHERE status = 'pending'
		ORDER BY id
		LIMIT 1
		FOR UPDATE SKIP LOCKED`).Scan(
		&row.ID, &row.ProjectID, &row.Kind, &row.EventType, &row.Subject,
		&row.Payload, &headerRaw, &row.DedupeKey, &row.Status, &row.Attempts,
		&row.MaxAttempts, &row.AvailableAt, &row.LastError)
	if errors.Is(err, pgx.ErrNoRows) {
		if commitErr := tx.Commit(ctx); commitErr != nil {
			return false, commitErr
		}
		committed = true
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("select pending row: %w", err)
	}
	row.Headers = map[string]string{}
	if len(headerRaw) > 0 {
		if err := json.Unmarshal(headerRaw, &row.Headers); err != nil {
			row.Headers = map[string]string{}
		}
	}
	now := time.Now().UTC()
	if row.AvailableAt.After(now) {
		if commitErr := tx.Commit(ctx); commitErr != nil {
			return false, commitErr
		}
		committed = true
		return false, nil
	}

	if o.client == nil || !o.client.connected() {
		if _, err := tx.Exec(ctx, `
			UPDATE event_outbox
			SET last_error = 'NATS unavailable', available_at = $2, updated_at = NOW()
			WHERE id = $1`, row.ID, now.Add(outboxUnavailableRetry)); err != nil {
			return false, fmt.Errorf("mark NATS unavailable: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		committed = true
		metrics.Default().ObserveOutboxEvent(row.Kind, "unavailable")
		return false, nil
	}

	resultSeq, deliverErr := o.client.deliverOutbox(ctx, row)
	if deliverErr == nil {
		if _, err := tx.Exec(ctx, `
			UPDATE event_outbox
			SET status = 'published', attempts = attempts + 1, result_sequence = $2,
			    last_error = '', published_at = NOW(), updated_at = NOW()
			WHERE id = $1`, row.ID, resultSeq); err != nil {
			return false, fmt.Errorf("mark published: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		committed = true
		metrics.Default().ObserveOutboxEvent(row.Kind, "published")
		return true, nil
	}
	if errors.Is(deliverErr, ErrNATSUnavailable) || !o.client.connected() {
		if _, err := tx.Exec(ctx, `
			UPDATE event_outbox
			SET last_error = $2, available_at = $3, updated_at = NOW()
			WHERE id = $1`, row.ID, deliverErr.Error(), now.Add(outboxUnavailableRetry)); err != nil {
			return false, fmt.Errorf("mark NATS unavailable: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		committed = true
		metrics.Default().ObserveOutboxEvent(row.Kind, "unavailable")
		return false, nil
	}

	attempts := row.Attempts + 1
	// An optimistic concurrency conflict (expected sequence mismatch) can never
	// succeed on retry; dead-letter it immediately for operator review.
	permanent := errors.Is(deliverErr, ErrConflict)
	if permanent {
		attempts = row.MaxAttempts
	}
	status := "pending"
	availableAt := now.Add(outboxBackoff(attempts))
	var deadAt any
	if permanent || attempts >= row.MaxAttempts {
		status = "dead"
		deadAt = now
		metrics.Default().ObserveOutboxEvent(row.Kind, "dead")
	} else {
		metrics.Default().ObserveOutboxEvent(row.Kind, "retry")
	}
	if _, err := tx.Exec(ctx, `
		UPDATE event_outbox
		SET status = $2, attempts = $3, last_error = $4, available_at = $5,
		    dead_at = $6, updated_at = NOW()
		WHERE id = $1`, row.ID, status, attempts, deliverErr.Error(), availableAt, deadAt); err != nil {
		return false, fmt.Errorf("mark failed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	committed = true
	// A retryable row waits for its backoff to preserve queue order. A dead
	// letter no longer blocks later rows.
	return status == "dead", nil
}

func outboxBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := outboxRetryBase
	for i := 1; i < attempts; i++ {
		delay *= 2
		if delay >= outboxRetryCap {
			return outboxRetryCap
		}
	}
	if delay > outboxRetryCap {
		return outboxRetryCap
	}
	return delay
}

func (c *Client) connected() bool {
	return c != nil && c.conn != nil && c.conn.IsConnected() && !c.conn.IsClosed()
}

func (c *Client) deliverOutbox(ctx context.Context, row outboxRow) (int64, error) {
	if c == nil || c.conn == nil || !c.conn.IsConnected() {
		return 0, ErrNATSUnavailable
	}
	switch row.Kind {
	case OutboxKindEvent:
		msg := nats.NewMsg(row.Subject)
		msg.Data = row.Payload
		for key, value := range row.Headers {
			msg.Header.Set(key, value)
		}
		if msg.Header.Get("Nats-Msg-Id") == "" {
			if row.DedupeKey != "" {
				msg.Header.Set("Nats-Msg-Id", row.DedupeKey)
			} else {
				msg.Header.Set("Nats-Msg-Id", fmt.Sprintf("outbox:%d", row.ID))
			}
		}
		publishCtx := ctx
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			publishCtx, cancel = context.WithTimeout(ctx, publishTimeout)
			defer cancel()
		}
		paf, err := c.js.PublishMsgAsync(msg)
		if err != nil {
			return 0, mapPublishError(err)
		}
		select {
		case ack := <-paf.Ok():
			return int64(ack.Sequence), nil
		case pubErr := <-paf.Err():
			return 0, mapPublishError(pubErr)
		case <-publishCtx.Done():
			if !c.connected() {
				return 0, ErrNATSUnavailable
			}
			return 0, ErrTimeout
		}
	case OutboxKindSSEUpdate:
		if err := c.conn.Publish(row.Subject, row.Payload); err != nil {
			if !c.conn.IsConnected() {
				return 0, ErrNATSUnavailable
			}
			return 0, fmt.Errorf("events: publish outbox update: %w", err)
		}
		if err := c.conn.FlushTimeout(2 * time.Second); err != nil {
			if !c.conn.IsConnected() {
				return 0, ErrNATSUnavailable
			}
			return 0, fmt.Errorf("events: flush outbox update: %w", err)
		}
		return 0, nil
	default:
		return 0, fmt.Errorf("events: unsupported outbox kind %q", row.Kind)
	}
}
