package sse

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/events"
)

const (
	subscriberBuffer = 128
	heartbeatEvery   = 20 * time.Second
)

// Manager is the central SSE hub. A single core-NATS subscription consumes all
// UI updates; per-project ring buffers exist independently of connections, and
// active connections receive fan-out copies.
type Manager struct {
	nc               *nats.Conn
	pool             *pgxpool.Pool
	sub              *nats.Subscription
	authz            *nats.Subscription
	sessionValidator auth.SessionValidator
	mu               sync.Mutex
	bufs             map[string]*RingBuffer
	subs             map[string]map[int64]*subscriber
	latest           map[string]int64
	nextID           int64
}

type subscriber struct {
	userID    string
	sessionID string
	ch        chan SSEEvent
}

// NewManager creates an SSE Manager. Start must be called to consume updates.
// The PostgreSQL pool is used as the authoritative source of a project's
// latest event sequence when a client's replay cursor is ahead of the
// in-memory buffer (for example after an API restart).
func NewManager(nc *nats.Conn, pool *pgxpool.Pool) *Manager {
	return &Manager{
		nc:     nc,
		pool:   pool,
		bufs:   make(map[string]*RingBuffer),
		subs:   make(map[string]map[int64]*subscriber),
		latest: make(map[string]int64),
	}
}

// SetSessionValidator attaches the persistent-session check used on connect and
// on every heartbeat. Without it, SSE relies solely on NATS eviction.
func (m *Manager) SetSessionValidator(validator auth.SessionValidator) {
	m.sessionValidator = validator
}

// Start subscribes the hub to UI updates and authorization invalidations.
func (m *Manager) Start(ctxDone <-chan struct{}) error {
	ch := make(chan *nats.Msg, 1024)
	sub, err := m.nc.ChanSubscribe(events.UpdateSubjectPrefix, ch)
	if err != nil {
		return fmt.Errorf("sse: subscribe %s: %w", events.UpdateSubjectPrefix, err)
	}
	m.sub = sub

	authzCh := make(chan *nats.Msg, 256)
	authzSub, err := m.nc.ChanSubscribe(events.InvalidationSubject, authzCh)
	if err != nil {
		_ = sub.Drain()
		return fmt.Errorf("sse: subscribe %s: %w", events.InvalidationSubject, err)
	}
	m.authz = authzSub

	go func() {
		for {
			select {
			case <-ctxDone:
				_ = sub.Drain()
				_ = authzSub.Drain()
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				m.handleUpdate(msg.Data)
			case msg, ok := <-authzCh:
				if !ok {
					return
				}
				m.handleInvalidation(msg.Data)
			}
		}
	}()
	return nil
}

// Close unsubscribes the hub.
func (m *Manager) Close() {
	if m.sub != nil {
		_ = m.sub.Drain()
	}
	if m.authz != nil {
		_ = m.authz.Drain()
	}
}

// ActiveConnections returns the number of live SSE subscribers across every
// project. It is used by the metrics endpoint and is safe for concurrent use.
func (m *Manager) ActiveConnections() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	total := 0
	for _, subs := range m.subs {
		total += len(subs)
	}
	return total
}

func (m *Manager) handleUpdate(data []byte) {
	var update events.Update
	if err := json.Unmarshal(data, &update); err != nil {
		log.Printf("sse: invalid update envelope: %v", err)
		return
	}
	if update.ProjectID == uuid.Nil || update.EventType == "" {
		return
	}
	if update.Patch == nil {
		update.Patch = json.RawMessage("[]")
	}

	ev := SSEEvent{ID: update.ID, EventType: update.EventType, Data: update.Patch}
	projectID := update.ProjectID.String()

	m.mu.Lock()
	if m.latest == nil {
		m.latest = make(map[string]int64)
	}
	if m.bufs == nil {
		m.bufs = make(map[string]*RingBuffer)
	}
	if m.subs == nil {
		m.subs = make(map[string]map[int64]*subscriber)
	}
	if update.ID > 0 {
		if update.ID <= m.latest[projectID] {
			m.mu.Unlock()
			return
		}
		m.latest[projectID] = update.ID
	}
	buf := m.bufs[projectID]
	if buf == nil {
		buf = NewRingBuffer()
		m.bufs[projectID] = buf
	}
	buf.Append(ev)

	for id, sub := range m.subs[projectID] {
		select {
		case sub.ch <- ev:
		default:
			// Disconnect slow clients rather than silently losing a patch.
			close(sub.ch)
			delete(m.subs[projectID], id)
		}
	}
	m.mu.Unlock()
}

// handleInvalidation evicts streams when a token or project loses access.
func (m *Manager) handleInvalidation(data []byte) {
	var invalidation events.AuthzInvalidation
	if err := json.Unmarshal(data, &invalidation); err != nil {
		log.Printf("sse: invalid authz invalidation envelope: %v", err)
		return
	}
	switch invalidation.Scope {
	case "user":
		m.evictUser(invalidation.UserID)
	case "project":
		m.evictProject(invalidation.ProjectID)
	case "session":
		m.evictSession(invalidation.SessionID)
	default:
		log.Printf("sse: unknown authz invalidation scope %q", invalidation.Scope)
	}
}

// evictSession closes the stream bound to sessionID and returns the number of
// connections that were disconnected.
func (m *Manager) evictSession(sessionID string) int {
	if sessionID == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	evicted := 0
	for projectID, subs := range m.subs {
		for id, sub := range subs {
			if sub.sessionID != sessionID {
				continue
			}
			close(sub.ch)
			delete(subs, id)
			evicted++
		}
		if len(subs) == 0 {
			delete(m.subs, projectID)
		}
	}
	return evicted
}

// evictUser closes every stream owned by userID and returns the number of
// connections that were disconnected.
func (m *Manager) evictUser(userID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	evicted := 0
	for projectID, subs := range m.subs {
		for id, sub := range subs {
			if sub.userID != userID {
				continue
			}
			close(sub.ch)
			delete(subs, id)
			evicted++
		}
		if len(subs) == 0 {
			delete(m.subs, projectID)
		}
	}
	return evicted
}

// evictProject closes every stream subscribed to projectID and returns the
// number of connections that were disconnected.
func (m *Manager) evictProject(projectID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	subs := m.subs[projectID]
	evicted := len(subs)
	for id, sub := range subs {
		close(sub.ch)
		delete(subs, id)
	}
	if subs != nil {
		delete(m.subs, projectID)
	}
	return evicted
}

// Stream handles GET /api/v1/projects/:id/stream.
func (m *Manager) Stream(c *gin.Context) {
	claims, ok := auth.ClaimsFrom(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Authentication required")
		return
	}
	userID := claims.CanonicalUserID()
	if m.sessionValidator != nil && claims.SessionID != "" {
		if err := m.sessionValidator.Validate(c.Request.Context(), claims.SessionID); err != nil {
			writeError(c, http.StatusUnauthorized, "SESSION_REVOKED", "This session has been revoked")
			return
		}
	}

	projectID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeError(c, http.StatusBadRequest, "INVALID_ID", "Project ID is not a valid UUID")
		return
	}
	key := projectID.String()

	fromID, hasFromID := lastEventID(c)

	var replay []SSEEvent
	var ch chan SSEEvent
	var unsubscribe func()
	if m.pool != nil {
		// Register before querying the durable log so updates committed while
		// the replay is read are buffered instead of lost. Duplicates are
		// filtered against lastSent below.
		ch, unsubscribe = m.addSubscriber(key, userID, claims.SessionID)
		if hasFromID {
			rows, valid := m.durableReplay(c.Request.Context(), projectID, fromID)
			if !valid {
				unsubscribe()
				writeResync(c)
				return
			}
			replay = rows
		}
	} else {
		// Legacy in-memory path (used by unit tests and embedders without a
		// PostgreSQL pool): the ring buffer is the only replay source.
		var ok bool
		replay, ch, unsubscribe, ok = m.subscribe(key, userID, claims.SessionID, fromID, hasFromID, 0)
		if !ok {
			writeResync(c)
			return
		}
	}
	defer unsubscribe()

	writeSSEHeaders(c)
	c.Status(http.StatusOK)

	lastSent := int64(0)
	if hasFromID {
		lastSent = fromID
	}
	for _, ev := range replay {
		if err := writeSSEEvent(c.Writer, ev); err != nil {
			return
		}
		if ev.ID > lastSent {
			lastSent = ev.ID
		}
	}
	// Flush headers and an initial comment immediately. EventSource fires
	// `onopen` only after the first body bytes arrive; without this, a quiet
	// project would look disconnected until the first heartbeat or event.
	_, _ = fmt.Fprint(c.Writer, ": connected\n\n")
	c.Writer.Flush()

	ticker := time.NewTicker(heartbeatEvery)
	defer ticker.Stop()

	for {
		select {
		case <-c.Request.Context().Done():
			return
		case <-ticker.C:
			if m.sessionValidator != nil && claims.SessionID != "" {
				if err := m.sessionValidator.Validate(c.Request.Context(), claims.SessionID); err != nil {
					return
				}
			}
			if _, err := fmt.Fprint(c.Writer, ": ping\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			if !deliverUpdate(lastSent, ev) {
				continue
			}
			if err := writeSSEEvent(c.Writer, ev); err != nil {
				return
			}
			if ev.ID > lastSent {
				lastSent = ev.ID
			}
			c.Writer.Flush()
		}
	}
}

func writeResync(c *gin.Context) {
	writeSSEHeaders(c)
	c.Status(http.StatusOK)
	fmt.Fprint(c.Writer, "event: resync\ndata: {}\n\n")
	c.Writer.Flush()
}

func (m *Manager) subscribe(projectID, userID, sessionID string, fromID int64, replay bool, latestSeq int64) ([]SSEEvent, chan SSEEvent, func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	buf := m.bufs[projectID]
	if buf == nil {
		buf = NewRingBuffer()
		m.bufs[projectID] = buf
	}

	var eventsToSend []SSEEvent
	if replay {
		var inRange bool
		eventsToSend, inRange = buf.Replay(fromID)
		if !inRange {
			if fromID == latestSeq {
				// The cursor exactly matches the durable snapshot. Every event
				// through this sequence is already present in the client's
				// snapshot, so there is nothing to replay. This also handles the
				// restart case where the in-memory buffer is empty.
				eventsToSend = []SSEEvent{}
			} else {
				// Either the client is genuinely behind the durable log, or it
				// presents a cursor ahead of the server (for example after a
				// restore/rollback). Both are unsafe to patch and must resync.
				return nil, nil, nil, false
			}
		}
	}

	ch := make(chan SSEEvent, subscriberBuffer)
	if m.subs[projectID] == nil {
		m.subs[projectID] = make(map[int64]*subscriber)
	}
	m.nextID++
	subID := m.nextID
	m.subs[projectID][subID] = &subscriber{userID: userID, sessionID: sessionID, ch: ch}

	unsubscribe := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if subs := m.subs[projectID]; subs != nil {
			if existing, ok := subs[subID]; ok && existing.ch == ch {
				delete(subs, subID)
			}
			if len(subs) == 0 {
				delete(m.subs, projectID)
			}
		}
	}
	return eventsToSend, ch, unsubscribe, true
}

// addSubscriber registers a live subscriber without computing a replay. The
// durable path queries sse_updates after registration and deduplicates buffered
// live events against the last replayed sequence.
func (m *Manager) addSubscriber(projectID, userID, sessionID string) (chan SSEEvent, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := make(chan SSEEvent, subscriberBuffer)
	if m.subs[projectID] == nil {
		m.subs[projectID] = make(map[int64]*subscriber)
	}
	m.nextID++
	subID := m.nextID
	m.subs[projectID][subID] = &subscriber{userID: userID, sessionID: sessionID, ch: ch}
	unsubscribe := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if subs := m.subs[projectID]; subs != nil {
			if existing, ok := subs[subID]; ok && existing.ch == ch {
				close(existing.ch)
				delete(subs, subID)
			}
			if len(subs) == 0 {
				delete(m.subs, projectID)
			}
		}
	}
	return ch, unsubscribe
}

// deliverUpdate reports whether ev advances the stream past lastSent. Replayed
// or delayed updates at or below the cursor are deduplicated.
func deliverUpdate(lastSent int64, ev SSEEvent) bool {
	return !(ev.ID > 0 && ev.ID <= lastSent)
}

// replayCursorValid reports whether sse_updates covers (fromID, latestSeq].
// minSeq is the oldest stored update sequence for the project (zero when the
// log is empty). A cursor ahead of the latest event or older than the durable
// coverage requires a snapshot resync.
func replayCursorValid(fromID, latestSeq, minSeq int64) bool {
	if fromID > latestSeq {
		return false
	}
	if fromID == latestSeq {
		return true
	}
	if minSeq == 0 || fromID < minSeq-1 {
		return false
	}
	return true
}

// durableReplay reads ordered SSE patches from sse_updates. It returns false
// when the cursor is ahead of the durable event sequence or older than the
// durable coverage, in which case the client must resync from the snapshot.
func (m *Manager) durableReplay(ctx context.Context, projectID uuid.UUID, fromID int64) ([]SSEEvent, bool) {
	latestSeq, err := m.latestProjectSequence(ctx, projectID)
	if err != nil {
		log.Printf("sse: query latest sequence for %s: %v", projectID, err)
		return nil, false
	}
	if fromID == latestSeq {
		return []SSEEvent{}, replayCursorValid(fromID, latestSeq, 0)
	}
	if fromID > latestSeq {
		return nil, false
	}
	var minSeq int64
	if err := m.pool.QueryRow(ctx,
		`SELECT COALESCE(MIN(sequence_id), 0) FROM sse_updates WHERE project_id = $1`, projectID,
	).Scan(&minSeq); err != nil {
		log.Printf("sse: query minimum update sequence for %s: %v", projectID, err)
		return nil, false
	}
	if !replayCursorValid(fromID, latestSeq, minSeq) {
		return nil, false
	}
	rows, err := m.pool.Query(ctx, `
		SELECT sequence_id, event_type, patch
		FROM sse_updates
		WHERE project_id = $1 AND sequence_id > $2
		ORDER BY sequence_id`, projectID, fromID)
	if err != nil {
		log.Printf("sse: replay updates for %s: %v", projectID, err)
		return nil, false
	}
	defer rows.Close()
	replay := make([]SSEEvent, 0)
	for rows.Next() {
		var ev SSEEvent
		var patch []byte
		if err := rows.Scan(&ev.ID, &ev.EventType, &patch); err != nil {
			log.Printf("sse: scan replay update for %s: %v", projectID, err)
			return nil, false
		}
		if len(patch) == 0 {
			patch = []byte("[]")
		}
		ev.Data = patch
		replay = append(replay, ev)
	}
	if err := rows.Err(); err != nil {
		log.Printf("sse: read replay updates for %s: %v", projectID, err)
		return nil, false
	}
	return replay, true
}

func (m *Manager) latestProjectSequence(ctx context.Context, projectID uuid.UUID) (int64, error) {
	var seq int64
	err := m.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(sequence_id), 0) FROM events WHERE aggregate_id = $1`, projectID,
	).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("sse: query latest sequence: %w", err)
	}
	return seq, nil
}

func lastEventID(c *gin.Context) (int64, bool) {
	raw := strings.TrimSpace(c.GetHeader("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(c.Query("lastEventId"))
	}
	if raw == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 0 {
		return 0, false
	}
	return id, true
}

func writeSSEHeaders(c *gin.Context) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache, no-transform")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
}

func writeSSEEvent(w interface{ Write([]byte) (int, error) }, ev SSEEvent) error {
	data := ev.Data
	if len(data) == 0 {
		data = []byte("[]")
	}
	_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\nretry: 3000\n\n", ev.ID, ev.EventType, data)
	return err
}

func writeError(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"code": code, "message": message}})
}
