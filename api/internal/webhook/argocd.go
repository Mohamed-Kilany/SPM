package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/cdengine"
	"spm-platform/api/internal/events"
	"spm-platform/api/internal/metrics"
	"spm-platform/api/internal/models"
)

// ArgoCDHandler processes inbound webhooks from Argo CD.
type ArgoCDHandler struct {
	db            *pgxpool.Pool
	store         *Store
	events        *events.Client
	watchdog      *cdengine.Watchdog
	token         string
	previousToken string
	audit         *audit.Logger
	metrics       *metrics.Registry
}

// NewArgoCDHandler creates an ArgoCDHandler.
func NewArgoCDHandler(db *pgxpool.Pool, store *Store, eventsClient *events.Client, watchdog *cdengine.Watchdog) *ArgoCDHandler {
	return &ArgoCDHandler{
		db: db, store: store, events: eventsClient, watchdog: watchdog,
		token:         os.Getenv("ARGOCD_WEBHOOK_TOKEN"),
		previousToken: os.Getenv("ARGOCD_WEBHOOK_TOKEN_PREVIOUS"),
	}
}

// SetMetrics attaches webhook delivery metrics to the handler.
func (h *ArgoCDHandler) SetMetrics(registry *metrics.Registry) {
	h.metrics = registry
}

// SetAuditLogger attaches the audit log for deployment observations.
func (h *ArgoCDHandler) SetAuditLogger(logger *audit.Logger) {
	h.audit = logger
}

// Handle handles POST /webhooks/argocd.
func (h *ArgoCDHandler) Handle(c *gin.Context) {
	started := time.Now()
	if err := validateWebhookTimestamp(c.GetHeader("X-SPM-Timestamp"), time.Now()); err != nil {
		observeWebhook(h.metrics, "argocd", "stale", started)
		apiError(c, http.StatusUnauthorized, "STALE_WEBHOOK", "Webhook timestamp is missing or outside the accepted window")
		return
	}

	authHeader := c.GetHeader("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		observeWebhook(h.metrics, "argocd", "rejected", started)
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Invalid or missing authorization token")
		return
	}
	presented := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	if !tokenMatches(presented, h.token) && !tokenMatches(presented, h.previousToken) {
		observeWebhook(h.metrics, "argocd", "rejected", started)
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Invalid or missing authorization token")
		return
	}

	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 2*1024*1024))
	if err != nil {
		observeWebhook(h.metrics, "argocd", "rejected", started)
		apiError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "Failed to read Argo CD notification payload")
		return
	}

	deliveryID := normalizeDeliveryID(firstHeader(c, "X-ArgoCD-Delivery", "X-Webhook-Delivery", "X-Gitea-Delivery"))
	if deliveryID == "" {
		deliveryID = bodyHash("argocd", body)
	}

	ctx := c.Request.Context()
	claimed, err := h.store.ClaimEvent(ctx, "argocd", deliveryID, argoEventID(body))
	if err != nil {
		observeWebhook(h.metrics, "argocd", "failed", started)
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to claim webhook delivery")
		return
	}
	if !claimed {
		observeWebhook(h.metrics, "argocd", "duplicate", started)
		c.JSON(http.StatusOK, gin.H{"status": "duplicate"})
		return
	}

	if err := h.process(ctx, body); err != nil {
		if errors.Is(err, ErrProjectNotFound) {
			_ = h.store.Complete(ctx, "argocd", deliveryID)
			observeWebhook(h.metrics, "argocd", "ignored", started)
			c.JSON(http.StatusOK, gin.H{"status": "ignored", "reason": "unknown application"})
			return
		}
		if errors.Is(err, ErrProjectMismatch) {
			_ = h.store.Complete(ctx, "argocd", deliveryID)
			observeWebhook(h.metrics, "argocd", "rejected", started)
			apiError(c, http.StatusForbidden, "PROJECT_MISMATCH", "Argo CD notification names a different project")
			return
		}
		_ = h.store.Release(ctx, "argocd", deliveryID, err)
		observeWebhook(h.metrics, "argocd", "failed", started)
		log.Printf("webhook: Argo CD notification failed for delivery %s: %v", deliveryID, err)
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to process Argo CD notification")
		return
	}
	if err := h.store.Complete(ctx, "argocd", deliveryID); err != nil {
		observeWebhook(h.metrics, "argocd", "failed", started)
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to record webhook completion")
		return
	}
	observeWebhook(h.metrics, "argocd", "accepted", started)
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *ArgoCDHandler) process(ctx context.Context, body []byte) error {
	var notification ArgoCDNotification
	if err := json.Unmarshal(body, &notification); err != nil {
		return err
	}

	appName := notification.App.Metadata.Name
	syncStatus := notification.App.Status.Sync.Status
	healthStatus := notification.App.Status.Health.Status
	if syncStatus == "" {
		syncStatus = "Unknown"
	}
	if healthStatus == "" {
		healthStatus = "Unknown"
	}

	project, err := h.resolveProject(ctx, notification.ProjectID, appName)
	if err != nil {
		return err
	}
	if appName == "" {
		appName = project.AppName
	}
	// The app name is caller-controlled through the webhook payload. Strip CR
	// and LF before logging so a forged event cannot create log entries
	// (CWE-117).
	safeAppName := strings.ReplaceAll(appName, "\n", "")
	safeAppName = strings.ReplaceAll(safeAppName, "\r", "")

	now := time.Now().UTC()
	payloadMap := map[string]interface{}{
		"app_name":      appName,
		"sync_status":   syncStatus,
		"health_status": healthStatus,
		"commit_sha":    notification.CommitSHA,
		"project_id":    project.ID.String(),
		"updated_at":    now,
	}
	eventPayload, err := json.Marshal(payloadMap)
	if err != nil {
		return err
	}

	if _, err := h.events.Publish(ctx, models.EventEnvelope{
		EventType: "deployment.status_changed", AggregateID: project.ID,
		Payload: eventPayload, CreatedAt: now,
	}, 0); err != nil {
		return err
	}

	if strings.EqualFold(healthStatus, "Degraded") {
		if _, err := h.events.Publish(ctx, models.EventEnvelope{
			EventType: "deployment.health_degraded", AggregateID: project.ID,
			Payload: eventPayload, CreatedAt: now,
		}, 0); err != nil {
			return err
		}
	}

	if h.watchdog != nil && notification.CommitSHA != "" {
		h.watchdog.Confirm(notification.CommitSHA)
	}

	if _, syncErr := syncArgo(ctx, h.db, h.events, argoSyncInput{
		ProjectID: project.ID, AppName: appName, Environment: notification.Environment,
		SyncStatus: syncStatus, HealthStatus: healthStatus, Revision: notification.Revision,
		CommitSHA: notification.CommitSHA, Message: notification.Message,
		Details: map[string]interface{}{"source": "argocd", "namespace": notification.App.Metadata.Namespace},
	}); syncErr != nil && !errors.Is(syncErr, ErrProjectNotFound) {
		log.Printf("webhook: normalized Argo CD sync failed for %s: %v", safeAppName, syncErr)
	}
	if h.audit != nil {
		entry := audit.Entry{
			ActorRole: "system", Action: "deployment.observed", TargetType: "project",
			TargetID: project.ID.String(), ProjectID: project.ID.String(), Result: "success",
			After: map[string]any{
				"app_name": appName, "environment": notification.Environment,
				"sync_status": syncStatus, "health_status": healthStatus,
				"revision": notification.Revision, "commit_sha": notification.CommitSHA,
			},
		}
		if strings.EqualFold(healthStatus, "Degraded") {
			entry.Result = "failure"
			entry.Reason = "argo_health_degraded"
		}
		if err := h.audit.Record(ctx, entry); err != nil {
			log.Printf("webhook: audit deployment observation failed for %s: %v", safeAppName, err)
		}
	}
	return nil
}

// resolveProject resolves the project an Argo CD notification belongs to. The
// application name is the primary identity because it is what Argo CD owns. A
// caller-supplied project ID is accepted only to confirm that identity, never
// to redirect an application event to a different project. When the payload
// carries no application name, the ID is used as a compatibility fallback.
func (h *ArgoCDHandler) resolveProject(ctx context.Context, rawProjectID, appName string) (projectRef, error) {
	var p projectRef
	rawProjectID = strings.TrimSpace(rawProjectID)
	appName = strings.TrimSpace(appName)

	if appName != "" {
		rows, err := h.db.Query(ctx, `
			SELECT id, repo_name, app_name, default_branch
			FROM projects WHERE app_name = $1 ORDER BY created_at ASC LIMIT 2`, appName)
		if err != nil {
			return projectRef{}, err
		}
		defer rows.Close()
		var matches []projectRef
		for rows.Next() {
			var candidate projectRef
			if err := rows.Scan(&candidate.ID, &candidate.RepoName, &candidate.AppName, &candidate.DefaultBranch); err != nil {
				return projectRef{}, err
			}
			matches = append(matches, candidate)
		}
		if err := rows.Err(); err != nil {
			return projectRef{}, err
		}
		if len(matches) != 1 {
			// Unknown or ambiguous application names must never be mapped to an
			// arbitrary project.
			return projectRef{}, ErrProjectNotFound
		}
		p = matches[0]
		if rawProjectID != "" {
			id, err := uuid.Parse(rawProjectID)
			if err != nil || id != p.ID {
				return projectRef{}, ErrProjectMismatch
			}
		}
		return p, nil
	}

	if rawProjectID != "" {
		if id, err := uuid.Parse(rawProjectID); err == nil {
			err = h.db.QueryRow(ctx, `
				SELECT id, repo_name, app_name, default_branch FROM projects WHERE id = $1`, id,
			).Scan(&p.ID, &p.RepoName, &p.AppName, &p.DefaultBranch)
			if err == nil {
				return p, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return projectRef{}, err
			}
		}
	}
	return projectRef{}, ErrProjectNotFound
}

// ArgoCDNotification is the JSON body posted by Argo CD Notifications.
type ArgoCDNotification struct {
	App struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Status struct {
			Sync struct {
				Status string `json:"status"`
			} `json:"sync"`
			Health struct {
				Status string `json:"status"`
			} `json:"health"`
		} `json:"status"`
	} `json:"app"`
	CommitSHA   string `json:"commit_sha"`
	ProjectID   string `json:"project_id"`
	Environment string `json:"environment"`
	Revision    string `json:"revision"`
	Message     string `json:"message"`
}
