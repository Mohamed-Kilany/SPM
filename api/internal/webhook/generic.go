package webhook

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/events"
	"spm-platform/api/internal/metrics"
)

// GenericHandler normalizes Git, CI and CD deliveries from Gitea, GitHub,
// GitLab, Bitbucket, Jenkins and generic automation. Repository-scoped
// deliveries authenticate with the webhook token shown in the delivery tab.
type GenericHandler struct {
	db      *pgxpool.Pool
	events  *events.Client
	store   *Store
	metrics *metrics.Registry
	audit   *audit.Logger
}

// NewGenericHandler creates a GenericHandler.
func NewGenericHandler(db *pgxpool.Pool, eventsClient *events.Client) *GenericHandler {
	return &GenericHandler{db: db, events: eventsClient}
}

// SetStore attaches the delivery ledger used for replay protection and
// dead-letter accounting.
func (h *GenericHandler) SetStore(store *Store) {
	h.store = store
}

// SetMetrics attaches webhook delivery metrics to the handler.
func (h *GenericHandler) SetMetrics(registry *metrics.Registry) {
	h.metrics = registry
}

// SetAuditLogger attaches the audit log used for delivery-operation settlement.
func (h *GenericHandler) SetAuditLogger(logger *audit.Logger) {
	h.audit = logger
}

// authorizeGeneric validates the replay window and the provider path parameter
// before any payload work happens. The provider value is bounded because it is
// used in the delivery key.
func (h *GenericHandler) authorizeGeneric(c *gin.Context, started time.Time) (string, bool) {
	if err := validateWebhookTimestamp(c.GetHeader("X-SPM-Timestamp"), time.Now()); err != nil {
		h.rejectGeneric(c, started, "stale", http.StatusUnauthorized,
			"STALE_WEBHOOK", "Webhook timestamp is missing or outside the accepted window")
		return "", false
	}
	provider, ok := normalizeWebhookProvider(c.Param("provider"))
	if !ok {
		h.rejectGeneric(c, started, "rejected", http.StatusBadRequest,
			"INVALID_PROVIDER", "Webhook provider must match [a-z0-9][a-z0-9_-]{0,31}")
		return "", false
	}
	return provider, true
}

// claimGeneric takes ownership of a delivery after authentication so that only
// authenticated providers can consume ledger rows.
func (h *GenericHandler) claimGeneric(c *gin.Context, endpoint, provider string, payload map[string]interface{}, body []byte, started time.Time) (string, bool) {
	deliveryID := genericDeliveryID(c, provider, body)
	claimed, err := h.store.ClaimEvent(c.Request.Context(), "generic", deliveryID,
		genericEventID(endpoint, provider, payload))
	if err != nil {
		h.rejectGeneric(c, started, "failed", http.StatusInternalServerError,
			"INTERNAL_ERROR", "Failed to claim webhook delivery")
		return "", false
	}
	if !claimed {
		observeWebhook(h.metrics, "generic", "duplicate", started)
		c.JSON(http.StatusOK, gin.H{"status": "duplicate"})
		return "", false
	}
	return deliveryID, true
}

// completeGeneric records the terminal outcome of a claimed delivery.
func (h *GenericHandler) completeGeneric(c *gin.Context, deliveryID string, processErr error, started time.Time) bool {
	ctx := c.Request.Context()
	if processErr != nil {
		_ = h.store.Release(ctx, "generic", deliveryID, processErr)
		h.rejectGeneric(c, started, "failed", http.StatusInternalServerError, "INTERNAL_ERROR", processErr.Error())
		return false
	}
	if err := h.store.Complete(ctx, "generic", deliveryID); err != nil {
		h.rejectGeneric(c, started, "failed", http.StatusInternalServerError,
			"INTERNAL_ERROR", "Failed to record webhook completion")
		return false
	}
	return true
}

func (h *GenericHandler) rejectGeneric(c *gin.Context, started time.Time, result string, status int, code, message string) {
	observeWebhook(h.metrics, "generic", result, started)
	apiError(c, status, code, message)
}

// HandleGit handles POST /webhooks/git/:provider.
func (h *GenericHandler) HandleGit(c *gin.Context) {
	started := time.Now()
	provider, ok := h.authorizeGeneric(c, started)
	if !ok {
		return
	}
	payload, body, ok := readGenericPayload(c)
	if !ok {
		observeWebhook(h.metrics, "generic", "rejected", started)
		return
	}
	token := genericWebhookToken(c)
	if token == "" {
		h.rejectGeneric(c, started, "rejected", http.StatusUnauthorized,
			"UNAUTHORIZED", "A repository webhook token is required")
		return
	}
	repo, err := resolveWorkspaceRepo(c.Request.Context(), h.db, provider, repoNames(payload), token)
	if err != nil {
		h.rejectGeneric(c, started, "rejected", http.StatusUnauthorized,
			"UNAUTHORIZED", "Unknown repository or invalid webhook token")
		return
	}
	if err := ensurePayloadScope(payload, repo, deliveryAppName(payload)); err != nil {
		h.rejectGeneric(c, started, "rejected", http.StatusForbidden, "PROJECT_MISMATCH", err.Error())
		return
	}
	deliveryID, ok := h.claimGeneric(c, "git", provider, payload, body, started)
	if !ok {
		return
	}

	eventType := strings.ToLower(firstNonEmpty(
		c.GetHeader("X-GitHub-Event"), c.GetHeader("X-Gitlab-Event"), c.GetHeader("X-Gitea-Event"),
		c.GetHeader("X-Event-Key"), getString(payload, "event"), getString(payload, "event_type"),
		getString(payload, "object_kind"),
	))
	if strings.Contains(eventType, "pull") || strings.Contains(eventType, "merge_request") ||
		payload["pull_request"] != nil || payload["merge_request"] != nil || payload["object_attributes"] != nil {
		err = h.syncGitPullRequest(c, repo, payload)
	} else {
		err = h.syncGitPush(c, repo, payload)
	}
	if !h.completeGeneric(c, deliveryID, err, started) {
		return
	}
	observeWebhook(h.metrics, "generic", "accepted", started)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "repository_id": repo.RepositoryID, "project_id": repo.ProjectID, "bytes": len(body)})
}

func (h *GenericHandler) syncGitPush(c *gin.Context, repo workspaceRepo, payload map[string]interface{}) error {
	branch := strings.TrimPrefix(firstNonEmpty(
		getString(payload, "ref"),
		getString(payload, "branch"),
		getString(payload, "push", "changes", "0", "new", "name"),
	), "refs/heads/")
	sha := firstNonEmpty(
		getString(payload, "after"),
		getString(payload, "head_commit", "id"),
		getString(payload, "push", "changes", "0", "new", "target", "hash"),
		getString(payload, "commits", "0", "id"),
	)
	message := firstNonEmpty(
		getString(payload, "head_commit", "message"),
		getString(payload, "push", "changes", "0", "new", "target", "message"),
		getString(payload, "commits", "0", "message"),
	)
	author := firstNonEmpty(
		getString(payload, "head_commit", "author", "name"),
		getString(payload, "pusher", "name"),
		getString(payload, "push", "changes", "0", "new", "target", "author", "raw"),
		getString(payload, "sender", "login"),
	)
	email := firstNonEmpty(getString(payload, "head_commit", "author", "email"), getString(payload, "pusher", "email"))
	return syncPush(c.Request.Context(), h.db, h.events, repo, branch, sha, message, author, email, time.Now().UTC())
}

func (h *GenericHandler) syncGitPullRequest(c *gin.Context, repo workspaceRepo, payload map[string]interface{}) error {
	pr := firstMap(payload, "pull_request", "merge_request", "object_attributes", "pullrequest")
	if pr == nil {
		pr = payload
	}
	number := firstInt(pr, "number", "iid", "id")
	if number == 0 {
		number = firstInt(payload, "number", "iid")
	}
	state := firstNonEmpty(getString(pr, "state"), getString(pr, "action"), getString(payload, "action"))
	merged := getBool(pr, "merged") || strings.EqualFold(state, "merged") || strings.EqualFold(getString(payload, "action"), "merged")
	branch := firstNonEmpty(
		getString(pr, "head", "ref"), getString(pr, "source_branch"), getString(pr, "source", "branch", "name"),
		getString(pr, "from_branch", "name"),
	)
	target := firstNonEmpty(
		getString(pr, "base", "ref"), getString(pr, "target_branch"), getString(pr, "destination", "branch", "name"),
		getString(pr, "to_branch", "name"),
	)
	mergeSHA := firstNonEmpty(getString(pr, "merge_commit_sha"), getString(pr, "merge_commit"), getString(pr, "merge_commit_hash"))
	headSHA := firstNonEmpty(getString(pr, "head", "sha"), getString(pr, "last_commit", "id"), getString(pr, "source", "commit", "hash"))
	title := firstNonEmpty(getString(pr, "title"), getString(payload, "title"))
	body := firstNonEmpty(getString(pr, "body"), getString(pr, "description"), getString(payload, "description"))
	author := firstNonEmpty(getString(pr, "user", "login"), getString(pr, "author", "name"), getString(payload, "sender", "login"), getString(payload, "user", "name"))
	review := firstNonEmpty(getString(pr, "review_status"), getString(payload, "review", "state"))
	if review == "" && getBool(payload, "approved") {
		review = "approved"
	}
	_, err := syncPullRequest(c.Request.Context(), h.db, h.events, repo, prSyncInput{
		Number: number, Title: title, Description: body, Branch: branch, TargetBranch: target,
		Author: author, State: state, Merged: merged, MergeSHA: mergeSHA, HeadSHA: headSHA,
		ReviewStatus: review, UpdatedAt: time.Now().UTC(),
	})
	return err
}

// HandleCI handles POST /webhooks/ci/:provider.
func (h *GenericHandler) HandleCI(c *gin.Context) {
	started := time.Now()
	provider, ok := h.authorizeGeneric(c, started)
	if !ok {
		return
	}
	payload, body, ok := readGenericPayload(c)
	if !ok {
		observeWebhook(h.metrics, "generic", "rejected", started)
		return
	}
	token := genericWebhookToken(c)
	if token == "" {
		h.rejectGeneric(c, started, "rejected", http.StatusUnauthorized,
			"UNAUTHORIZED", "A repository webhook token is required")
		return
	}
	repo, err := resolveWorkspaceRepo(c.Request.Context(), h.db, provider, repoNames(payload), token)
	if err != nil {
		h.rejectGeneric(c, started, "rejected", http.StatusUnauthorized,
			"UNAUTHORIZED", "Unknown repository or invalid webhook token")
		return
	}
	if err := ensurePayloadScope(payload, repo, deliveryAppName(payload)); err != nil {
		h.rejectGeneric(c, started, "rejected", http.StatusForbidden, "PROJECT_MISMATCH", err.Error())
		return
	}
	deliveryID, ok := h.claimGeneric(c, "ci", provider, payload, body, started)
	if !ok {
		return
	}
	run := firstMap(payload, "workflow_run", "build", "run", "pipeline")
	if run == nil {
		run = payload
	}
	commitSHA := firstNonEmpty(
		getString(run, "head_sha"), getString(run, "commit_sha"), getString(run, "sha"), getString(run, "revision"),
		getString(payload, "commit_sha"), getString(payload, "sha"), getString(payload, "checkout_sha"),
	)
	branch := strings.TrimPrefix(firstNonEmpty(
		getString(run, "head_branch"), getString(run, "branch"), getString(run, "ref"),
		getString(payload, "branch"), getString(payload, "ref"),
	), "refs/heads/")
	status := firstNonEmpty(getString(run, "status"), getString(run, "state"), getString(run, "result"), getString(payload, "status"), getString(payload, "state"))
	conclusion := firstNonEmpty(getString(run, "conclusion"), getString(payload, "conclusion"))
	externalID := firstNonEmpty(
		getString(run, "id"), getString(run, "run_id"), getString(run, "build_id"),
		getString(run, "number"), getString(payload, "id"), getString(payload, "external_id"),
	)
	number := firstNonEmpty(getString(run, "run_number"), getString(run, "number"), getString(payload, "number"), externalID)
	logsURL := firstNonEmpty(getString(run, "html_url"), getString(run, "url"), getString(payload, "logs_url"), getString(payload, "url"))
	buildID, err := syncBuild(c.Request.Context(), h.db, h.events, repo, ciSyncInput{
		CommitSHA: commitSHA, Branch: branch, Status: status, Conclusion: conclusion,
		ExternalID: externalID, Number: number, LogsURL: logsURL, Provider: provider,
		Metadata: map[string]interface{}{"event": getString(payload, "event"), "name": getString(run, "name")},
	})
	if !h.completeGeneric(c, deliveryID, err, started) {
		return
	}
	observeWebhook(h.metrics, "generic", "accepted", started)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "build_id": buildID, "project_id": repo.ProjectID})
}

// HandleCD handles POST /webhooks/cd/:provider. The repository token is the
// authority: it resolves the project, and a payload that names a different
// project or application is rejected rather than redirecting the observation.
func (h *GenericHandler) HandleCD(c *gin.Context) {
	started := time.Now()
	provider, ok := h.authorizeGeneric(c, started)
	if !ok {
		return
	}
	payload, body, ok := readGenericPayload(c)
	if !ok {
		observeWebhook(h.metrics, "generic", "rejected", started)
		return
	}
	token := genericWebhookToken(c)
	if token == "" {
		h.rejectGeneric(c, started, "rejected", http.StatusUnauthorized,
			"UNAUTHORIZED", "A repository webhook token is required")
		return
	}
	repo, err := resolveWorkspaceRepo(c.Request.Context(), h.db, provider, repoNames(payload), token)
	if err != nil {
		h.rejectGeneric(c, started, "rejected", http.StatusUnauthorized,
			"UNAUTHORIZED", "Unknown repository or invalid webhook token")
		return
	}
	appName := deliveryAppName(payload)
	if err := ensurePayloadScope(payload, repo, appName); err != nil {
		h.rejectGeneric(c, started, "rejected", http.StatusForbidden, "PROJECT_MISMATCH", err.Error())
		return
	}
	deliveryID, ok := h.claimGeneric(c, "cd", provider, payload, body, started)
	if !ok {
		return
	}
	if appName == "" {
		appName = repo.AppName
	}
	environment := firstNonEmpty(
		getString(payload, "environment"), getString(payload, "env"),
		getString(payload, "labels", "environment"), getString(payload, "app", "metadata", "labels", "environment"),
		getString(payload, "application", "metadata", "labels", "environment"),
	)
	syncStatus := firstNonEmpty(
		getString(payload, "sync_status"), getString(payload, "sync", "status"),
		getString(payload, "status", "sync", "status"), getString(payload, "syncState"),
	)
	healthStatus := firstNonEmpty(
		getString(payload, "health_status"), getString(payload, "health", "status"),
		getString(payload, "status", "health", "status"), getString(payload, "healthState"),
	)
	revision := firstNonEmpty(
		getString(payload, "revision"), getString(payload, "commit_sha"),
		getString(payload, "target_revision"), getString(payload, "status", "sync", "revision"),
		getString(payload, "app", "status", "sync", "revision"),
	)
	targetRevision := firstNonEmpty(
		getString(payload, "target_revision"),
		getString(payload, "spec", "source", "targetRevision"),
		getString(payload, "app", "spec", "source", "targetRevision"),
		getString(payload, "application", "spec", "source", "targetRevision"),
	)
	repoURL := firstNonEmpty(
		getString(payload, "repo_url"), getString(payload, "repository", "url"),
		getString(payload, "spec", "source", "repoURL"),
		getString(payload, "app", "spec", "source", "repoURL"),
	)
	sourcePath := firstNonEmpty(
		getString(payload, "source_path"),
		getString(payload, "spec", "source", "path"),
		getString(payload, "app", "spec", "source", "path"),
	)
	if syncStatus == "" && healthStatus == "" {
		syncStatus = firstNonEmpty(getString(payload, "status"), getString(payload, "state"))
	}
	deploymentID, _, err := syncArgo(c.Request.Context(), h.db, h.events, h.audit, argoSyncInput{
		ProjectID: repo.ProjectID, AppName: appName, Environment: environment, SyncStatus: syncStatus,
		HealthStatus: healthStatus, Revision: revision, TargetRevision: targetRevision,
		CommitSHA: firstNonEmpty(getString(payload, "commit_sha"), revision),
		RepoURL:   repoURL, Path: sourcePath,
		HealthMessage:  firstNonEmpty(getString(payload, "health_message"), getString(payload, "health", "message")),
		OperationPhase: getString(payload, "operation_phase"),
		OperationMessage: firstNonEmpty(
			getString(payload, "operation_message"), getString(payload, "message"),
		),
		Message: getString(payload, "message"), Details: map[string]interface{}{"source": provider},
		ObservedVia: "generic-webhook", ObservedAt: time.Now().UTC(),
	})
	if err != nil {
		_ = h.store.Release(c.Request.Context(), "generic", deliveryID, err)
		observeWebhook(h.metrics, "generic", "failed", started)
		apiError(c, http.StatusUnprocessableEntity, "CD_SYNC_FAILED", err.Error())
		return
	}
	if !h.completeGeneric(c, deliveryID, nil, started) {
		return
	}
	observeWebhook(h.metrics, "generic", "accepted", started)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "deployment_id": deploymentID})
}

func readGenericPayload(c *gin.Context) (map[string]interface{}, []byte, bool) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 4*1024*1024))
	if err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "Could not read webhook payload")
		return nil, nil, false
	}
	payload := map[string]interface{}{}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			apiError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "Webhook payload is not valid JSON")
			return nil, nil, false
		}
	}
	return payload, body, true
}

func genericWebhookToken(c *gin.Context) string {
	if token := strings.TrimSpace(c.GetHeader("X-SPM-Webhook-Token")); token != "" {
		return token
	}
	auth := strings.TrimSpace(c.GetHeader("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if strings.HasPrefix(strings.ToLower(auth), "token ") {
		return strings.TrimSpace(auth[6:])
	}
	return strings.TrimSpace(c.Query("token"))
}

func repoNames(payload map[string]interface{}) []string {
	names := []string{}
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			names = append(names, value)
		}
	}
	add(getString(payload, "repository", "full_name"))
	add(getString(payload, "repository", "name"))
	add(getString(payload, "project", "path_with_namespace"))
	add(getString(payload, "project", "name"))
	add(getString(payload, "repository", "owner", "login") + "/" + getString(payload, "repository", "name"))
	add(getString(payload, "repo", "full_name"))
	add(getString(payload, "repository", "fullName"))
	return names
}

// deliveryAppName extracts the deployment application name from a CD payload.
func deliveryAppName(payload map[string]interface{}) string {
	return firstNonEmpty(
		getString(payload, "app"), getString(payload, "app_name"), getString(payload, "application"),
		getString(payload, "application", "metadata", "name"), getString(payload, "app", "metadata", "name"),
	)
}

// ensurePayloadScope rejects deliveries that name a project or application
// other than the one the repository token authenticated. A non-UUID project
// value (for example GitLab's numeric project ID) is ignored because it cannot
// identify an SPM project.
func ensurePayloadScope(payload map[string]interface{}, repo workspaceRepo, appName string) error {
	if raw := firstNonEmpty(getString(payload, "project_id"), getString(payload, "project")); raw != "" {
		if id, err := uuid.Parse(raw); err == nil && id != repo.ProjectID {
			return ErrProjectMismatch
		}
	}
	if appName != "" && repo.AppName != "" && !strings.EqualFold(appName, repo.AppName) {
		return ErrProjectMismatch
	}
	return nil
}

func getValue(payload map[string]interface{}, path ...string) interface{} {
	var current interface{} = payload
	for _, part := range path {
		switch typed := current.(type) {
		case map[string]interface{}:
			current = typed[part]
		case []interface{}:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(typed) {
				return nil
			}
			current = typed[index]
		default:
			return nil
		}
	}
	return current
}

func getString(payload map[string]interface{}, path ...string) string {
	value := getValue(payload, path...)
	switch typed := value.(type) {
	case string:
		return typed
	case fmt.Stringer:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case bool:
		return strconv.FormatBool(typed)
	default:
		return ""
	}
}

func firstMap(payload map[string]interface{}, keys ...string) map[string]interface{} {
	for _, key := range keys {
		if value, ok := payload[key].(map[string]interface{}); ok {
			return value
		}
	}
	return nil
}

func firstInt(payload map[string]interface{}, keys ...string) int {
	for _, key := range keys {
		raw := getString(payload, key)
		if raw == "" {
			continue
		}
		if parsed, err := strconv.Atoi(raw); err == nil {
			return parsed
		}
	}
	return 0
}

func getBool(payload map[string]interface{}, path ...string) bool {
	value := getValue(payload, path...)
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return strings.EqualFold(typed, "true") || typed == "1"
	default:
		return false
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
