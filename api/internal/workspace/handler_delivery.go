package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/metrics"
)

func uuidOrEmpty(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

func oneOf(value string, allowed ...string) bool {
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Repositories, branches and pull requests
// ---------------------------------------------------------------------------

type repositoryRequest struct {
	Provider      string `json:"provider"`
	Name          string `json:"name"`
	URL           string `json:"url"`
	DefaultBranch string `json:"default_branch"`
	ExternalID    string `json:"external_id"`
}

// repositoryNamePattern matches Gitea's repository slug vocabulary. The name is
// interpolated into outbound Gitea API paths, so path separators, whitespace and
// parent-directory names are rejected at the API boundary.
var repositoryNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func validRepositoryName(name string) bool {
	return repositoryNamePattern.MatchString(strings.TrimSpace(name))
}

func (h *Handler) CreateRepository(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	var req repositoryRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Repository name is required")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Repository name is required")
		return
	}
	if !validRepositoryName(req.Name) {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Repository names must start with a letter or digit and contain only letters, digits, dots, hyphens and underscores")
		return
	}
	if req.Provider == "" {
		req.Provider = "gitea"
	}
	if req.DefaultBranch == "" {
		req.DefaultBranch = "main"
	}
	token := randomWebhookToken()
	webhookURL := strings.TrimRight(os.Getenv("SPM_WEBHOOK_BASE_URL"), "/")
	if webhookURL == "" {
		webhookURL = "http://localhost:8080"
	}
	webhookURL += "/api/v1/webhooks/git/" + req.Provider
	var id uuid.UUID
	err := h.store.DB().QueryRow(c.Request.Context(), `
		INSERT INTO git_repositories (project_id, provider, name, url, default_branch, external_id, webhook_token, webhook_url)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (project_id, name) DO UPDATE SET provider=EXCLUDED.provider, url=EXCLUDED.url,
			default_branch=EXCLUDED.default_branch, external_id=EXCLUDED.external_id,
			webhook_token=CASE WHEN git_repositories.webhook_token='' THEN EXCLUDED.webhook_token ELSE git_repositories.webhook_token END,
			webhook_url=EXCLUDED.webhook_url, updated_at=NOW()
		RETURNING id`,
		projectID, req.Provider, req.Name, req.URL, req.DefaultBranch, req.ExternalID, token, webhookURL).Scan(&id)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create repository")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "repository", &id, "created", "Linked repository "+req.Name, nil)
	h.recordAudit(c, projectID, audit.Entry{
		Action: "repository.create", TargetType: "repository", TargetID: id.String(),
		Result: "success", After: map[string]any{"name": req.Name, "provider": req.Provider, "default_branch": req.DefaultBranch},
	})
	c.JSON(http.StatusCreated, gin.H{"id": id, "webhook_token": token, "webhook_url": webhookURL})
}

type rotateWebhookTokenRequest struct {
	OverlapSeconds *int `json:"overlap_seconds"`
}

// RotateRepositoryWebhookToken handles POST
// /projects/:id/repositories/:repoId/webhook-token/rotate. The previous token
// stays valid for the overlap window so a provider can be updated without
// dropping deliveries. The new token is returned exactly once.
func (h *Handler) RotateRepositoryWebhookToken(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	repoID, ok := parseParamID(c, "repoId")
	if !ok {
		return
	}

	var req rotateWebhookTokenRequest
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Request body is not valid JSON")
			return
		}
	}
	overlap := 86400
	if req.OverlapSeconds != nil {
		overlap = *req.OverlapSeconds
	}
	if overlap < 0 || overlap > 604800 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "overlap_seconds must be between 0 and 604800")
		return
	}

	token := randomWebhookToken()
	if token == "" {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to generate a webhook token")
		return
	}

	var expiresAt *time.Time
	var webhookURL string
	err := h.store.DB().QueryRow(c.Request.Context(), `
		UPDATE git_repositories
		SET webhook_token_previous = NULLIF(webhook_token, ''),
		    webhook_token_previous_expires_at =
		        CASE WHEN webhook_token <> '' AND $3 > 0
		             THEN NOW() + ($3 * INTERVAL '1 second')
		             ELSE NULL END,
		    webhook_token = $4,
		    updated_at = NOW()
		WHERE id = $1 AND project_id = $2
		RETURNING webhook_token_previous_expires_at, webhook_url`,
		repoID, projectID, overlap, token).Scan(&expiresAt, &webhookURL)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apiError(c, http.StatusNotFound, "NOT_FOUND", "Repository does not belong to this project")
			return
		}
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to rotate the webhook token")
		return
	}

	h.recordActivity(c.Request.Context(), projectID, actorID(c), "repository", &repoID,
		"webhook_token_rotated", "Rotated the webhook token", nil)
	h.recordAudit(c, projectID, audit.Entry{
		Action: "repository.webhook_token.rotate", TargetType: "repository", TargetID: repoID.String(),
		Result: "success",
		After: map[string]any{
			"overlap_seconds":     overlap,
			"previous_expires_at": expiresAt,
		},
	})

	response := gin.H{"id": repoID, "webhook_token": token, "webhook_url": webhookURL}
	if expiresAt != nil {
		response["previous_token_expires_at"] = expiresAt
	}
	c.JSON(http.StatusOK, response)
}

type branchRequest struct {
	RepositoryID  uuid.UUID  `json:"repository_id"`
	WorkItemID    *uuid.UUID `json:"work_item_id"`
	Name          string     `json:"name"`
	HeadCommitSHA string     `json:"head_commit_sha"`
	CreatedBy     *uuid.UUID `json:"created_by"`
}

func (h *Handler) CreateBranch(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	var req branchRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Branch name is required")
		return
	}
	if req.WorkItemID == nil {
		apiError(c, http.StatusUnprocessableEntity, "TRACEABILITY_ERROR", "A branch must link to a work item")
		return
	}
	if err := h.ensureBelongs(c.Request.Context(), "git_repositories", projectID, req.RepositoryID); err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Repository does not belong to this project")
		return
	}
	if err := h.ensureBelongs(c.Request.Context(), "work_items", projectID, *req.WorkItemID); err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Work item does not belong to this project")
		return
	}
	repoName, defaultBranch, provider, err := h.repositoryRemote(c.Request.Context(), projectID, req.RepositoryID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repository")
		return
	}
	if provider == "gitea" && h.git != nil {
		if err := h.git.CreateBranch(c.Request.Context(), repoName, req.Name, defaultBranch); err != nil {
			if !errors.Is(err, gitengine.ErrBranchExists) {
				apiError(c, http.StatusUnprocessableEntity, "GIT_BRANCH_FAILED", err.Error())
				return
			}
		}
		if sha, lookupErr := h.git.GetRepositoryBranch(c.Request.Context(), repoName, req.Name); lookupErr == nil {
			req.HeadCommitSHA = sha
		}
	}
	var id uuid.UUID
	err = h.store.DB().QueryRow(c.Request.Context(), `
		INSERT INTO git_branches (repository_id, work_item_id, name, head_commit_sha, created_by)
		VALUES ($1,$2,$3,$4,$5) RETURNING id`,
		req.RepositoryID, req.WorkItemID, req.Name, req.HeadCommitSHA, req.CreatedBy).Scan(&id)
	if err != nil {
		apiError(c, http.StatusConflict, "BRANCH_EXISTS", "Branch is already linked to this project")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "branch", &id, "created", "Created branch "+req.Name, nil)
	h.recordAudit(c, projectID, audit.Entry{
		Action: "branch.create", TargetType: "branch", TargetID: id.String(),
		Result: "success", After: map[string]any{"name": req.Name, "repository_id": req.RepositoryID.String()},
	})
	c.JSON(http.StatusCreated, gin.H{"id": id, "name": req.Name, "head_commit_sha": req.HeadCommitSHA})
}

func (h *Handler) repositoryRemote(ctx context.Context, projectID, repositoryID uuid.UUID) (string, string, string, error) {
	var name, defaultBranch, provider string
	err := h.store.DB().QueryRow(ctx, `
		SELECT name, COALESCE(NULLIF(default_branch, ''), 'main'), provider
		FROM git_repositories WHERE id=$1 AND project_id=$2`, repositoryID, projectID).
		Scan(&name, &defaultBranch, &provider)
	return name, defaultBranch, provider, err
}

type pullRequestRequest struct {
	RepositoryID           uuid.UUID  `json:"repository_id"`
	WorkItemID             *uuid.UUID `json:"work_item_id"`
	Number                 int        `json:"number"`
	Title                  string     `json:"title"`
	Description            string     `json:"description"`
	SourceBranchID         *uuid.UUID `json:"source_branch_id"`
	TargetBranch           string     `json:"target_branch"`
	Author                 string     `json:"author"`
	Status                 string     `json:"status"`
	ReviewStatus           string     `json:"review_status"`
	MergeCommitSHA         string     `json:"merge_commit_sha"`
	RequestedReviewers     []string   `json:"requested_reviewers"`
	RequestedReviewerTeams []string   `json:"requested_reviewer_teams"`
}

func (h *Handler) CreatePullRequest(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	var req pullRequestRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Title) == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Pull request title is required")
		return
	}
	if req.WorkItemID == nil {
		apiError(c, http.StatusUnprocessableEntity, "TRACEABILITY_ERROR", "A pull request must link to a work item")
		return
	}
	if req.TargetBranch == "" {
		req.TargetBranch = "main"
	}
	if req.Status == "" {
		req.Status = "open"
	}
	if !oneOf(req.Status, "open", "draft", "merged", "closed") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Pull request status is not valid")
		return
	}
	reviewers, err := normalizeRequestedReviewers(req.RequestedReviewers)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	projectTeams, err := loadReviewTeams(c.Request.Context(), h.store.DB(), projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review teams")
		return
	}
	reviewerTeams, err := canonicalizeReviewTeamTokens(projectTeams, req.RequestedReviewerTeams, true)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	if err := h.ensureBelongs(c.Request.Context(), "git_repositories", projectID, req.RepositoryID); err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Repository does not belong to this project")
		return
	}
	if err := h.ensureBelongs(c.Request.Context(), "work_items", projectID, *req.WorkItemID); err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Work item does not belong to this project")
		return
	}
	if req.SourceBranchID != nil {
		if err := h.ensureBelongs(c.Request.Context(), "git_branches", projectID, *req.SourceBranchID); err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Source branch does not belong to this project")
			return
		}
	}
	actor, err := h.resolveActorProfile(c.Request.Context(), c)
	author := strings.TrimSpace(req.Author)
	var authorArg any
	if err == nil {
		author = actor.Username
		authorArg = actor.ID
	} else if !errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve pull request author")
		return
	}
	if author == "" {
		author = "unknown"
	}

	repoName, _, provider, err := h.repositoryRemote(c.Request.Context(), projectID, req.RepositoryID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repository")
		return
	}
	sourceBranch, sourceHeadSHA, err := h.sourceBranchInfo(c.Request.Context(), projectID, req.RepositoryID, req.SourceBranchID, *req.WorkItemID)
	if err != nil || sourceBranch == "" {
		apiError(c, http.StatusUnprocessableEntity, "TRACEABILITY_ERROR", "Select a source branch created from the linked work item")
		return
	}
	htmlURL := ""
	if provider == "gitea" && h.git != nil {
		result, gitErr := h.git.CreatePullRequest(c.Request.Context(), repoName, req.Title, sourceBranch, req.TargetBranch, req.Description)
		if gitErr != nil {
			apiError(c, http.StatusUnprocessableEntity, "GIT_PR_FAILED", gitErr.Error())
			return
		}
		req.Number = result.Number
		htmlURL = result.HTMLURL
	}
	if req.Number <= 0 {
		apiError(c, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "A pull request number could not be allocated")
		return
	}
	reviewersJSON, _ := json.Marshal(reviewers)
	reviewerTeamsJSON, _ := json.Marshal(reviewerTeams)
	tx, err := h.store.DB().Begin(c.Request.Context())
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create pull request")
		return
	}
	defer tx.Rollback(c.Request.Context())
	var id uuid.UUID
	err = tx.QueryRow(c.Request.Context(), `
		INSERT INTO pull_requests (repository_id, work_item_id, number, title, description, source_branch_id,
		target_branch, author, author_id, status, review_status, merge_commit_sha, head_sha, requested_reviewers,
		requested_reviewer_teams)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'pending',$11,$12,$13::jsonb,$14::jsonb) RETURNING id`,
		req.RepositoryID, req.WorkItemID, req.Number, req.Title, req.Description, req.SourceBranchID,
		req.TargetBranch, author, authorArg, req.Status, req.MergeCommitSHA, sourceHeadSHA,
		reviewersJSON, reviewerTeamsJSON).Scan(&id)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create pull request")
		return
	}
	var assignmentActor *uuid.UUID
	if err == nil && authorArg != nil {
		if id, ok := authorArg.(uuid.UUID); ok {
			assignmentActor = &id
		}
	}
	if assignmentActor == nil {
		assignmentActor = actorID(c)
	}
	if err := reconcilePullRequestAssignments(c.Request.Context(), tx, projectID, id, projectTeams, reviewers, reviewerTeams, assignmentActor); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to assign reviewers")
		return
	}
	if err := tx.Commit(c.Request.Context()); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create pull request")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "pull_request", &id, "created", "Opened PR #"+itoa(req.Number)+": "+req.Title, nil)
	h.recordAudit(c, projectID, audit.Entry{
		Action: "pull_request.create", TargetType: "pull_request", TargetID: id.String(),
		Result: "success", After: map[string]any{
			"number": req.Number, "title": req.Title, "author": author, "source_branch": sourceBranch,
			"target_branch": req.TargetBranch, "head_sha": sourceHeadSHA,
			"requested_reviewers": reviewers, "requested_reviewer_teams": reviewerTeams,
		},
	})
	c.JSON(http.StatusCreated, gin.H{"id": id, "number": req.Number, "html_url": htmlURL, "source_branch": sourceBranch})
}

func (h *Handler) sourceBranchInfo(ctx context.Context, projectID, repositoryID uuid.UUID, branchID *uuid.UUID, workItemID uuid.UUID) (string, string, error) {
	var name, headSHA string
	if branchID != nil {
		err := h.store.DB().QueryRow(ctx, `
			SELECT b.name, COALESCE(b.head_commit_sha, '') FROM git_branches b JOIN git_repositories r ON r.id=b.repository_id
			WHERE b.id=$1 AND b.repository_id=$2 AND r.project_id=$3`, *branchID, repositoryID, projectID).Scan(&name, &headSHA)
		if err == nil {
			return name, headSHA, nil
		}
	}
	err := h.store.DB().QueryRow(ctx, `
		SELECT b.name, COALESCE(b.head_commit_sha, '') FROM git_branches b JOIN git_repositories r ON r.id=b.repository_id
		WHERE b.work_item_id=$1 AND b.repository_id=$2 AND r.project_id=$3
		ORDER BY b.updated_at DESC LIMIT 1`, workItemID, repositoryID, projectID).Scan(&name, &headSHA)
	return name, headSHA, err
}

type pullRequestMergeRequest struct {
	MergeCommitSHA string `json:"merge_commit_sha"`
	Strategy       string `json:"strategy"`
	CommitMessage  string `json:"commit_message"`
	DeleteBranch   *bool  `json:"delete_branch"`
	TargetBranch   string `json:"-"`
}

type pullRequestUpdate struct {
	Title                  string    `json:"title"`
	Description            string    `json:"description"`
	Status                 string    `json:"status"`
	MergeCommitSHA         string    `json:"merge_commit_sha"`
	Strategy               string    `json:"strategy"`
	CommitMessage          string    `json:"commit_message"`
	DeleteBranch           *bool     `json:"delete_branch"`
	TargetBranch           string    `json:"target_branch"`
	RequestedReviewers     *[]string `json:"requested_reviewers"`
	RequestedReviewerTeams *[]string `json:"requested_reviewer_teams"`
}

type pullRequestMergeResult struct {
	ID             uuid.UUID
	Status         string
	Number         int
	MergeCommitSHA string
	Strategy       string
	DeleteBranch   bool
	AlreadyMerged  bool
	MergeBox       *PullRequestMergeBox
}

type pullRequestMergeFailure struct {
	Status   int
	Code     string
	Message  string
	Details  []string
	MergeBox *PullRequestMergeBox
}

func (f *pullRequestMergeFailure) write(c *gin.Context) {
	if f == nil {
		return
	}
	payload := gin.H{"error": errorBody{Code: f.Code, Message: f.Message}}
	if len(f.Details) > 0 {
		payload["details"] = f.Details
	}
	if f.MergeBox != nil {
		payload["merge_box"] = *f.MergeBox
	}
	c.JSON(f.Status, payload)
}

func mergeMetricMethod(raw string) string {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return trimmed
	}
	return MergeMethodMerge
}

func resolveMergeStrategy(requested string, box PullRequestMergeBox) (string, string) {
	trimmed := strings.TrimSpace(requested)
	if trimmed == "" {
		if box.DefaultMergeMethod != "" {
			return box.DefaultMergeMethod, ""
		}
		if len(box.AllowedMergeMethods) > 0 {
			return box.AllowedMergeMethods[0], ""
		}
		return MergeMethodMerge, ""
	}
	method, ok := canonicalMergeMethod(trimmed)
	if !ok {
		return "", fmt.Sprintf("Merge method %q is not supported; allowed methods are %s",
			requested, strings.Join(box.AllowedMergeMethods, ", "))
	}
	for _, allowed := range box.AllowedMergeMethods {
		if allowed == method {
			return method, ""
		}
	}
	return "", fmt.Sprintf("Merge method %q is not allowed by project policy; allowed methods are %s",
		method, strings.Join(box.AllowedMergeMethods, ", "))
}

func mergeBoxWithAddedReason(box PullRequestMergeBox, reason string) PullRequestMergeBox {
	box.Blocked = true
	reasons := append([]string{}, box.Reasons...)
	reasons = append(reasons, reason)
	box.Reasons = reasons
	return box
}

func mergeBoxWithProviderConflict(box PullRequestMergeBox, err error) PullRequestMergeBox {
	box.MergeableKnown = true
	box.Mergeable = false
	box.HasConflicts = true
	return mergeBoxWithAddedReason(box, fmt.Sprintf(
		"Merge conflict: the pull request cannot be merged cleanly; provider reported: %s", err.Error()))
}

func mergeResultPayload(result *pullRequestMergeResult) gin.H {
	payload := gin.H{
		"id": result.ID, "status": result.Status, "number": result.Number,
		"merge_commit_sha": result.MergeCommitSHA, "already_merged": result.AlreadyMerged,
	}
	if result.Strategy != "" {
		payload["strategy"] = result.Strategy
		payload["delete_branch"] = result.DeleteBranch
	}
	if result.MergeBox != nil {
		payload["merge_box"] = *result.MergeBox
	}
	return payload
}

func (h *Handler) executePullRequestMerge(c *gin.Context, projectID, prID uuid.UUID, req pullRequestMergeRequest) (*pullRequestMergeResult, *pullRequestMergeFailure) {
	ctx := c.Request.Context()
	started := time.Now()
	metricMethod := mergeMetricMethod(req.Strategy)
	observe := func(method, result string) {
		metrics.Default().ObservePullRequestMerge(method, result, time.Since(started))
	}

	tx, err := h.store.DB().Begin(ctx)
	if err != nil {
		observe(metricMethod, "failed")
		return nil, &pullRequestMergeFailure{Status: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Message: "Failed to lock pull request for merge"}
	}
	defer tx.Rollback(ctx)

	target, err := h.loadPullRequestTargetWith(ctx, tx, projectID, prID, true)
	if errors.Is(err, pgx.ErrNoRows) {
		observe(metricMethod, "failed")
		return nil, &pullRequestMergeFailure{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "Pull request not found"}
	}
	if err != nil {
		observe(metricMethod, "failed")
		return nil, &pullRequestMergeFailure{Status: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Message: "Failed to load pull request"}
	}
	pr := target.PullRequest
	if pr.Status == "merged" {
		result := &pullRequestMergeResult{
			ID: prID, Status: "merged", Number: pr.Number,
			MergeCommitSHA: pr.MergeCommitSHA, AlreadyMerged: true,
		}
		observe(metricMethod, "already_merged")
		return result, nil
	}

	mergeSHA := firstNonEmptyText(req.MergeCommitSHA, pr.MergeCommitSHA)
	if mergeSHA == "" && pr.SourceBranchID != nil {
		_ = tx.QueryRow(ctx, `SELECT COALESCE(head_commit_sha,'') FROM git_branches WHERE id=$1`, *pr.SourceBranchID).Scan(&mergeSHA)
	}
	mergeSHA = firstNonEmptyText(mergeSHA, pr.HeadSHA)

	mergeBox, err := h.buildPullRequestMergeBox(ctx, projectID, target, mergeSHA)
	if err != nil {
		observe(metricMethod, "failed")
		return nil, &pullRequestMergeFailure{Status: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Message: "Failed to evaluate merge policy"}
	}
	strategy, strategyError := resolveMergeStrategy(req.Strategy, mergeBox)
	if strategyError != "" {
		blockedBox := mergeBoxWithAddedReason(mergeBox, strategyError)
		observe(metricMethod, "blocked")
		return nil, &pullRequestMergeFailure{
			Status:   http.StatusUnprocessableEntity,
			Code:     "MERGE_POLICY_BLOCKED",
			Message:  "Merge blocked: " + strings.Join(blockedBox.Reasons, "; "),
			Details:  blockedBox.Reasons,
			MergeBox: &blockedBox,
		}
	}
	if mergeBox.Blocked {
		resultLabel := "blocked"
		if mergeBox.HasConflicts {
			resultLabel = "conflict"
		}
		observe(strategy, resultLabel)
		return nil, &pullRequestMergeFailure{
			Status:   http.StatusUnprocessableEntity,
			Code:     "MERGE_POLICY_BLOCKED",
			Message:  "Merge blocked: " + strings.Join(mergeBox.Reasons, "; "),
			Details:  mergeBox.Reasons,
			MergeBox: &mergeBox,
		}
	}

	deleteBranch := mergeBox.DeleteBranchOnMerge
	if req.DeleteBranch != nil {
		deleteBranch = *req.DeleteBranch
	}
	if target.Provider == "gitea" && h.git != nil {
		headSHA := firstNonEmptyText(pr.HeadSHA, mergeSHA)
		options := gitengine.MergeRequestOptions{
			Method:       strategy,
			Message:      req.CommitMessage,
			HeadSHA:      headSHA,
			DeleteBranch: &deleteBranch,
		}
		mergeErr := h.git.MergePullRequestWithOptions(ctx, target.RepositoryName, pr.Number, options)
		if mergeErr != nil {
			switch {
			case errors.Is(mergeErr, gitengine.ErrMergeConflict):
				conflictBox := mergeBoxWithProviderConflict(mergeBox, mergeErr)
				observe(strategy, "conflict")
				return nil, &pullRequestMergeFailure{
					Status:   http.StatusUnprocessableEntity,
					Code:     "MERGE_CONFLICT",
					Message:  "Merge conflict: " + mergeErr.Error(),
					Details:  conflictBox.Reasons,
					MergeBox: &conflictBox,
				}
			case errors.Is(mergeErr, gitengine.ErrMergeAlreadyMerged):
				// The provider already merged this PR (for example after a
				// timeout); finish the local transition without merging again.
			default:
				observe(strategy, "failed")
				return nil, &pullRequestMergeFailure{Status: http.StatusUnprocessableEntity, Code: "GIT_MERGE_FAILED", Message: mergeErr.Error()}
			}
		}
		// The merge commit is created by Gitea; use the target branch head as
		// the authoritative SHA so the queued build and traceability evidence
		// point at the commit that is actually on the protected branch.
		targetBranch := firstNonEmptyText(req.TargetBranch, pr.TargetBranch, target.DefaultBranch)
		if sha, lookupErr := h.git.GetRepositoryBranch(ctx, target.RepositoryName, targetBranch); lookupErr == nil && sha != "" {
			mergeSHA = sha
		}
	}

	tag, err := tx.Exec(ctx, `
		UPDATE pull_requests SET status='merged',
			merge_commit_sha=CASE WHEN $3 <> '' THEN $3 ELSE merge_commit_sha END,
			merged_at=COALESCE(merged_at,NOW()), updated_at=NOW()
		WHERE id=$1 AND repository_id IN (SELECT id FROM git_repositories WHERE project_id=$2)`,
		prID, projectID, mergeSHA)
	if err != nil || tag.RowsAffected() == 0 {
		observe(strategy, "failed")
		return nil, &pullRequestMergeFailure{Status: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Message: "Failed to record merge"}
	}
	branchStatus := "merged"
	if deleteBranch {
		branchStatus = "deleted"
	}
	if pr.SourceBranchID != nil {
		_, _ = tx.Exec(ctx, `
			UPDATE git_branches SET status=$2, merged_at=COALESCE(merged_at,NOW()), updated_at=NOW()
			WHERE id=$1`, *pr.SourceBranchID, branchStatus)
	} else if sourceBranch := strings.TrimSpace(pr.SourceBranch); sourceBranch != "" {
		_, _ = tx.Exec(ctx, `
			UPDATE git_branches SET status=$3, merged_at=COALESCE(merged_at,NOW()), updated_at=NOW()
			WHERE repository_id=$1 AND name=$2 AND name <> $4`,
			target.RepositoryID, sourceBranch, branchStatus, firstNonEmptyText(pr.TargetBranch, target.DefaultBranch))
	}
	if pr.WorkItemID != nil {
		_, _ = tx.Exec(ctx, `
			UPDATE work_items
			SET status = CASE WHEN type='bug' THEN 'fixed' ELSE 'in_review' END, updated_at = NOW()
			WHERE id=$1 AND status NOT IN ('done','closed','cancelled','verified','fixed')`, *pr.WorkItemID)
	}
	if err := tx.Commit(ctx); err != nil {
		observe(strategy, "failed")
		return nil, &pullRequestMergeFailure{Status: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Message: "Failed to record merge"}
	}

	// Builds are created only by the Gitea Actions reconciliation path.
	h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "merged",
		"Merged PR #"+itoa(pr.Number), map[string]interface{}{
			"merge_commit_sha": mergeSHA, "strategy": strategy, "delete_branch": deleteBranch,
		})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "pull_request.merge", TargetType: "pull_request", TargetID: prID.String(),
		Result: "success", After: map[string]any{
			"number": pr.Number, "merge_commit_sha": mergeSHA,
			"strategy": strategy, "delete_branch": deleteBranch,
			"approval_count": mergeBox.ApprovalCount, "approvals": mergeBox.Approvals,
		},
	})
	observe(strategy, "merged")
	box := mergeBox
	return &pullRequestMergeResult{
		ID: prID, Status: "merged", Number: pr.Number, MergeCommitSHA: mergeSHA,
		Strategy: strategy, DeleteBranch: deleteBranch, MergeBox: &box,
	}, nil
}

// MergePullRequest merges the remote Gitea pull request and records the outcome.
// Repeated requests for an already-merged PR return the stable merged result
// without calling the provider again, auditing a second merge or double-merging.
func (h *Handler) MergePullRequest(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	var req pullRequestMergeRequest
	_ = c.ShouldBindJSON(&req)
	result, failure := h.executePullRequestMerge(c, projectID, prID, req)
	if failure != nil {
		failure.write(c)
		return
	}
	c.JSON(http.StatusOK, mergeResultPayload(result))
}

func (h *Handler) UpdatePullRequest(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	var req pullRequestUpdate
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	ctx := c.Request.Context()
	target, err := h.loadPullRequestTarget(ctx, projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	pr := target.PullRequest
	if req.Status == "" {
		req.Status = pr.Status
	}
	if req.MergeCommitSHA == "" {
		req.MergeCommitSHA = pr.MergeCommitSHA
	}
	if req.MergeCommitSHA == "" && pr.SourceBranchID != nil {
		_ = h.store.DB().QueryRow(ctx, `SELECT COALESCE(head_commit_sha,'') FROM git_branches WHERE id=$1`, *pr.SourceBranchID).Scan(&req.MergeCommitSHA)
	}
	if req.MergeCommitSHA == "" {
		req.MergeCommitSHA = pr.HeadSHA
	}
	if req.TargetBranch == "" {
		req.TargetBranch = pr.TargetBranch
	}
	if req.TargetBranch == "" {
		req.TargetBranch = "main"
	}
	if !oneOf(req.Status, "open", "draft", "merged", "closed") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Pull request status is not valid")
		return
	}
	reviewers := pr.RequestedReviewers
	if reviewers == nil {
		reviewers = []string{}
	}
	reviewersChanged := false
	if req.RequestedReviewers != nil {
		normalized, err := normalizeRequestedReviewers(*req.RequestedReviewers)
		if err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		reviewersChanged = !sameStringSlices(pr.RequestedReviewers, normalized)
		reviewers = normalized
	}
	projectTeams, err := loadReviewTeams(ctx, h.store.DB(), projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review teams")
		return
	}
	reviewerTeams := pr.RequestedReviewerTeams
	if reviewerTeams == nil {
		reviewerTeams = []string{}
	}
	teamsChanged := false
	if req.RequestedReviewerTeams != nil {
		normalized, err := canonicalizeReviewTeamTokens(projectTeams, *req.RequestedReviewerTeams, true)
		if err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		teamsChanged = !sameStringSlices(pr.RequestedReviewerTeams, normalized)
		reviewerTeams = normalized
	}
	mergeFlow := req.Status == "merged"
	if mergeFlow {
		mergeResult, failure := h.executePullRequestMerge(c, projectID, prID, pullRequestMergeRequest{
			MergeCommitSHA: req.MergeCommitSHA,
			Strategy:       req.Strategy,
			CommitMessage:  req.CommitMessage,
			DeleteBranch:   req.DeleteBranch,
			TargetBranch:   req.TargetBranch,
		})
		if failure != nil {
			failure.write(c)
			return
		}
		req.MergeCommitSHA = mergeResult.MergeCommitSHA
	}
	reviewersJSON, _ := json.Marshal(reviewers)
	reviewerTeamsJSON, _ := json.Marshal(reviewerTeams)
	tx, err := h.store.DB().Begin(ctx)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update pull request")
		return
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE pull_requests SET title=$3, description=$4, status=$5,
		merge_commit_sha=$6, target_branch=$7,
		requested_reviewers=$8::jsonb, requested_reviewer_teams=$9::jsonb, updated_at=NOW()
		WHERE id=$1 AND repository_id=$2`,
		prID, pr.RepositoryID, req.Title, req.Description, req.Status, req.MergeCommitSHA,
		req.TargetBranch, reviewersJSON, reviewerTeamsJSON)
	if err != nil || tag.RowsAffected() == 0 {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update pull request")
		return
	}
	if err := reconcilePullRequestAssignments(ctx, tx, projectID, prID, projectTeams, reviewers, reviewerTeams, actorID(c)); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update reviewer assignments")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update pull request")
		return
	}

	if reviewersChanged || teamsChanged {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "pull_request.reviewers.assigned", TargetType: "pull_request", TargetID: prID.String(),
			Result: "success", After: map[string]any{
				"requested_reviewers": reviewers, "requested_reviewer_teams": reviewerTeams,
			},
		})
		h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "reviewers_assigned",
			"Updated requested reviewers on PR #"+itoa(pr.Number),
			map[string]any{"requested_reviewers": reviewers, "requested_reviewer_teams": reviewerTeams})
	}
	reviewStatus := pr.ReviewStatus
	if recomputed, statusErr := recomputePullRequestReviewStatus(ctx, h.store.DB(), prID); statusErr == nil {
		reviewStatus = recomputed
	}
	// Builds are created only by the Gitea Actions reconciliation path. A merge
	// already records its own activity/audit entry; idempotent PUT repeats do not
	// emit a generic "updated" event for the same merge.
	if !mergeFlow {
		h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "updated",
			"PR #"+itoa(pr.Number)+" is now "+req.Status, map[string]interface{}{"status": req.Status})
	}
	c.JSON(http.StatusOK, gin.H{"id": prID, "status": req.Status, "review_status": reviewStatus})
}

func sameStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Builds
// ---------------------------------------------------------------------------

type buildRequest struct {
	RepositoryID *uuid.UUID             `json:"repository_id"`
	CommitSHA    string                 `json:"commit_sha"`
	Branch       string                 `json:"branch"`
	Provider     string                 `json:"provider"`
	ExternalID   string                 `json:"external_id"`
	Number       string                 `json:"number"`
	Status       string                 `json:"status"`
	LogsURL      string                 `json:"logs_url"`
	Metadata     map[string]interface{} `json:"metadata"`
	TriggeredBy  *uuid.UUID             `json:"triggered_by"`
}

func (h *Handler) CreateBuild(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	var req buildRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	if req.Status == "" {
		req.Status = "queued"
	}
	if !oneOf(req.Status, "queued", "running", "success", "failure", "cancelled", "timed_out") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Build status is not valid")
		return
	}
	if req.Provider == "" {
		req.Provider = "generic"
	}
	if req.RepositoryID != nil {
		if err := h.ensureBelongs(c.Request.Context(), "git_repositories", projectID, *req.RepositoryID); err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Repository does not belong to this project")
			return
		}
	}
	var startedAt interface{}
	if req.Status == "running" || req.Status == "success" || req.Status == "failure" {
		startedAt = time.Now().UTC()
	}
	metadata := req.Metadata
	if metadata == nil {
		metadata = map[string]interface{}{}
	}
	var id uuid.UUID
	err := h.store.DB().QueryRow(c.Request.Context(), `
		INSERT INTO builds (project_id, repository_id, commit_sha, branch, provider, external_id, number,
		status, logs_url, metadata, triggered_by, started_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING id`,
		projectID, req.RepositoryID, req.CommitSHA, req.Branch, req.Provider, req.ExternalID,
		req.Number, req.Status, req.LogsURL, metadata, req.TriggeredBy, startedAt).Scan(&id)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create build")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "build", &id, "created", "Build "+req.Number+" is "+req.Status, nil)
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

type buildUpdate struct {
	Status     string `json:"status"`
	LogsURL    string `json:"logs_url"`
	ExternalID string `json:"external_id"`
	Number     string `json:"number"`
}

func (h *Handler) UpdateBuild(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	buildID, ok := parseParamID(c, "buildId")
	if !ok {
		return
	}
	var req buildUpdate
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	if req.Status == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Build status is required")
		return
	}
	if !oneOf(req.Status, "queued", "running", "success", "failure", "cancelled", "timed_out") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Build status is not valid")
		return
	}
	var completedAt interface{}
	if req.Status == "success" || req.Status == "failure" || req.Status == "cancelled" || req.Status == "timed_out" {
		completedAt = time.Now().UTC()
	}
	tag, err := h.store.DB().Exec(c.Request.Context(), `
		UPDATE builds SET status=$3, logs_url=COALESCE(NULLIF($4,''), logs_url),
		external_id=COALESCE(NULLIF($5,''), external_id), number=COALESCE(NULLIF($6,''), number),
		completed_at=COALESCE($7, completed_at), updated_at=NOW()
		WHERE id=$1 AND project_id=$2`, buildID, projectID, req.Status, req.LogsURL, req.ExternalID, req.Number, completedAt)
	if err != nil || tag.RowsAffected() == 0 {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Build not found")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "build", &buildID, "status_changed", "Build is now "+req.Status, map[string]interface{}{"status": req.Status})
	c.JSON(http.StatusOK, gin.H{"id": buildID, "status": req.Status})
}

// ---------------------------------------------------------------------------
// Environments, deployments and health checks
// ---------------------------------------------------------------------------

type environmentRequest struct {
	Name              string   `json:"name"`
	Type              string   `json:"type"`
	URL               string   `json:"url"`
	HealthCheckURL    string   `json:"health_check_url"`
	DeployStrategy    string   `json:"deploy_strategy"`
	RequiresApproval  bool     `json:"requires_approval"`
	RequiredApprovals *int     `json:"required_approvals"`
	ApproverRoles     []string `json:"approver_roles"`
	AllowSelfApproval bool     `json:"allow_self_approval"`
	Position          int      `json:"position"`
}

func (h *Handler) CreateEnvironment(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	var req environmentRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Environment name is required")
		return
	}
	if req.Type == "" {
		req.Type = "custom"
	}
	if !oneOf(req.Type, "development", "staging", "production", "custom") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Environment type is not valid")
		return
	}
	// Developers hold delivery.deploy for non-production environments only.
	if req.Type == "production" && auth.ProjectRoleFrom(c) == auth.ProjectRoleDeveloper {
		apiError(c, http.StatusForbidden, "FORBIDDEN", "Developers can manage non-production environments only")
		return
	}
	required := 0
	if req.RequiredApprovals != nil {
		required = *req.RequiredApprovals
	}
	if req.RequiresApproval && required == 0 {
		required = 1
	}
	if required < 0 || required > 20 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Required approvals must be between 0 and 20")
		return
	}
	roles, err := normalizeApproverRoles(req.ApproverRoles)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rolesJSON, _ := json.Marshal(roles)
	requiresApproval := required > 0
	if req.DeployStrategy == "" {
		req.DeployStrategy = "rolling"
	}
	var id uuid.UUID
	err = h.store.DB().QueryRow(c.Request.Context(), `
		INSERT INTO environments (project_id, name, type, url, health_check_url, deploy_strategy,
			requires_approval, required_approvals, approver_roles, allow_self_approval, position)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$11) RETURNING id`,
		projectID, req.Name, req.Type, req.URL, req.HealthCheckURL, req.DeployStrategy,
		requiresApproval, required, rolesJSON, req.AllowSelfApproval, req.Position).Scan(&id)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create environment")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "environment", &id, "created", "Created environment "+req.Name, nil)
	h.recordAudit(c, projectID, audit.Entry{
		Action: "environment.create", TargetType: "environment", TargetID: id.String(),
		Result: "success", After: map[string]any{
			"name": req.Name, "type": req.Type, "required_approvals": required,
			"approver_roles": roles, "allow_self_approval": req.AllowSelfApproval,
		},
	})
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

type deploymentRequest struct {
	EnvironmentID uuid.UUID              `json:"environment_id"`
	BuildID       *uuid.UUID             `json:"build_id"`
	ReleaseID     *uuid.UUID             `json:"release_id"`
	Status        string                 `json:"status"`
	HealthStatus  string                 `json:"health_status"`
	Version       string                 `json:"version"`
	ArgoApp       string                 `json:"argo_app"`
	ArgoRevision  string                 `json:"argo_revision"`
	Metadata      map[string]interface{} `json:"metadata"`
	DeployedBy    *uuid.UUID             `json:"deployed_by"`
}

func (h *Handler) CreateDeployment(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	var req deploymentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	if req.EnvironmentID == uuid.Nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Deployment environment is required")
		return
	}
	if err := h.ensureBelongs(c.Request.Context(), "environments", projectID, req.EnvironmentID); err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Environment does not belong to this project")
		return
	}
	if req.BuildID == nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A deployment must reference a build")
		return
	}
	if err := h.ensureBelongs(c.Request.Context(), "builds", projectID, *req.BuildID); err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Build does not belong to this project")
		return
	}
	var environmentType string
	if err := h.store.DB().QueryRow(c.Request.Context(), `SELECT type FROM environments WHERE id=$1`, req.EnvironmentID).Scan(&environmentType); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load environment")
		return
	}
	if environmentType == "production" && req.ReleaseID == nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A production deployment must reference a release")
		return
	}
	if req.ReleaseID != nil {
		if err := h.ensureBelongs(c.Request.Context(), "releases", projectID, *req.ReleaseID); err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Release does not belong to this project")
			return
		}
	}
	if req.Status == "" {
		req.Status = "queued"
	}
	if !oneOf(req.Status, "queued", "deploying", "verifying", "healthy", "degraded", "failed", "rolled_back", "cancelled") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Deployment status is not valid")
		return
	}
	if req.HealthStatus == "" {
		req.HealthStatus = "unknown"
	}
	if !oneOf(req.HealthStatus, "unknown", "healthy", "degraded", "unhealthy") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Health status is not valid")
		return
	}
	if req.Status == "healthy" && h.healthCheckRequired(c.Request.Context(), projectID) {
		apiError(c, http.StatusUnprocessableEntity, "HEALTH_CHECK_REQUIRED", "Start the deployment first, then record a healthy health check")
		return
	}
	var previous *uuid.UUID
	var prev uuid.UUID
	err := h.store.DB().QueryRow(c.Request.Context(), `
		SELECT id FROM deployments WHERE project_id=$1 AND environment_id=$2 ORDER BY created_at DESC LIMIT 1`,
		projectID, req.EnvironmentID).Scan(&prev)
	if err == nil {
		previous = &prev
	}
	var startedAt interface{}
	if req.Status != "queued" {
		startedAt = time.Now().UTC()
	}
	metadata := req.Metadata
	if metadata == nil {
		metadata = map[string]interface{}{}
	}
	var id uuid.UUID
	if req.ArgoApp == "" {
		req.ArgoApp = ""
	}
	err = h.store.DB().QueryRow(c.Request.Context(), `
		INSERT INTO deployments (project_id, environment_id, build_id, release_id, status, health_status,
		version, argo_app, argo_revision, metadata, deployed_by, previous_deployment_id, started_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING id`,
		projectID, req.EnvironmentID, req.BuildID, req.ReleaseID, req.Status, req.HealthStatus,
		req.Version, req.ArgoApp, req.ArgoRevision, metadata, req.DeployedBy, previous, startedAt).Scan(&id)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create deployment")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "deployment", &id, "created",
		"Deployment "+req.Version+" is "+req.Status, map[string]interface{}{"environment_id": req.EnvironmentID})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "deployment.create", TargetType: "deployment", TargetID: id.String(),
		Result: "success", After: map[string]any{
			"environment_id": req.EnvironmentID.String(), "status": req.Status,
			"version": req.Version, "release_id": uuidOrEmpty(req.ReleaseID),
		},
	})
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

type deploymentUpdate struct {
	Status       string                 `json:"status"`
	HealthStatus string                 `json:"health_status"`
	Version      string                 `json:"version"`
	ArgoApp      string                 `json:"argo_app"`
	ArgoRevision string                 `json:"argo_revision"`
	Metadata     map[string]interface{} `json:"metadata"`
}

func (h *Handler) healthCheckRequired(ctx context.Context, projectID uuid.UUID) bool {
	var raw []byte
	if err := h.store.DB().QueryRow(ctx, `SELECT COALESCE(settings,'{}'::jsonb) FROM projects WHERE id=$1`, projectID).Scan(&raw); err != nil {
		return false
	}
	var settings struct {
		RequireHealthCheck bool `json:"require_health_check"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return false
	}
	return settings.RequireHealthCheck
}

func (h *Handler) hasHealthyCheck(ctx context.Context, deploymentID uuid.UUID) bool {
	var exists bool
	_ = h.store.DB().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM health_checks WHERE deployment_id=$1 AND status='healthy')`, deploymentID).Scan(&exists)
	return exists
}

func (h *Handler) UpdateDeployment(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	deploymentID, ok := parseParamID(c, "deploymentId")
	if !ok {
		return
	}
	var req deploymentUpdate
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	if req.Status != "" && !oneOf(req.Status, "queued", "deploying", "verifying", "healthy", "degraded", "failed", "rolled_back", "cancelled") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Deployment status is not valid")
		return
	}
	if req.HealthStatus != "" && !oneOf(req.HealthStatus, "unknown", "healthy", "degraded", "unhealthy") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Health status is not valid")
		return
	}
	if req.Status == "healthy" && h.healthCheckRequired(c.Request.Context(), projectID) && !h.hasHealthyCheck(c.Request.Context(), deploymentID) {
		apiError(c, http.StatusUnprocessableEntity, "HEALTH_CHECK_REQUIRED", "A healthy health check must be recorded before this deployment can be completed")
		return
	}
	var completedAt interface{}
	if req.Status == "healthy" || req.Status == "failed" || req.Status == "degraded" || req.Status == "rolled_back" || req.Status == "cancelled" {
		completedAt = time.Now().UTC()
	}
	tag, err := h.store.DB().Exec(c.Request.Context(), `
		UPDATE deployments SET status=COALESCE(NULLIF($3,''), status),
		health_status=COALESCE(NULLIF($4,''), health_status),
		version=COALESCE(NULLIF($5,''), version),
		argo_app=COALESCE(NULLIF($6,''), argo_app),
		argo_revision=COALESCE(NULLIF($7,''), argo_revision),
		metadata=CASE WHEN COALESCE($8::jsonb, '{}'::jsonb) = '{}'::jsonb THEN metadata ELSE $8 END,
		completed_at=COALESCE($9, completed_at), updated_at=NOW()
		WHERE id=$1 AND project_id=$2`, deploymentID, projectID, req.Status, req.HealthStatus, req.Version,
		req.ArgoApp, req.ArgoRevision, req.Metadata, completedAt)
	if err != nil || tag.RowsAffected() == 0 {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Deployment not found")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "deployment", &deploymentID, "status_changed",
		"Deployment is now "+req.Status, map[string]interface{}{"status": req.Status})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "deployment.status", TargetType: "deployment", TargetID: deploymentID.String(),
		Result: "success", After: map[string]any{"status": req.Status, "health_status": req.HealthStatus},
	})
	c.JSON(http.StatusOK, gin.H{"id": deploymentID, "status": req.Status})
}

type healthCheckRequest struct {
	URL        string                 `json:"url"`
	Status     string                 `json:"status"`
	HTTPStatus *int                   `json:"http_status"`
	LatencyMS  *int                   `json:"latency_ms"`
	Details    map[string]interface{} `json:"details"`
}

func (h *Handler) CreateHealthCheck(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	deploymentID, ok := parseParamID(c, "deploymentId")
	if !ok {
		return
	}
	var req healthCheckRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	if req.Status == "" {
		req.Status = "unknown"
	}
	if !oneOf(req.Status, "unknown", "healthy", "degraded", "unhealthy") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Health check status is not valid")
		return
	}
	var exists bool
	if err := h.store.DB().QueryRow(c.Request.Context(), `SELECT EXISTS (SELECT 1 FROM deployments WHERE id=$1 AND project_id=$2)`, deploymentID, projectID).Scan(&exists); err != nil || !exists {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Deployment not found")
		return
	}
	details := req.Details
	if details == nil {
		details = map[string]interface{}{}
	}
	var id uuid.UUID
	err := h.store.DB().QueryRow(c.Request.Context(), `
		INSERT INTO health_checks (deployment_id, url, status, http_status, latency_ms, details)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		deploymentID, req.URL, req.Status, req.HTTPStatus, req.LatencyMS, details).Scan(&id)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create health check")
		return
	}
	deployStatus := ""
	switch req.Status {
	case "healthy":
		deployStatus = "healthy"
	case "degraded", "unhealthy":
		deployStatus = "degraded"
	}
	if deployStatus != "" {
		_, _ = h.store.DB().Exec(c.Request.Context(), `
			UPDATE deployments SET health_status=$2, status=$3,
			completed_at=CASE WHEN $4 THEN NOW() ELSE completed_at END, updated_at=NOW()
			WHERE id=$1`, deploymentID, req.Status, deployStatus, req.Status == "healthy")
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "health_check", &id, "recorded",
		"Health check is "+req.Status, map[string]interface{}{"deployment_id": deploymentID, "status": req.Status})
	c.JSON(http.StatusCreated, gin.H{"id": id, "deployment_status": deployStatus})
}

// ---------------------------------------------------------------------------
// Generic links
// ---------------------------------------------------------------------------

type linkRequest struct {
	SourceType string    `json:"source_type"`
	SourceID   uuid.UUID `json:"source_id"`
	TargetType string    `json:"target_type"`
	TargetID   uuid.UUID `json:"target_id"`
	LinkType   string    `json:"link_type"`
}

func (h *Handler) CreateLink(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	var req linkRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	if req.SourceType == "" || req.TargetType == "" || req.SourceID == uuid.Nil || req.TargetID == uuid.Nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Source and target type/id are required")
		return
	}
	if req.SourceID == req.TargetID && req.SourceType == req.TargetType {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "An artifact cannot link to itself")
		return
	}
	if req.LinkType == "" {
		req.LinkType = "related"
	}
	var id uuid.UUID
	err := h.store.DB().QueryRow(c.Request.Context(), `
		INSERT INTO artifact_links (project_id, source_type, source_id, target_type, target_id, link_type, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (project_id, source_type, source_id, target_type, target_id, link_type) DO UPDATE SET link_type=EXCLUDED.link_type
		RETURNING id`,
		projectID, req.SourceType, req.SourceID, req.TargetType, req.TargetID, req.LinkType, actorID(c)).Scan(&id)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create link")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "link", &id, "created",
		"Linked "+req.SourceType+" to "+req.TargetType, map[string]interface{}{"link_type": req.LinkType})
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

func (h *Handler) DeleteLink(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	linkID, ok := parseParamID(c, "linkId")
	if !ok {
		return
	}
	tag, err := h.store.DB().Exec(c.Request.Context(), `DELETE FROM artifact_links WHERE id=$1 AND project_id=$2`, linkID, projectID)
	if err != nil || tag.RowsAffected() == 0 {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Link not found")
		return
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "link", &linkID, "deleted", "Deleted traceability link", nil)
	c.JSON(http.StatusOK, gin.H{"id": linkID})
}

func randomWebhookToken() string {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(raw[:])
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	negative := n < 0
	if negative {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if negative {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
