package webhook

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/metrics"
)

// WebhookAdmin exposes the delivery ledger to global administrators. Failed
// and dead deliveries stay visible and a dead letter can only be retried after
// an explicit requeue.
type WebhookAdmin struct {
	store   *Store
	audit   *audit.Logger
	metrics *metrics.Registry
}

// NewWebhookAdmin creates the administrative webhook delivery handler.
func NewWebhookAdmin(store *Store, auditLogger *audit.Logger, registry *metrics.Registry) *WebhookAdmin {
	return &WebhookAdmin{store: store, audit: auditLogger, metrics: registry}
}

var webhookDeliveryStatuses = map[string]bool{
	"processing": true,
	"completed":  true,
	"failed":     true,
	"dead":       true,
}

var webhookDeliverySources = map[string]bool{
	"gitea":   true,
	"argocd":  true,
	"generic": true,
}

type webhookDeliveryPage struct {
	Deliveries []Delivery `json:"deliveries"`
	NextCursor string     `json:"next_cursor"`
}

// List handles GET /admin/webhook-deliveries.
func (h *WebhookAdmin) List(c *gin.Context) {
	source := strings.ToLower(strings.TrimSpace(c.Query("source")))
	if source != "" && !webhookDeliverySources[source] {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "source must be gitea, argocd or generic")
		return
	}
	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	if status != "" && !webhookDeliveryStatuses[status] {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "status must be processing, completed, failed or dead")
		return
	}
	limit := 50
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "limit must be between 1 and 200")
			return
		}
		limit = parsed
	}

	var before *time.Time
	beforeID := ""
	if cursor := strings.TrimSpace(c.Query("cursor")); cursor != "" {
		receivedAt, deliveryID, err := decodeDeliveryCursor(cursor)
		if err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "cursor is not valid")
			return
		}
		before = &receivedAt
		beforeID = deliveryID
	}

	deliveries, err := h.store.List(c.Request.Context(), source, status, before, beforeID, limit)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to list webhook deliveries")
		return
	}
	page := webhookDeliveryPage{Deliveries: deliveries}
	if len(deliveries) == limit {
		last := deliveries[len(deliveries)-1]
		page.NextCursor = encodeDeliveryCursor(last.ReceivedAt, last.DeliveryID)
	}
	c.JSON(http.StatusOK, page)
}

// Requeue handles POST /admin/webhook-deliveries/:source/:deliveryId/requeue.
func (h *WebhookAdmin) Requeue(c *gin.Context) {
	started := time.Now()
	source := strings.ToLower(strings.TrimSpace(c.Param("source")))
	if !webhookDeliverySources[source] {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "source must be gitea, argocd or generic")
		return
	}
	deliveryID := strings.TrimSpace(c.Param("deliveryId"))
	if deliveryID == "" || len(deliveryID) > maxWebhookDeliveryIDLength {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "deliveryId is required and must be at most 255 characters")
		return
	}

	delivery, err := h.store.Get(c.Request.Context(), source, deliveryID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apiError(c, http.StatusNotFound, "NOT_FOUND", "Webhook delivery was not found")
			return
		}
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load the webhook delivery")
		return
	}
	if delivery.Status != "failed" && delivery.Status != "dead" {
		apiError(c, http.StatusConflict, "NOT_RETRYABLE", "Only failed or dead deliveries can be requeued")
		return
	}
	requeued, err := h.store.Requeue(c.Request.Context(), source, deliveryID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to requeue the webhook delivery")
		return
	}
	if !requeued {
		apiError(c, http.StatusConflict, "NOT_RETRYABLE", "The webhook delivery is no longer retryable")
		return
	}

	h.record(c, audit.Entry{
		Action:     "webhook.delivery.requeue",
		TargetType: "webhook_delivery",
		TargetID:   source + ":" + deliveryID,
		Result:     "success",
		Reason:     "manual requeue",
		Before: map[string]any{
			"status":   delivery.Status,
			"attempts": delivery.Attempts,
			"error":    delivery.Error,
		},
		After: map[string]any{"status": "failed", "attempts": 0},
	})
	observeWebhook(h.metrics, source, "requeued", started)
	c.JSON(http.StatusOK, gin.H{
		"source":      source,
		"delivery_id": deliveryID,
		"status":      "failed",
		"attempts":    0,
		"requeued":    true,
	})
}

func (h *WebhookAdmin) record(c *gin.Context, entry audit.Entry) {
	if h.audit == nil {
		return
	}
	if claims, ok := auth.ClaimsFrom(c); ok && claims != nil {
		entry.ActorID = claims.CanonicalUserID()
		entry.ActorRole = claims.Role
	}
	h.audit.RecordRequest(c, entry)
}

func encodeDeliveryCursor(receivedAt time.Time, deliveryID string) string {
	raw := receivedAt.UTC().Format(time.RFC3339Nano) + "\x00" + deliveryID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeDeliveryCursor(cursor string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", err
	}
	parts := strings.SplitN(string(raw), "\x00", 2)
	if len(parts) != 2 || parts[1] == "" {
		return time.Time{}, "", errors.New("malformed cursor")
	}
	receivedAt, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", err
	}
	return receivedAt, parts[1], nil
}
