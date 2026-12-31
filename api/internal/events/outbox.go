package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"spm-platform/api/internal/metrics"
	"spm-platform/api/internal/models"
)

const (
	// OutboxKindEvent is a domain event destined for the JetStream stream.
	OutboxKindEvent = "event"
	// OutboxKindSSEUpdate is an SSE patch destined for core NATS fan-out.
	OutboxKindSSEUpdate = "sse_update"

	// DefaultMaxAttempts is the number of delivery failures before a row
	// becomes a dead letter requiring an operator retry.
	DefaultMaxAttempts = 10
)

// ErrNATSUnavailable reports that NATS is currently disconnected. The outbox
// relay treats this as a transient outage and does not consume an attempt, so a
// long NATS restart never dead-letters durable rows.
var ErrNATSUnavailable = errors.New("events: NATS unavailable")

// OutboxEntry is the administrative projection of one outbox row. Payload
// bytes are deliberately excluded from the JSON contract.
type OutboxEntry struct {
	ID             int64      `json:"id"`
	ProjectID      *uuid.UUID `json:"project_id,omitempty"`
	Kind           string     `json:"kind"`
	EventType      string     `json:"event_type"`
	Subject        string     `json:"subject"`
	DedupeKey      string     `json:"dedupe_key,omitempty"`
	ResultSequence *int64     `json:"result_sequence,omitempty"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	MaxAttempts    int        `json:"max_attempts"`
	AvailableAt    time.Time  `json:"available_at"`
	LastError      string     `json:"last_error,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	PublishedAt    *time.Time `json:"published_at,omitempty"`
	DeadAt         *time.Time `json:"dead_at,omitempty"`
	PayloadSize    int        `json:"payload_size"`
}

// OutboxInsert is a row to enqueue. DedupeKey is optional; when set a duplicate
// key returns 0 with no error so callers can replay idempotently.
type OutboxInsert struct {
	ProjectID   *uuid.UUID
	Kind        string
	EventType   string
	Subject     string
	Payload     []byte
	Headers     map[string]string
	DedupeKey   string
	MaxAttempts int
}

// OutboxFilter bounds the administrative list query.
type OutboxFilter struct {
	Status    string
	Kind      string
	ProjectID *uuid.UUID
	BeforeID  int64
	Limit     int
}

type outboxQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// OutboxStore persists durable events and SSE updates in PostgreSQL.
type OutboxStore struct {
	pool *pgxpool.Pool
}

// NewOutboxStore creates a store backed by pool.
func NewOutboxStore(pool *pgxpool.Pool) *OutboxStore {
	return &OutboxStore{pool: pool}
}

// Enqueue inserts a row using tx when supplied, otherwise the pool.
func (s *OutboxStore) Enqueue(ctx context.Context, tx pgx.Tx, in OutboxInsert) (int64, error) {
	if s == nil || s.pool == nil {
		return 0, errors.New("events: outbox store is not configured")
	}
	if tx != nil {
		return enqueueOutboxRow(ctx, tx, in)
	}
	return enqueueOutboxRow(ctx, s.pool, in)
}

func enqueueOutboxRow(ctx context.Context, q outboxQuerier, in OutboxInsert) (int64, error) {
	if in.Kind != OutboxKindEvent && in.Kind != OutboxKindSSEUpdate {
		return 0, fmt.Errorf("events: invalid outbox kind %q", in.Kind)
	}
	maxAttempts := in.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	if maxAttempts > 100 {
		maxAttempts = 100
	}
	headers := in.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	headerJSON, err := json.Marshal(headers)
	if err != nil {
		return 0, fmt.Errorf("events: marshal outbox headers: %w", err)
	}
	var projectID any
	if in.ProjectID != nil && *in.ProjectID != uuid.Nil {
		projectID = *in.ProjectID
	}
	const query = `
		INSERT INTO event_outbox
			(project_id, kind, event_type, subject, payload, headers, dedupe_key, max_attempts)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, NULLIF($7, ''), $8)
		ON CONFLICT (dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING
		RETURNING id`
	var id int64
	err = q.QueryRow(ctx, query, projectID, in.Kind, in.EventType, in.Subject,
		in.Payload, headerJSON, in.DedupeKey, maxAttempts).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("events: enqueue outbox row: %w", err)
	}
	metrics.Default().ObserveOutboxEvent(in.Kind, "enqueued")
	return id, nil
}

// List returns outbox rows newest first for the operator DLQ surface.
func (s *OutboxStore) List(ctx context.Context, filter OutboxFilter) ([]OutboxEntry, error) {
	if s == nil || s.pool == nil {
		return []OutboxEntry{}, nil
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var projectArg any
	if filter.ProjectID != nil && *filter.ProjectID != uuid.Nil {
		projectArg = *filter.ProjectID
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id::text, kind, event_type, subject, COALESCE(dedupe_key, ''),
		       result_sequence, status, attempts, max_attempts, available_at, last_error,
		       created_at, updated_at, published_at, dead_at, octet_length(payload)
		FROM event_outbox
		WHERE ($1 = '' OR status = $1)
		  AND ($2 = '' OR kind = $2)
		  AND ($3::uuid IS NULL OR project_id = $3)
		  AND ($4::bigint = 0 OR id < $4)
		ORDER BY id DESC
		LIMIT $5`, filter.Status, filter.Kind, projectArg, filter.BeforeID, limit)
	if err != nil {
		return nil, fmt.Errorf("events: list outbox: %w", err)
	}
	defer rows.Close()
	entries := make([]OutboxEntry, 0, limit)
	for rows.Next() {
		var entry OutboxEntry
		var projectText *string
		if err := rows.Scan(&entry.ID, &projectText, &entry.Kind, &entry.EventType,
			&entry.Subject, &entry.DedupeKey, &entry.ResultSequence, &entry.Status,
			&entry.Attempts, &entry.MaxAttempts, &entry.AvailableAt, &entry.LastError,
			&entry.CreatedAt, &entry.UpdatedAt, &entry.PublishedAt, &entry.DeadAt,
			&entry.PayloadSize); err != nil {
			return nil, fmt.Errorf("events: scan outbox row: %w", err)
		}
		if projectText != nil {
			if id, parseErr := uuid.Parse(*projectText); parseErr == nil {
				entry.ProjectID = &id
			}
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("events: read outbox rows: %w", err)
	}
	return entries, nil
}

// Get returns one outbox row or pgx.ErrNoRows.
func (s *OutboxStore) Get(ctx context.Context, id int64) (OutboxEntry, error) {
	if s == nil || s.pool == nil {
		return OutboxEntry{}, pgx.ErrNoRows
	}
	var entry OutboxEntry
	var projectText *string
	err := s.pool.QueryRow(ctx, `
		SELECT id, project_id::text, kind, event_type, subject, COALESCE(dedupe_key, ''),
		       result_sequence, status, attempts, max_attempts, available_at, last_error,
		       created_at, updated_at, published_at, dead_at, octet_length(payload)
		FROM event_outbox WHERE id = $1`, id).Scan(
		&entry.ID, &projectText, &entry.Kind, &entry.EventType, &entry.Subject,
		&entry.DedupeKey, &entry.ResultSequence, &entry.Status, &entry.Attempts,
		&entry.MaxAttempts, &entry.AvailableAt, &entry.LastError, &entry.CreatedAt,
		&entry.UpdatedAt, &entry.PublishedAt, &entry.DeadAt, &entry.PayloadSize)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return OutboxEntry{}, pgx.ErrNoRows
		}
		return OutboxEntry{}, fmt.Errorf("events: get outbox row: %w", err)
	}
	if projectText != nil {
		if parsed, parseErr := uuid.Parse(*projectText); parseErr == nil {
			entry.ProjectID = &parsed
		}
	}
	return entry, nil
}

// RetryDead resets one dead letter to pending with a fresh attempt budget.
func (s *OutboxStore) RetryDead(ctx context.Context, id int64) (bool, error) {
	if s == nil || s.pool == nil {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE event_outbox
		SET status = 'pending', attempts = 0, available_at = NOW(),
		    last_error = '', dead_at = NULL, updated_at = NOW()
		WHERE id = $1 AND status = 'dead'`, id)
	if err != nil {
		return false, fmt.Errorf("events: retry dead outbox row: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// Counts returns current pending and dead row counts for metrics.
func (s *OutboxStore) Counts(ctx context.Context) (pending, dead int64) {
	if s == nil || s.pool == nil {
		return 0, 0
	}
	_ = s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE status = 'pending'),
		       COUNT(*) FILTER (WHERE status = 'dead')
		FROM event_outbox`).Scan(&pending, &dead)
	return pending, dead
}

// Outbox owns the durable queue, relay loop and wake-up signal for a Client.
type Outbox struct {
	store    *OutboxStore
	client   *Client
	notify   chan struct{}
	interval time.Duration
}

// NewOutbox creates an outbox relay for pool and client.
func NewOutbox(pool *pgxpool.Pool, client *Client) *Outbox {
	return &Outbox{
		store:    NewOutboxStore(pool),
		client:   client,
		notify:   make(chan struct{}, 1),
		interval: time.Second,
	}
}

// Store exposes the persistence operations for the admin handler and worker.
func (o *Outbox) Store() *OutboxStore {
	if o == nil {
		return nil
	}
	return o.store
}

// Notify wakes the relay immediately after a durable row commits.
func (o *Outbox) Notify() {
	if o == nil || o.notify == nil {
		return
	}
	select {
	case o.notify <- struct{}{}:
	default:
	}
}

func (o *Outbox) enqueueEvent(ctx context.Context, envelope models.EventEnvelope, expectedSeq int64) error {
	body, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("events: failed to marshal envelope: %w", err)
	}
	aggregateType := aggregateTypeFromEventType(envelope.EventType)
	subject := fmt.Sprintf("spm.events.%s.%s", aggregateType, envelope.AggregateID.String())
	headers := map[string]string{}
	if envelope.EventType != "" {
		headers["Spm-Event-Type"] = envelope.EventType
	}
	if expectedSeq > 0 {
		headers[nats.ExpectedLastSubjSeqHdr] = fmt.Sprintf("%d", expectedSeq)
	}
	projectID := envelope.AggregateID
	_, err = o.store.Enqueue(ctx, nil, OutboxInsert{
		ProjectID: &projectID,
		Kind:      OutboxKindEvent,
		EventType: envelope.EventType,
		Subject:   subject,
		Payload:   body,
		Headers:   headers,
	})
	if err != nil {
		return err
	}
	o.Notify()
	return nil
}

// EnqueueSSEUpdateTx writes the durable SSE patch row and its outbox entry in
// the worker transaction. It returns true when a new row was queued.
func (o *Outbox) EnqueueSSEUpdateTx(ctx context.Context, tx pgx.Tx, update Update) (bool, error) {
	if o == nil || o.store == nil || o.store.pool == nil {
		return false, errors.New("events: outbox is not configured")
	}
	if update.ProjectID == uuid.Nil || update.EventType == "" || update.ID <= 0 {
		return false, errors.New("events: invalid SSE update")
	}
	if update.Patch == nil {
		update.Patch = json.RawMessage("[]")
	}
	if update.OccurredAt.IsZero() {
		update.OccurredAt = time.Now().UTC()
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO sse_updates (project_id, sequence_id, event_type, patch, occurred_at)
		VALUES ($1, $2, $3, $4::jsonb, $5)
		ON CONFLICT (project_id, sequence_id) DO NOTHING`,
		update.ProjectID, update.ID, update.EventType, string(update.Patch), update.OccurredAt)
	if err != nil {
		return false, fmt.Errorf("events: insert sse update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	body, err := json.Marshal(update)
	if err != nil {
		return false, fmt.Errorf("events: marshal sse update: %w", err)
	}
	subject := fmt.Sprintf("ui.updates.project.%s.%s", update.ProjectID.String(), update.EventType)
	projectID := update.ProjectID
	id, err := o.store.Enqueue(ctx, tx, OutboxInsert{
		ProjectID: &projectID,
		Kind:      OutboxKindSSEUpdate,
		EventType: update.EventType,
		Subject:   subject,
		Payload:   body,
		DedupeKey: fmt.Sprintf("sse:%s:%d", projectID.String(), update.ID),
	})
	if err != nil {
		return false, err
	}
	return id > 0, nil
}
