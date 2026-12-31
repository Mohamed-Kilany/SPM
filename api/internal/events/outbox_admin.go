package events

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/metrics"
)

// OutboxAdmin exposes the event outbox and its dead-letter retry action to
// global administrators.
type OutboxAdmin struct {
	outbox  *Outbox
	audit   *audit.Logger
	metrics *metrics.Registry
}

// NewOutboxAdmin creates the administrative outbox handler.
func NewOutboxAdmin(outbox *Outbox, auditLogger *audit.Logger, registry *metrics.Registry) *OutboxAdmin {
	return &OutboxAdmin{outbox: outbox, audit: auditLogger, metrics: registry}
}

type outboxPage struct {
	Entries    []OutboxEntry `json:"entries"`
	NextCursor string        `json:"next_cursor"`
}

var outboxStatuses = map[string]bool{"pending": true, "published": true, "dead": true}
var outboxKinds = map[string]bool{OutboxKindEvent: true, OutboxKindSSEUpdate: true}

// List handles GET /admin/event-outbox.
func (h *OutboxAdmin) List(c *gin.Context) {
	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	if status != "" && !outboxStatuses[status] {
		outboxError(c, http.StatusBadRequest, "VALIDATION_ERROR", "status must be pending, published or dead")
		return
	}
	kind := strings.ToLower(strings.TrimSpace(c.Query("kind")))
	if kind != "" && !outboxKinds[kind] {
		outboxError(c, http.StatusBadRequest, "VALIDATION_ERROR", "kind must be event or sse_update")
		return
	}
	var projectID *uuid.UUID
	if raw := strings.TrimSpace(c.Query("project_id")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			outboxError(c, http.StatusBadRequest, "VALIDATION_ERROR", "project_id must be a UUID")
			return
		}
		projectID = &parsed
	}
	limit := 50
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			outboxError(c, http.StatusBadRequest, "VALIDATION_ERROR", "limit must be between 1 and 200")
			return
		}
		limit = parsed
	}
	var beforeID int64
	if raw := strings.TrimSpace(c.Query("cursor")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed <= 0 {
			outboxError(c, http.StatusBadRequest, "VALIDATION_ERROR", "cursor is not valid")
			return
		}
		beforeID = parsed
	}
	if h.outbox == nil || h.outbox.Store() == nil {
		outboxError(c, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Event outbox is not configured")
		return
	}
	entries, err := h.outbox.Store().List(c.Request.Context(), OutboxFilter{
		Status: status, Kind: kind, ProjectID: projectID, BeforeID: beforeID, Limit: limit,
	})
	if err != nil {
		outboxError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to list outbox entries")
		return
	}
	page := outboxPage{Entries: entries}
	if len(entries) == limit {
		page.NextCursor = strconv.FormatInt(entries[len(entries)-1].ID, 10)
	}
	c.JSON(http.StatusOK, page)
}

// Retry handles POST /admin/event-outbox/:outboxId/retry.
func (h *OutboxAdmin) Retry(c *gin.Context) {
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("outboxId")), 10, 64)
	if err != nil || id <= 0 {
		outboxError(c, http.StatusBadRequest, "VALIDATION_ERROR", "outboxId must be a positive integer")
		return
	}
	if h.outbox == nil || h.outbox.Store() == nil {
		outboxError(c, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Event outbox is not configured")
		return
	}
	entry, err := h.outbox.Store().Get(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			outboxError(c, http.StatusNotFound, "NOT_FOUND", "Outbox entry was not found")
			return
		}
		outboxError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load the outbox entry")
		return
	}
	if entry.Status != "dead" {
		outboxError(c, http.StatusConflict, "NOT_RETRYABLE", "Only dead-lettered outbox entries can be retried")
		return
	}
	retried, err := h.outbox.Store().RetryDead(c.Request.Context(), id)
	if err != nil {
		outboxError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to retry the outbox entry")
		return
	}
	if !retried {
		outboxError(c, http.StatusConflict, "NOT_RETRYABLE", "The outbox entry is no longer retryable")
		return
	}
	h.outbox.Notify()
	metrics.Default().ObserveOutboxEvent(entry.Kind, "retried")
	h.record(c, audit.Entry{
		Action:     "event_outbox.retry",
		TargetType: "event_outbox",
		TargetID:   strconv.FormatInt(id, 10),
		Result:     "success",
		Reason:     "manual dead-letter retry",
		Before: map[string]any{
			"status":   entry.Status,
			"attempts": entry.Attempts,
			"error":    entry.LastError,
		},
		After: map[string]any{"status": "pending", "attempts": 0},
	})
	c.JSON(http.StatusOK, gin.H{
		"id":       id,
		"status":   "pending",
		"attempts": 0,
		"retried":  true,
	})
}

func (h *OutboxAdmin) record(c *gin.Context, entry audit.Entry) {
	if h.audit == nil {
		return
	}
	if claims, ok := auth.ClaimsFrom(c); ok && claims != nil {
		entry.ActorID = claims.CanonicalUserID()
		entry.ActorRole = claims.Role
	}
	h.audit.RecordRequest(c, entry)
}

func outboxError(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"code": code, "message": message}})
}
