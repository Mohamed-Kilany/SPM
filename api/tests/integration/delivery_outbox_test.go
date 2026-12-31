//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/events"
	"spm-platform/api/internal/models"
)

// isolatedOutboxPool creates a private schema whose event_outbox table is not
// visible to the API process's relay. The test can therefore drive its own
// offline-then-reconnected relay deterministically while still using the real
// PostgreSQL, NATS JetStream stream and worker.
func isolatedOutboxPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	base, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	t.Cleanup(base.Close)
	_, err = base.Exec(ctx, `DROP SCHEMA IF EXISTS outbox_test CASCADE`)
	require.NoError(t, err)
	_, err = base.Exec(ctx, `CREATE SCHEMA outbox_test`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), `DROP SCHEMA IF EXISTS outbox_test CASCADE`)
	})
	_, err = base.Exec(ctx, `CREATE TABLE outbox_test.event_outbox (LIKE public.event_outbox INCLUDING ALL)`)
	require.NoError(t, err)
	_, err = base.Exec(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS outbox_test_dedupe_idx
		ON outbox_test.event_outbox (dedupe_key) WHERE dedupe_key IS NOT NULL`)
	require.NoError(t, err)
	config, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	config.ConnConfig.RuntimeParams["search_path"] = "outbox_test"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func TestEventOutbox_ReplaysDurableEventsAfterNATSOutage(t *testing.T) {
	skipIfNoStack(t)
	pool := isolatedOutboxPool(t)
	ctx := context.Background()
	natsURL := os.Getenv("NATS_URL")

	downClient, err := events.New(natsURL, 1)
	require.NoError(t, err)
	outboxDown := downClient.EnableOutbox(pool)
	downClient.Close()
	require.Eventually(t, func() bool {
		conn := downClient.Conn()
		return conn == nil || conn.IsClosed() || !conn.IsConnected()
	}, 5*time.Second, 25*time.Millisecond, "publisher connection should close before publishing")

	projectID := uuid.New()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM event_outbox WHERE project_id=$1`, projectID)
	})

	envelopes := []models.EventEnvelope{
		{
			EventType:   "ticket.created",
			AggregateID: projectID,
			Payload:     json.RawMessage(`{"id":"00000000-0000-0000-0000-000000000001","title":"first"}`),
			CreatedAt:   time.Now().UTC(),
		},
		{
			EventType:   "ticket.updated",
			AggregateID: projectID,
			Payload:     json.RawMessage(`{"id":"00000000-0000-0000-0000-000000000001","title":"second"}`),
			CreatedAt:   time.Now().UTC(),
		},
	}
	for _, envelope := range envelopes {
		seq, publishErr := downClient.Publish(ctx, envelope, 0)
		require.NoError(t, publishErr)
		assert.Zero(t, seq, "offline enqueue returns before NATS assigns a stream sequence")
	}

	// While the publisher connection is closed the relay cannot deliver, but it
	// must keep the rows pending without consuming their attempt budget.
	downCtx, stopDown := context.WithCancel(ctx)
	outboxDown.Start(downCtx)
	require.Eventually(t, func() bool {
		return countDeliveryRows(t, pool,
			`SELECT COUNT(*) FROM event_outbox WHERE project_id=$1 AND status='pending' AND last_error LIKE 'NATS unavailable%'`,
			projectID) >= 1
	}, 5*time.Second, 50*time.Millisecond, "relay should observe NATS as unavailable and keep rows pending")
	stopDown()
	assert.Equal(t, 2, countDeliveryRows(t, pool,
		`SELECT COUNT(*) FROM event_outbox WHERE project_id=$1 AND attempts=0 AND status='pending'`, projectID),
		"unavailable NATS must not consume outbox attempts")

	// A fresh NATS client acts like the reconnected/restarted publisher. Reset
	// available_at so the replay does not wait for the outage backoff window.
	_, err = pool.Exec(ctx, `UPDATE event_outbox SET available_at=NOW() - interval '1 second' WHERE project_id=$1`, projectID)
	require.NoError(t, err)

	upClient, err := events.New(natsURL, 1)
	require.NoError(t, err)
	t.Cleanup(upClient.Close)
	upCtx, stopUp := context.WithCancel(ctx)
	defer stopUp()
	events.NewOutbox(pool, upClient).Start(upCtx)

	var entries []events.OutboxEntry
	require.Eventually(t, func() bool {
		entries = entries[:0]
		rows, queryErr := pool.Query(ctx, `
			SELECT id, status, attempts, result_sequence, last_error
			FROM event_outbox WHERE project_id=$1 ORDER BY id`, projectID)
		if queryErr != nil {
			return false
		}
		defer rows.Close()
		for rows.Next() {
			var entry events.OutboxEntry
			var lastError string
			if scanErr := rows.Scan(&entry.ID, &entry.Status, &entry.Attempts, &entry.ResultSequence, &lastError); scanErr != nil {
				return false
			}
			entry.LastError = lastError
			entries = append(entries, entry)
		}
		return len(entries) == 2 && entries[0].Status == "published" && entries[1].Status == "published"
	}, 10*time.Second, 50*time.Millisecond, "reconnected relay should publish both durable events")

	require.Len(t, entries, 2)
	require.NotNil(t, entries[0].ResultSequence)
	require.NotNil(t, entries[1].ResultSequence)
	assert.Greater(t, *entries[1].ResultSequence, *entries[0].ResultSequence,
		"replay must preserve outbox order")
	assert.Equal(t, 1, entries[0].Attempts)
	assert.Equal(t, 1, entries[1].Attempts)

	js := upClient.JetStream()
	for i, envelope := range envelopes {
		msg, getErr := js.GetMsg("SPM_EVENTS", uint64(*entries[i].ResultSequence))
		require.NoError(t, getErr)
		var replayed models.EventEnvelope
		require.NoError(t, json.Unmarshal(msg.Data, &replayed))
		assert.Equal(t, envelope.EventType, replayed.EventType)
		assert.Equal(t, projectID, replayed.AggregateID)
		assert.JSONEq(t, string(envelope.Payload), string(replayed.Payload))
	}
}

func TestEventOutbox_DeadLetterListAndOperatorRetry(t *testing.T) {
	skipIfNoStack(t)
	pool := deliveryPool(t)
	ctx := context.Background()
	token := sharedAdminToken(t)
	projectID := createProject(t, token, fmt.Sprintf("Outbox DLQ %d", time.Now().UnixNano()))

	subject := "spm.events.test." + projectID
	headers, err := json.Marshal(map[string]string{
		"Nats-Expected-Last-Subject-Sequence": "999999",
	})
	require.NoError(t, err)
	var outboxID int64
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO event_outbox (project_id, kind, event_type, subject, payload, headers, max_attempts)
		VALUES ($1, 'event', 'test.dead_letter', $2, $3, $4::jsonb, 1)
		RETURNING id`,
		projectID, subject, []byte(`{"event":"dead-letter-probe"}`), headers).Scan(&outboxID))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM event_outbox WHERE id=$1`, outboxID)
	})

	// The API relay dead-letters a permanent JetStream sequence conflict.
	var attempts int
	require.True(t, waitFor(t, 15*time.Second, func() bool {
		var status, lastError string
		var deadAt *time.Time
		queryErr := pool.QueryRow(ctx, `
			SELECT status, attempts, last_error, dead_at FROM event_outbox WHERE id=$1`, outboxID).
			Scan(&status, &attempts, &lastError, &deadAt)
		return queryErr == nil && status == "dead" && attempts == 1 && lastError != "" && deadAt != nil
	}), "permanent failure should dead-letter the outbox row")
	assert.Equal(t, 1, attempts)

	listResp := do(t, "GET",
		"/api/v1/admin/event-outbox?status=dead&kind=event&project_id="+projectID+"&limit=10", token, nil)
	require.Equal(t, http.StatusOK, listResp.StatusCode)
	var page struct {
		Entries    []events.OutboxEntry `json:"entries"`
		NextCursor string               `json:"next_cursor"`
	}
	require.NoError(t, json.NewDecoder(listResp.Body).Decode(&page))
	ignoredBody(listResp)
	require.NotEmpty(t, page.Entries)
	var found *events.OutboxEntry
	for i := range page.Entries {
		if page.Entries[i].ID == outboxID {
			found = &page.Entries[i]
		}
	}
	require.NotNil(t, found, "dead-letter row should be listed for the operator")
	assert.Equal(t, "dead", found.Status)
	assert.Equal(t, "event", found.Kind)
	assert.Equal(t, subject, found.Subject)
	assert.Greater(t, found.PayloadSize, 0)
	rawList, err := json.Marshal(page.Entries)
	require.NoError(t, err)
	assert.NotContains(t, string(rawList), "dead-letter-probe", "payload bytes are not exposed by the admin API")

	// The underlying provider fault was fixed by the operator; retrying the dead
	// letter now resets it to pending and the relay replays it successfully.
	_, err = pool.Exec(ctx, `UPDATE event_outbox SET headers='{}'::jsonb WHERE id=$1`, outboxID)
	require.NoError(t, err)

	retryResp := do(t, "POST", fmt.Sprintf("/api/v1/admin/event-outbox/%d/retry", outboxID), token, nil)
	require.Equal(t, http.StatusOK, retryResp.StatusCode)
	var retryResult struct {
		ID       int64  `json:"id"`
		Status   string `json:"status"`
		Attempts int    `json:"attempts"`
		Retried  bool   `json:"retried"`
	}
	require.NoError(t, json.NewDecoder(retryResp.Body).Decode(&retryResult))
	ignoredBody(retryResp)
	assert.Equal(t, outboxID, retryResult.ID)
	assert.Equal(t, "pending", retryResult.Status)
	assert.Zero(t, retryResult.Attempts)
	assert.True(t, retryResult.Retried)

	require.True(t, waitFor(t, 10*time.Second, func() bool {
		var status string
		var resultSeq *int64
		queryErr := pool.QueryRow(ctx, `SELECT status, result_sequence FROM event_outbox WHERE id=$1`, outboxID).
			Scan(&status, &resultSeq)
		return queryErr == nil && status == "published" && resultSeq != nil
	}), "operator retry should let the relay publish the row")

	// A published row is no longer retryable.
	againResp := do(t, "POST", fmt.Sprintf("/api/v1/admin/event-outbox/%d/retry", outboxID), token, nil)
	require.Equal(t, http.StatusConflict, againResp.StatusCode)
	body, _ := io.ReadAll(againResp.Body)
	againResp.Body.Close()
	assert.Contains(t, string(body), "NOT_RETRYABLE")

	require.True(t, waitFor(t, 5*time.Second, func() bool {
		return countDeliveryRows(t, pool,
			`SELECT COUNT(*) FROM audit_events WHERE action='event_outbox.retry' AND target_type='event_outbox' AND target_id=$1 AND result='success'`,
			fmt.Sprintf("%d", outboxID)) == 1
	}), "operator retry must be audited exactly once")
}
