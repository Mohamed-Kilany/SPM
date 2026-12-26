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
	revision := firstNonEmpty(
		notification.Revision,
		notification.App.Status.Sync.Revision,
		notification.App.Status.OperationState.SyncResult.Revision,
	)
	commitSHA := firstNonEmpty(
		notification.CommitSHA,
		commitSHAFromRevision(revision),
		commitSHAFromRevision(notification.App.Spec.Source.TargetRevision),
	)
	environment := firstNonEmpty(
		notification.Environment,
		notification.App.Metadata.Labels["spm.io/environment"],
		notification.App.Metadata.Labels["environment"],
		notification.App.Spec.Destination.Namespace,
	)

	projectID := firstNonEmpty(
		notification.ProjectID,
		notification.App.Metadata.Labels["spm.io/project-id"],
		notification.App.Metadata.Labels["spm.project/id"],
	)
	project, err := h.resolveProject(ctx, projectID, appName)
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
	if h.watchdog != nil && notification.CommitSHA != "" {
		h.watchdog.Confirm(notification.CommitSHA)
	}

	if _, _, syncErr := syncArgo(ctx, h.db, h.events, h.audit, argoSyncInput{
		ProjectID: project.ID, AppName: appName, Environment: environment,
		SyncStatus: syncStatus, HealthStatus: healthStatus, Revision: revision,
		TargetRevision:   notification.App.Spec.Source.TargetRevision,
		CommitSHA:        commitSHA,
		RepoURL:          notification.App.Spec.Source.RepoURL,
		Path:             notification.App.Spec.Source.Path,
		Chart:            notification.App.Spec.Source.Chart,
		Images:           notification.App.Status.Summary.Images,
		HealthMessage:    notification.App.Status.Health.Message,
		OperationPhase:   notification.App.Status.OperationState.Phase,
		OperationMessage: notification.App.Status.OperationState.Message,
		Message:          notification.Message,
		Resources:        notification.App.Status.Resources,
		Details: map[string]interface{}{
			"source": "argocd", "namespace": notification.App.Metadata.Namespace,
			"project": notification.App.Spec.Project,
		},
		ObservedVia: "argocd-webhook", ObservedAt: now,
		StartedAt:   parseArgoTime(notification.App.Status.OperationState.StartedAt),
		CompletedAt: parseArgoTime(notification.App.Status.OperationState.FinishedAt),
	}); syncErr != nil && !errors.Is(syncErr, ErrProjectNotFound) {
		log.Printf("webhook: normalized Argo CD sync failed for %s: %v", safeAppName, syncErr)
		return syncErr
	}
	if h.audit != nil {
		entry := audit.Entry{
			ActorRole: "system", Action: "deployment.observed", TargetType: "project",
			TargetID: project.ID.String(), ProjectID: project.ID.String(), Result: "success",
			After: map[string]any{
				"app_name": appName, "environment": environment,
				"sync_status": syncStatus, "health_status": healthStatus,
				"revision": revision, "target_revision": notification.App.Spec.Source.TargetRevision,
				"commit_sha": commitSHA,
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
// caller-supplied project ID (payload or Application label) confirms that
// identity and may resolve an Application whose name is not a project app
// name. It never redirects an application that names a different project. When
// the payload carries no application name, the ID is the compatibility path.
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
		if len(matches) > 1 {
			// Ambiguous application names must never be mapped to an arbitrary
			// project.
			return projectRef{}, ErrProjectNotFound
		}
		if len(matches) == 1 {
			p = matches[0]
			if rawProjectID != "" {
				id, err := uuid.Parse(rawProjectID)
				if err != nil || id != p.ID {
					return projectRef{}, ErrProjectMismatch
				}
			}
			return p, nil
		}
		// No project claims the application name. Fall through to an explicit
		// label/payload project ID, which the k8s registration path supports.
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

// ArgoCDNotification is the JSON body posted by Argo CD Notifications. The
// provider sends the full Application object under "app", so the same struct
// used by the polling client parses webhook evidence as well.
type ArgoCDNotification struct {
	App         cdengine.ArgoApplication `json:"app"`
	CommitSHA   string                   `json:"commit_sha"`
	ProjectID   string                   `json:"project_id"`
	Environment string                   `json:"environment"`
	Revision    string                   `json:"revision"`
	Message     string                   `json:"message"`
}
