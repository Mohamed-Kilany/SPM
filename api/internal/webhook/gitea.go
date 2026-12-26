// Package webhook implements inbound webhook processors for external services.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"spm-platform/api/internal/cdengine"
	"spm-platform/api/internal/events"
	"spm-platform/api/internal/metrics"
	"spm-platform/api/internal/models"
)

var branchFeatureRe = regexp.MustCompile(`^feature/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)

var ErrProjectNotFound = errors.New("webhook: project not found")

// ErrProjectMismatch is returned when a delivery carries a project identity
// that disagrees with the repository or application it authenticated as.
var ErrProjectMismatch = errors.New("webhook: payload project does not match the authenticated target")

type projectRef struct {
	ID            uuid.UUID
	RepoName      string
	AppName       string
	DefaultBranch string
}

// ---------------------------------------------------------------------------
// Gitea
// ---------------------------------------------------------------------------

// GiteaHandler processes inbound webhooks from Gitea.
type GiteaHandler struct {
	db             *pgxpool.Pool
	store          *Store
	events         *events.Client
	cd             *cdengine.Manager
	watchdog       *cdengine.Watchdog
	secret         string
	previousSecret string
	metrics        *metrics.Registry
}

// NewGiteaHandler creates a GiteaHandler.
func NewGiteaHandler(db *pgxpool.Pool, store *Store, eventsClient *events.Client, cd *cdengine.Manager, watchdog *cdengine.Watchdog) *GiteaHandler {
	return &GiteaHandler{
		db: db, store: store, events: eventsClient, cd: cd, watchdog: watchdog,
		secret:         os.Getenv("GITEA_WEBHOOK_SECRET"),
		previousSecret: os.Getenv("GITEA_WEBHOOK_SECRET_PREVIOUS"),
	}
}

// SetMetrics attaches webhook delivery metrics to the handler.
func (h *GiteaHandler) SetMetrics(registry *metrics.Registry) {
	h.metrics = registry
}

// Handle handles POST /webhooks/gitea.
func (h *GiteaHandler) Handle(c *gin.Context) {
	started := time.Now()
	if err := validateWebhookTimestamp(c.GetHeader("X-SPM-Timestamp"), time.Now()); err != nil {
		observeWebhook(h.metrics, "gitea", "stale", started)
		apiError(c, http.StatusUnauthorized, "STALE_WEBHOOK", "Webhook timestamp is missing or outside the accepted window")
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 2*1024*1024))
	if err != nil {
		observeWebhook(h.metrics, "gitea", "rejected", started)
		apiError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "Failed to read request body")
		return
	}
	if !h.verifySignature(c.Request.Context(), body, c.GetHeader("X-Hub-Signature-256")) {
		observeWebhook(h.metrics, "gitea", "rejected", started)
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Invalid webhook signature")
		return
	}

	eventType := c.GetHeader("X-Gitea-Event")
	deliveryID := normalizeDeliveryID(firstHeader(c, "X-Gitea-Delivery", "X-GitHub-Delivery"))
	if deliveryID == "" {
		deliveryID = bodyHash(eventType, body)
	}

	ctx := c.Request.Context()
	claimed, err := h.store.ClaimEvent(ctx, "gitea", deliveryID, giteaEventID(eventType, body))
	if err != nil {
		observeWebhook(h.metrics, "gitea", "failed", started)
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to claim webhook delivery")
		return
	}
	if !claimed {
		observeWebhook(h.metrics, "gitea", "duplicate", started)
		c.JSON(http.StatusOK, gin.H{"status": "duplicate"})
		return
	}

	processErr := h.dispatch(ctx, eventType, body)
	if processErr != nil {
		if errors.Is(processErr, ErrProjectNotFound) {
			_ = h.store.Complete(ctx, "gitea", deliveryID)
			observeWebhook(h.metrics, "gitea", "ignored", started)
			c.JSON(http.StatusOK, gin.H{"status": "ignored", "reason": "unknown repository"})
			return
		}
		_ = h.store.Release(ctx, "gitea", deliveryID, processErr)
		observeWebhook(h.metrics, "gitea", "failed", started)
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to process webhook")
		return
	}
	if err := h.store.Complete(ctx, "gitea", deliveryID); err != nil {
		log.Printf("webhook: complete gitea delivery %s: %v", deliveryID, err)
	}
	observeWebhook(h.metrics, "gitea", "accepted", started)
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *GiteaHandler) dispatch(ctx context.Context, eventType string, body []byte) error {
	switch eventType {
	case "push":
		return h.handlePush(ctx, body)
	case "pull_request":
		return h.handlePullRequest(ctx, body)
	case "pull_request_review":
		return h.handlePullRequestReview(ctx, body)
	case "workflow_run":
		return h.handleWorkflowRun(ctx, body)
	default:
		return nil
	}
}

func (h *GiteaHandler) verifySignature(ctx context.Context, body []byte, header string) bool {
	if header == "" {
		return false
	}
	// Prefer the per-repository token stored when the hook was registered. This
	// keeps one project's webhook secret from authenticating another project.
	// The shared GITEA_WEBHOOK_SECRET remains a compatibility fallback for hooks
	// created by older SPM versions.
	var payload struct {
		Repository struct {
			Name     string `json:"name"`
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &payload); err == nil {
		repo, repoErr := resolveWorkspaceRepo(ctx, h.db, "gitea",
			[]string{payload.Repository.FullName, payload.Repository.Name}, "")
		if repoErr == nil {
			now := time.Now()
			if signatureMatches(body, repo.WebhookToken, header) {
				return true
			}
			if previousTokenActive(repo.WebhookTokenPrevious, repo.WebhookTokenPreviousExpires, now) &&
				signatureMatches(body, repo.WebhookTokenPrevious, header) {
				return true
			}
		}
	}
	if signatureMatches(body, h.secret, header) {
		return true
	}
	return h.previousSecret != "" && signatureMatches(body, h.previousSecret, header)
}

func signatureMatches(body []byte, secret, header string) bool {
	if secret == "" || header == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(header), []byte(expected))
}

// ---------------------------------------------------------------------------
// Push
// ---------------------------------------------------------------------------

type PushPayload struct {
	Ref        string `json:"ref"`
	Repository struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
		Owner    struct {
			Username string `json:"username"`
		} `json:"owner"`
	} `json:"repository"`
	HeadCommit struct {
		ID      string `json:"id"`
		Message string `json:"message"`
		Author  struct {
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"author"`
		Timestamp time.Time `json:"timestamp"`
	} `json:"head_commit"`
	Commits []struct {
		ID string `json:"id"`
	} `json:"commits"`
}

func (h *GiteaHandler) handlePush(ctx context.Context, body []byte) error {
	var payload PushPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("parse push payload: %w", err)
	}
	branch := strings.TrimPrefix(payload.Ref, "refs/heads/")
	if repo, repoErr := resolveWorkspaceRepo(ctx, h.db, "gitea", []string{payload.Repository.FullName, payload.Repository.Name}, ""); repoErr == nil {
		committedAt := payload.HeadCommit.Timestamp
		if committedAt.IsZero() {
			committedAt = time.Now().UTC()
		}
		if err := syncPush(ctx, h.db, h.events, repo, branch, payload.HeadCommit.ID,
			payload.HeadCommit.Message, payload.HeadCommit.Author.Name, payload.HeadCommit.Author.Email, committedAt); err != nil {
			return err
		}
	}
	matches := branchFeatureRe.FindStringSubmatch(branch)
	if matches == nil {
		return nil
	}
	ticketID, err := uuid.Parse(matches[1])
	if err != nil {
		return nil
	}
	project, err := h.resolveProjectByRepo(ctx, payload.Repository.Name)
	if err != nil {
		return err
	}

	eventPayload, err := json.Marshal(map[string]interface{}{
		"ticket_id":  ticketID,
		"branch":     branch,
		"commit_sha": payload.HeadCommit.ID,
		"author":     payload.HeadCommit.Author.Name,
		"pushed_at":  time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	return h.publish(ctx, project.ID, "git.code.pushed", eventPayload)
}

// ---------------------------------------------------------------------------
// Pull request
// ---------------------------------------------------------------------------

type PullRequestPayloadLabel struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

type PullRequestPayload struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Number             int                       `json:"number"`
		Title              string                    `json:"title"`
		Body               string                    `json:"body"`
		State              string                    `json:"state"`
		Draft              *bool                     `json:"draft"`
		Merged             bool                      `json:"merged"`
		Mergeable          *bool                     `json:"mergeable"`
		MergeCommitSHA     string                    `json:"merge_commit_sha"`
		HTMLURL            string                    `json:"html_url"`
		Labels             []PullRequestPayloadLabel `json:"labels"`
		RequestedReviewers []struct {
			Login string `json:"login"`
		} `json:"requested_reviewers"`
		RequestedReviewerTeams []struct {
			Name string `json:"name"`
		} `json:"requested_reviewers_teams"`
		RequestedReviewerTeamsAlt []struct {
			Name string `json:"name"`
		} `json:"requested_reviewer_teams"`
		CreatedAt    time.Time  `json:"created_at"`
		UpdatedAt    time.Time  `json:"updated_at"`
		MergedAt     time.Time  `json:"merged_at"`
		ClosedAt     *time.Time `json:"closed_at"`
		Additions    *int       `json:"additions"`
		Deletions    *int       `json:"deletions"`
		ChangedFiles *int       `json:"changed_files"`
		Comments     *int       `json:"comments"`
		MergedBy     *struct {
			Login string `json:"login"`
		} `json:"merged_by"`
		Head struct {
			Ref string `json:"ref"`
			Sha string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
			Sha string `json:"sha"`
		} `json:"base"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	} `json:"pull_request"`
	Repository struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// pullRequestSyncInput maps a Gitea pull_request webhook onto the projection
// upsert. Provider lists and detail reads use the same projection fields, so
// webhook-driven updates keep the offline cache complete and consistent.
func pullRequestSyncInput(payload PullRequestPayload, updatedAt time.Time) prSyncInput {
	number := payload.PullRequest.Number
	if number == 0 {
		number = payload.Number
	}
	in := prSyncInput{
		Number: number, Title: payload.PullRequest.Title, Description: payload.PullRequest.Body,
		Branch: payload.PullRequest.Head.Ref, TargetBranch: payload.PullRequest.Base.Ref,
		Author: payload.PullRequest.User.Login, State: payload.PullRequest.State,
		Merged: payload.PullRequest.Merged, MergeSHA: payload.PullRequest.MergeCommitSHA,
		HeadSHA: payload.PullRequest.Head.Sha, BaseSHA: payload.PullRequest.Base.Sha,
		HTMLURL: payload.PullRequest.HTMLURL, CreatedAt: payload.PullRequest.CreatedAt,
		UpdatedAt: updatedAt, Draft: payload.PullRequest.Draft, Mergeable: payload.PullRequest.Mergeable,
		Additions: payload.PullRequest.Additions, Deletions: payload.PullRequest.Deletions,
		ChangedFiles: payload.PullRequest.ChangedFiles, Comments: payload.PullRequest.Comments,
		ClosedAt: payload.PullRequest.ClosedAt,
	}
	if payload.PullRequest.Labels != nil {
		labels := make([]prSyncLabel, 0, len(payload.PullRequest.Labels))
		for _, label := range payload.PullRequest.Labels {
			labels = append(labels, prSyncLabel{
				ID: label.ID, Name: label.Name, Color: label.Color, Description: label.Description,
			})
		}
		in.LabelsJSON, _ = json.Marshal(labels)
	}
	if payload.PullRequest.RequestedReviewers != nil {
		reviewers := make([]string, 0, len(payload.PullRequest.RequestedReviewers))
		seen := map[string]bool{}
		for _, reviewer := range payload.PullRequest.RequestedReviewers {
			login := strings.TrimSpace(reviewer.Login)
			if login == "" || seen[strings.ToLower(login)] {
				continue
			}
			seen[strings.ToLower(login)] = true
			reviewers = append(reviewers, login)
		}
		in.RequestedReviewersJSON, _ = json.Marshal(reviewers)
	}
	teamEntries := append(
		append([]struct {
			Name string `json:"name"`
		}{}, payload.PullRequest.RequestedReviewerTeams...),
		payload.PullRequest.RequestedReviewerTeamsAlt...,
	)
	if payload.PullRequest.RequestedReviewerTeams != nil || payload.PullRequest.RequestedReviewerTeamsAlt != nil {
		teams := make([]string, 0, len(teamEntries))
		seen := map[string]bool{}
		for _, team := range teamEntries {
			name := strings.TrimSpace(team.Name)
			if name == "" || seen[strings.ToLower(name)] {
				continue
			}
			seen[strings.ToLower(name)] = true
			teams = append(teams, name)
		}
		in.RequestedReviewerTeamsJSON, _ = json.Marshal(teams)
	}
	if payload.PullRequest.MergedBy != nil {
		in.MergedBy = strings.TrimSpace(payload.PullRequest.MergedBy.Login)
	}
	mergedAt := payload.PullRequest.MergedAt
	if mergedAt.IsZero() && payload.PullRequest.Merged && payload.PullRequest.ClosedAt != nil {
		mergedAt = *payload.PullRequest.ClosedAt
	}
	if !mergedAt.IsZero() {
		in.MergedAt = &mergedAt
	}
	return in
}

func (h *GiteaHandler) handlePullRequest(ctx context.Context, body []byte) error {
	var payload PullRequestPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("parse pull_request payload: %w", err)
	}
	number := payload.PullRequest.Number
	if number == 0 {
		number = payload.Number
	}
	updatedAt := payload.PullRequest.UpdatedAt
	if payload.PullRequest.MergedAt.After(updatedAt) {
		updatedAt = payload.PullRequest.MergedAt
	}
	if payload.PullRequest.ClosedAt != nil && payload.PullRequest.ClosedAt.After(updatedAt) {
		updatedAt = *payload.PullRequest.ClosedAt
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	if repo, repoErr := resolveWorkspaceRepo(ctx, h.db, "gitea", []string{payload.Repository.FullName, payload.Repository.Name}, ""); repoErr == nil {
		if _, err := syncPullRequest(ctx, h.db, h.events, repo, pullRequestSyncInput(payload, updatedAt)); err != nil {
			return err
		}
	}
	if payload.Action != "closed" || !payload.PullRequest.Merged {
		return nil
	}
	project, err := h.resolveProjectByRepo(ctx, payload.Repository.Name)
	if err != nil {
		return err
	}

	branch := payload.PullRequest.Head.Ref
	var ticketID uuid.UUID
	if matches := branchFeatureRe.FindStringSubmatch(branch); matches != nil {
		if parsed, err := uuid.Parse(matches[1]); err == nil {
			ticketID = parsed
		}
	}

	eventPayload, err := json.Marshal(map[string]interface{}{
		"repository": payload.Repository.Name,
		"branch":     branch,
		"ticket_id":  ticketID,
		"commit_sha": payload.PullRequest.Head.Sha,
		"base_ref":   payload.PullRequest.Base.Ref,
		"merged_at":  time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	if err := h.publish(ctx, project.ID, "git.pr.merged", eventPayload); err != nil {
		return err
	}

	// CD: only promote code whose feature branch passed CI.
	if h.cd != nil && payload.PullRequest.Head.Sha != "" && branch != "" {
		ok, checkErr := h.pipelineSucceeded(ctx, project.ID, branch)
		if checkErr != nil {
			log.Printf("webhook: pipeline lookup failed for %s: %v", branch, checkErr)
		} else if ok {
			commitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			if commitErr := h.cd.CommitManifest(commitCtx, project.ID.String(), payload.PullRequest.Head.Sha, project.RepoName); commitErr != nil {
				log.Printf("webhook: manifest commit failed for project %s: %v", project.ID, commitErr)
			} else if h.watchdog != nil {
				h.watchdog.Track(project.ID.String(), payload.PullRequest.Head.Sha, project.AppName)
			}
		}
	}
	return nil
}

func (h *GiteaHandler) handlePullRequestReview(ctx context.Context, body []byte) error {
	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("parse pull_request_review payload: %w", err)
	}
	repoNames := []string{getString(payload, "repository", "full_name"), getString(payload, "repository", "name")}
	repo, err := resolveWorkspaceRepo(ctx, h.db, "gitea", repoNames, "")
	if err != nil {
		if errors.Is(err, ErrProjectNotFound) {
			return nil
		}
		return err
	}
	action := strings.ToLower(strings.TrimSpace(getString(payload, "action")))
	state := getString(payload, "review", "state")
	dismissed := action == "dismissed" || strings.EqualFold(strings.TrimSpace(state), "dismissed")
	review := mapWebhookReviewState(state, dismissed)
	provisional := review
	if provisional != "approved" && provisional != "changes_requested" {
		provisional = "pending"
	}
	headSHA := getString(payload, "pull_request", "head", "sha")
	commitID := strings.TrimSpace(getString(payload, "review", "commit_id"))
	if commitID == "" {
		commitID = headSHA
	}
	reviewer := strings.TrimSpace(getString(payload, "review", "user", "login"))
	reviewerName := strings.TrimSpace(getString(payload, "review", "user", "full_name"))
	if reviewerName == "" {
		reviewerName = reviewer
	}
	now := time.Now().UTC()
	submittedAt := now
	if raw := strings.TrimSpace(getString(payload, "review", "submitted_at")); raw != "" {
		if parsed, parseErr := time.Parse(time.RFC3339, raw); parseErr == nil {
			submittedAt = parsed
		}
	}
	updatedAt := submittedAt
	if raw := strings.TrimSpace(getString(payload, "review", "updated_at")); raw != "" {
		if parsed, parseErr := time.Parse(time.RFC3339, raw); parseErr == nil {
			updatedAt = parsed
		}
	}
	reviewID, _ := strconv.ParseInt(strings.TrimSpace(getString(payload, "review", "id")), 10, 64)
	prID, err := syncPullRequest(ctx, h.db, h.events, repo, prSyncInput{
		Number:       firstInt(payload, "pull_request", "number"),
		Title:        getString(payload, "pull_request", "title"),
		Description:  getString(payload, "pull_request", "body"),
		Branch:       getString(payload, "pull_request", "head", "ref"),
		TargetBranch: getString(payload, "pull_request", "base", "ref"),
		Author:       getString(payload, "pull_request", "user", "login"),
		State:        getString(payload, "pull_request", "state"),
		HeadSHA:      headSHA,
		ReviewStatus: provisional, UpdatedAt: updatedAt,
	})
	if err != nil {
		return err
	}
	if prID != uuid.Nil && reviewID > 0 {
		if err := upsertProviderReview(ctx, h.db, prID, providerReviewInput{
			ProviderID: reviewID, Reviewer: reviewer, ReviewerName: reviewerName,
			State: state, Body: getString(payload, "review", "body"), CommitSHA: commitID,
			SubmittedAt: submittedAt, UpdatedAt: updatedAt, Dismissed: dismissed,
		}); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Workflow run
// ---------------------------------------------------------------------------

type WorkflowRunPayload struct {
	Action      string `json:"action"`
	WorkflowRun struct {
		ID           int64      `json:"id"`
		RunNumber    int        `json:"run_number"`
		RunAttempt   int        `json:"run_attempt"`
		Name         string     `json:"name"`
		Status       string     `json:"status"`
		Conclusion   string     `json:"conclusion"`
		HeadSHA      string     `json:"head_sha"`
		HeadBranch   string     `json:"head_branch"`
		Event        string     `json:"event"`
		HTMLURL      string     `json:"html_url"`
		StartedAt    *time.Time `json:"started_at"`
		CompletedAt  *time.Time `json:"completed_at"`
		TriggerActor struct {
			Login string `json:"login"`
		} `json:"trigger_actor"`
	} `json:"workflow_run"`
	Repository struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
	} `json:"repository"`
}

func mapPipelineStatus(status, conclusion string) string {
	if status == "in_progress" || status == "queued" || status == "requested" || status == "waiting" {
		return models.PipelineInProgress
	}
	switch conclusion {
	case "success":
		return models.PipelineSuccess
	case "failure":
		return models.PipelineFailure
	case "cancelled":
		return models.PipelineCancelled
	case "timed_out":
		return models.PipelineTimedOut
	default:
		if status == "completed" {
			return models.PipelineFailure
		}
		return models.PipelineInProgress
	}
}

func (h *GiteaHandler) handleWorkflowRun(ctx context.Context, body []byte) error {
	var payload WorkflowRunPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("parse workflow_run payload: %w", err)
	}
	if repo, repoErr := resolveWorkspaceRepo(ctx, h.db, "gitea", []string{payload.Repository.FullName, payload.Repository.Name}, ""); repoErr == nil {
		if _, err := syncBuild(ctx, h.db, h.events, repo, ciSyncInput{
			CommitSHA: payload.WorkflowRun.HeadSHA, Branch: payload.WorkflowRun.HeadBranch,
			Status: payload.WorkflowRun.Status, Conclusion: payload.WorkflowRun.Conclusion,
			ExternalID: fmt.Sprintf("%d", payload.WorkflowRun.ID), Number: fmt.Sprintf("%d", payload.WorkflowRun.RunNumber),
			LogsURL: payload.WorkflowRun.HTMLURL, Provider: "gitea-actions",
			Metadata:     map[string]interface{}{"workflow": payload.WorkflowRun.Name, "action": payload.Action},
			Attempt:      payload.WorkflowRun.RunAttempt,
			TriggerEvent: payload.WorkflowRun.Event,
			TriggerActor: payload.WorkflowRun.TriggerActor.Login,
			StartedAt:    payload.WorkflowRun.StartedAt,
			CompletedAt:  payload.WorkflowRun.CompletedAt,
		}); err != nil {
			return err
		}
	}
	project, err := h.resolveProjectByRepo(ctx, payload.Repository.Name)
	if err != nil {
		return err
	}

	branch := payload.WorkflowRun.HeadBranch
	var ticketID uuid.UUID
	if matches := branchFeatureRe.FindStringSubmatch(branch); matches != nil {
		if parsed, err := uuid.Parse(matches[1]); err == nil {
			ticketID = parsed
		}
	}
	status := mapPipelineStatus(payload.WorkflowRun.Status, payload.WorkflowRun.Conclusion)
	eventPayload, err := json.Marshal(map[string]interface{}{
		"repository":      payload.Repository.Name,
		"branch":          branch,
		"commit_sha":      payload.WorkflowRun.HeadSHA,
		"status":          status,
		"pipeline_status": status,
		"ticket_id":       ticketID,
		"updated_at":      time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	return h.publish(ctx, project.ID, "pipeline.status_changed", eventPayload)
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

func (h *GiteaHandler) publish(ctx context.Context, projectID uuid.UUID, eventType string, payload []byte) error {
	_, err := h.events.Publish(ctx, models.EventEnvelope{
		EventType: eventType, AggregateID: projectID, Payload: payload, CreatedAt: time.Now().UTC(),
	}, 0)
	return err
}

func (h *GiteaHandler) resolveProjectByRepo(ctx context.Context, repoName string) (projectRef, error) {
	var p projectRef
	err := h.db.QueryRow(ctx, `
		SELECT id, repo_name, app_name, default_branch
		FROM projects
		WHERE repo_name = $1 OR name = $1
		ORDER BY (repo_name = $1) DESC
		LIMIT 1`, repoName).Scan(&p.ID, &p.RepoName, &p.AppName, &p.DefaultBranch)
	if errors.Is(err, pgx.ErrNoRows) {
		return projectRef{}, ErrProjectNotFound
	}
	if err != nil {
		return projectRef{}, fmt.Errorf("resolve project by repo %q: %w", repoName, err)
	}
	return p, nil
}

func (h *GiteaHandler) pipelineSucceeded(ctx context.Context, projectID uuid.UUID, branch string) (bool, error) {
	var status string
	err := h.db.QueryRow(ctx, `
		SELECT COALESCE(payload->>'status', payload->>'pipeline_status', '')
		FROM events
		WHERE aggregate_id = $1
		  AND event_type = 'pipeline.status_changed'
		  AND payload->>'branch' = $2
		ORDER BY sequence_id DESC
		LIMIT 1`, projectID, branch).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return status == models.PipelineSuccess, nil
}

func firstHeader(c *gin.Context, names ...string) string {
	for _, name := range names {
		if v := strings.TrimSpace(c.GetHeader(name)); v != "" {
			return v
		}
	}
	return ""
}

func bodyHash(prefix string, body []byte) string {
	sum := sha256.Sum256(append([]byte(prefix), body...))
	return hex.EncodeToString(sum[:])
}

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type apiErrorResponse struct {
	Error apiErrorBody `json:"error"`
}

func apiError(c *gin.Context, status int, code, message string) {
	c.JSON(status, apiErrorResponse{Error: apiErrorBody{Code: code, Message: message}})
}

// computeHMAC is exported for property-based tests.
func computeHMAC(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return fmt.Sprintf("sha256=%s", hex.EncodeToString(mac.Sum(nil)))
}
