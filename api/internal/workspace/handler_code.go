package workspace

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/reposync"
)

// The Code workspace is deliberately served through SPM. Gitea remains the
// internal Git engine, but every read is authorized against the SPM project
// membership and executed with the server-side service token. Live provider
// reads fall back to the synchronized inventory cache when Gitea is
// unavailable; the response marks that fallback with source=cache.

type repositoryTarget struct {
	projectID     uuid.UUID
	repoID        uuid.UUID
	name          string
	defaultBranch string
	provider      string
}

func (h *Handler) requireGit(c *gin.Context) bool {
	if h.git == nil {
		apiError(c, http.StatusServiceUnavailable, "GIT_UNAVAILABLE", "Git integration is not configured")
		return false
	}
	return true
}

func (h *Handler) resolveRepository(c *gin.Context) (repositoryTarget, bool) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return repositoryTarget{}, false
	}
	repoID, ok := parseParamID(c, "repoId")
	if !ok {
		return repositoryTarget{}, false
	}
	name, defaultBranch, provider, err := h.repositoryRemote(c.Request.Context(), projectID, repoID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Repository not found")
		return repositoryTarget{}, false
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repository")
		return repositoryTarget{}, false
	}
	return repositoryTarget{
		projectID: projectID, repoID: repoID, name: name,
		defaultBranch: defaultBranch, provider: provider,
	}, true
}

func requireGiteaProvider(c *gin.Context, provider string) bool {
	if provider != "gitea" {
		apiError(c, http.StatusUnprocessableEntity, "GIT_PROVIDER_UNSUPPORTED", "Repository browsing is available for Gitea repositories")
		return false
	}
	return true
}

func (h *Handler) requireGiteaRepository(c *gin.Context, provider string) bool {
	if !requireGiteaProvider(c, provider) {
		return false
	}
	if !h.requireGit(c) {
		return false
	}
	return true
}

func gitReadError(c *gin.Context, err error) {
	message := err.Error()
	if strings.Contains(message, "status 404") {
		apiError(c, http.StatusNotFound, "REPOSITORY_NOT_FOUND", "The repository or ref does not exist in the Git engine. Repair the repository and try again.")
		return
	}
	if strings.Contains(message, "GITEA_API_TOKEN") {
		apiError(c, http.StatusBadGateway, "GIT_AUTH_FAILED", message)
		return
	}
	apiError(c, http.StatusBadGateway, "GIT_READ_FAILED", message)
}

func parsePageLimit(c *gin.Context, defaultLimit, maxLimit int) (int, int) {
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(c.DefaultQuery("limit", strconv.Itoa(defaultLimit)))
	if err != nil || limit < 1 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	return page, limit
}

const (
	defaultTreePageSize = 200
	maxTreePageSize     = 500
)

// paginateTreeEntries makes directory listings bounded even when a repository
// has 10,000 files in one directory. The provider listing is already lazy per
// directory; this caps the response and gives the UI server-side search and
// load-more navigation.
func paginateTreeEntries(entries []gitengine.RepositoryContentEntry, query string, offset, limit int) ([]gitengine.RepositoryContentEntry, int, bool) {
	if limit < 1 || limit > maxTreePageSize {
		limit = defaultTreePageSize
	}
	if offset < 0 {
		offset = 0
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	filtered := entries
	if needle != "" {
		filtered = make([]gitengine.RepositoryContentEntry, 0)
		for _, entry := range entries {
			if strings.Contains(strings.ToLower(entry.Name), needle) ||
				strings.Contains(strings.ToLower(entry.Path), needle) {
				filtered = append(filtered, entry)
			}
		}
	}
	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := make([]gitengine.RepositoryContentEntry, end-offset)
	copy(page, filtered[offset:end])
	return page, total, end < total
}

// GetRepositoryTree handles GET /projects/:id/repositories/:repoId/tree.
func (h *Handler) GetRepositoryTree(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok || !h.requireGiteaRepository(c, target.provider) {
		return
	}
	ref := strings.TrimSpace(c.Query("ref"))
	if ref == "" {
		ref = target.defaultBranch
	}
	path := strings.Trim(c.Query("path"), "/")
	entries, err := h.git.ListRepositoryContents(c.Request.Context(), target.name, ref, path)
	if err != nil {
		gitReadError(c, err)
		return
	}
	offset, err := strconv.Atoi(c.DefaultQuery("offset", "0"))
	if err != nil || offset < 0 {
		offset = 0
	}
	limit, err := strconv.Atoi(c.DefaultQuery("limit", strconv.Itoa(defaultTreePageSize)))
	if err != nil || limit < 1 {
		limit = defaultTreePageSize
	}
	if limit > maxTreePageSize {
		limit = maxTreePageSize
	}
	page, total, hasMore := paginateTreeEntries(entries, c.Query("q"), offset, limit)
	c.JSON(http.StatusOK, gin.H{
		"ref": ref, "path": path, "entries": page, "total": total,
		"offset": offset, "limit": limit, "has_more": hasMore,
	})
}

// GetRepositoryFile handles GET /projects/:id/repositories/:repoId/blob.
func (h *Handler) GetRepositoryFile(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok || !h.requireGiteaRepository(c, target.provider) {
		return
	}
	path := strings.Trim(c.Query("path"), "/")
	if path == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A file path is required")
		return
	}
	ref := strings.TrimSpace(c.Query("ref"))
	if ref == "" {
		ref = target.defaultBranch
	}
	file, err := h.git.GetRepositoryFile(c.Request.Context(), target.name, ref, path)
	if err != nil {
		gitReadError(c, err)
		return
	}
	c.JSON(http.StatusOK, file)
}

// GetRepositoryBlame handles GET /projects/:id/repositories/:repoId/blame.
// Attribution is derived from provider history and diffs, so the provider
// remains the read-only source and no local git clone is required.
func (h *Handler) GetRepositoryBlame(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok || !h.requireGiteaRepository(c, target.provider) {
		return
	}
	path := strings.Trim(c.Query("path"), "/")
	if path == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A file path is required")
		return
	}
	ref := strings.TrimSpace(c.Query("ref"))
	if ref == "" {
		ref = target.defaultBranch
	}
	file, err := h.git.GetRepositoryFile(c.Request.Context(), target.name, ref, path)
	if err != nil {
		gitReadError(c, err)
		return
	}
	if file.Type != "file" || file.Binary || file.TooLarge {
		apiError(c, http.StatusUnprocessableEntity, "FILE_UNVIEWABLE", "Blame is only available for text files up to 1 MB")
		return
	}
	blame, err := h.git.GetRepositoryBlame(c.Request.Context(), target.name, ref, path, file.Content)
	if err != nil {
		gitReadError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ref": ref, "path": path, "sha": file.SHA, "lines": blame.Lines, "partial": blame.Partial,
	})
}

// GetRepositoryRaw handles GET /projects/:id/repositories/:repoId/raw and
// proxies an authenticated download of any size (including binary files).
func (h *Handler) GetRepositoryRaw(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok || !h.requireGiteaRepository(c, target.provider) {
		return
	}
	path := strings.Trim(c.Query("path"), "/")
	if path == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A file path is required")
		return
	}
	ref := strings.TrimSpace(c.Query("ref"))
	if ref == "" {
		ref = target.defaultBranch
	}
	raw, err := h.git.GetRepositoryRaw(c.Request.Context(), target.name, ref, path)
	if err != nil {
		gitReadError(c, err)
		return
	}
	defer raw.Body.Close()
	contentType := raw.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	filename := raw.Name
	if filename == "" {
		filename = "download"
	}
	c.Header("Content-Type", contentType)
	if raw.ContentLength >= 0 {
		c.Header("Content-Length", strconv.FormatInt(raw.ContentLength, 10))
	}
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Status(http.StatusOK)
	_, _ = io.Copy(c.Writer, raw.Body)
}

// GetRepositoryCommits handles GET /projects/:id/repositories/:repoId/commits.
// The provider page is returned with explicit pagination metadata. If Gitea is
// unavailable, the synchronized default-branch cache is served instead.
func (h *Handler) GetRepositoryCommits(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok || !requireGiteaProvider(c, target.provider) {
		return
	}
	ref := strings.TrimSpace(c.Query("ref"))
	if ref == "" {
		ref = target.defaultBranch
	}
	path := strings.Trim(c.Query("path"), "/")
	page, limit := parsePageLimit(c, 30, 100)
	source := "provider"
	var commits []gitengine.RepositoryCommit
	var hasMore bool
	var providerErr error
	if h.git == nil {
		providerErr = errors.New("Git integration is not configured")
	} else if path != "" {
		commits, hasMore, providerErr = h.git.ListRepositoryCommitsForPathPage(
			c.Request.Context(), target.name, ref, path, page, limit)
	} else {
		commits, hasMore, providerErr = h.git.ListRepositoryCommitsPage(
			c.Request.Context(), target.name, ref, page, limit)
	}
	if providerErr != nil && path == "" {
		cached, cachedMore, available := h.cachedCommits(c.Request.Context(), target, ref, page, limit)
		if available {
			commits, hasMore, source = cached, cachedMore, "cache"
			providerErr = nil
		}
	}
	if providerErr != nil {
		if h.git == nil {
			apiError(c, http.StatusServiceUnavailable, "GIT_UNAVAILABLE", "Git integration is not configured")
			return
		}
		gitReadError(c, providerErr)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ref": ref, "path": path, "commits": commits, "page": page, "limit": limit,
		"has_more": hasMore, "source": source,
	})
}

func (h *Handler) cachedCommits(ctx context.Context, target repositoryTarget, ref string, page, limit int) ([]gitengine.RepositoryCommit, bool, bool) {
	if ref != "" && ref != target.defaultBranch {
		return nil, false, false
	}
	offset := (page - 1) * limit
	rows, err := h.store.DB().Query(ctx, `
		SELECT sha, COALESCE(message, ''), COALESCE(author_name, ''), COALESCE(author_email, ''),
		       committed_at
		FROM git_commits
		WHERE repository_id = $1 AND (branch_name = $2 OR branch_name = '')
		ORDER BY committed_at DESC, sha
		LIMIT $3 OFFSET $4`, target.repoID, target.defaultBranch, limit+1, offset)
	if err != nil {
		return nil, false, false
	}
	defer rows.Close()
	commits := make([]gitengine.RepositoryCommit, 0)
	for rows.Next() {
		var commit gitengine.RepositoryCommit
		if err := rows.Scan(&commit.SHA, &commit.Message, &commit.AuthorName,
			&commit.AuthorEmail, &commit.CommittedAt); err != nil {
			return nil, false, false
		}
		commits = append(commits, commit)
	}
	if rows.Err() != nil {
		return nil, false, false
	}
	hasMore := len(commits) > limit
	if hasMore {
		commits = commits[:limit]
	}
	return commits, hasMore, len(commits) > 0
}

// GetRepositoryBranches handles GET /projects/:id/repositories/:repoId/branches
// with provider pagination and a synchronized cache fallback.
func (h *Handler) GetRepositoryBranches(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok || !requireGiteaProvider(c, target.provider) {
		return
	}
	page, limit := parsePageLimit(c, 50, 100)
	source := "provider"
	var branches []gitengine.RepositoryBranch
	var hasMore bool
	var providerErr error
	if h.git == nil {
		providerErr = errors.New("Git integration is not configured")
	} else {
		branches, hasMore, providerErr = h.git.ListRepositoryBranchesPage(
			c.Request.Context(), target.name, page, limit)
	}
	if providerErr != nil {
		cached, cachedMore, available := h.cachedBranches(c.Request.Context(), target, page, limit)
		if !available {
			if h.git == nil {
				apiError(c, http.StatusServiceUnavailable, "GIT_UNAVAILABLE", "Git integration is not configured")
				return
			}
			gitReadError(c, providerErr)
			return
		}
		branches, hasMore, source = cached, cachedMore, "cache"
	}
	c.JSON(http.StatusOK, gin.H{
		"branches": branches, "page": page, "limit": limit,
		"has_more": hasMore, "source": source,
	})
}

func (h *Handler) cachedBranches(ctx context.Context, target repositoryTarget, page, limit int) ([]gitengine.RepositoryBranch, bool, bool) {
	offset := (page - 1) * limit
	rows, err := h.store.DB().Query(ctx, `
		SELECT name, COALESCE(head_commit_sha, ''), COALESCE(commit_message, ''), protected, updated_at
		FROM git_branches
		WHERE repository_id = $1 AND status <> 'deleted'
		ORDER BY updated_at DESC, name
		LIMIT $2 OFFSET $3`, target.repoID, limit+1, offset)
	if err != nil {
		return nil, false, false
	}
	defer rows.Close()
	branches := make([]gitengine.RepositoryBranch, 0)
	for rows.Next() {
		var branch gitengine.RepositoryBranch
		if err := rows.Scan(&branch.Name, &branch.CommitSHA, &branch.CommitMessage,
			&branch.Protected, &branch.UpdatedAt); err != nil {
			return nil, false, false
		}
		branches = append(branches, branch)
	}
	if rows.Err() != nil {
		return nil, false, false
	}
	hasMore := len(branches) > limit
	if hasMore {
		branches = branches[:limit]
	}
	return branches, hasMore, len(branches) > 0
}

// GetRepositoryTags handles GET /projects/:id/repositories/:repoId/tags. Tags
// are served from the synchronized provider inventory with keyset-free page
// windows so large tag sets remain bounded.
func (h *Handler) GetRepositoryTags(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok {
		return
	}
	page, limit := parsePageLimit(c, 50, 100)
	offset := (page - 1) * limit
	rows, err := h.store.DB().Query(c.Request.Context(), `
		SELECT id, repository_id, name, COALESCE(commit_sha, ''), COALESCE(message, ''),
		       COALESCE(tagger_name, ''), COALESCE(tagger_email, ''), tagged_at, created_at, updated_at
		FROM git_tags
		WHERE repository_id = $1
		ORDER BY name
		LIMIT $2 OFFSET $3`, target.repoID, limit+1, offset)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repository tags")
		return
	}
	defer rows.Close()
	tags := make([]GitTag, 0)
	for rows.Next() {
		var tag GitTag
		if err := rows.Scan(&tag.ID, &tag.RepositoryID, &tag.Name, &tag.CommitSHA, &tag.Message,
			&tag.TaggerName, &tag.TaggerEmail, &tag.TaggedAt, &tag.CreatedAt, &tag.UpdatedAt); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repository tags")
			return
		}
		tags = append(tags, tag)
	}
	if rows.Err() != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repository tags")
		return
	}
	hasMore := len(tags) > limit
	if hasMore {
		tags = tags[:limit]
	}
	c.JSON(http.StatusOK, gin.H{
		"tags": tags, "page": page, "limit": limit, "has_more": hasMore, "source": "cache",
	})
}

// ListRepositories handles GET /projects/:id/repositories and returns the
// cached provider repository inventory with explicit sync state.
func (h *Handler) ListRepositories(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	page, limit := parsePageLimit(c, 50, 100)
	offset := (page - 1) * limit
	rows, err := h.store.DB().Query(c.Request.Context(), `
		SELECT id, project_id, provider, name, COALESCE(url, ''), default_branch,
		       COALESCE(default_branch_sha, ''), default_branch_protected, COALESCE(external_id, ''),
		       provider_repo_id, COALESCE(provider_full_name, ''), sync_status,
		       last_sync_attempt_at, last_synced_at, COALESCE(last_sync_error, ''), provider_updated_at,
		       COALESCE(webhook_token, ''), COALESCE(webhook_url, ''), created_at, updated_at
		FROM git_repositories
		WHERE project_id = $1
		ORDER BY name
		LIMIT $2 OFFSET $3`, projectID, limit+1, offset)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repositories")
		return
	}
	defer rows.Close()
	repositories := make([]GitRepository, 0)
	for rows.Next() {
		var r GitRepository
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.Provider, &r.Name, &r.URL,
			&r.DefaultBranch, &r.DefaultBranchSHA, &r.DefaultBranchProtected, &r.ExternalID,
			&r.ProviderRepoID, &r.ProviderFullName, &r.SyncStatus, &r.LastSyncAttemptAt,
			&r.LastSyncedAt, &r.LastSyncError, &r.ProviderUpdatedAt, &r.WebhookToken,
			&r.WebhookURL, &r.CreatedAt, &r.UpdatedAt); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repositories")
			return
		}
		repositories = append(repositories, r)
	}
	if rows.Err() != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repositories")
		return
	}
	hasMore := len(repositories) > limit
	if hasMore {
		repositories = repositories[:limit]
	}
	c.JSON(http.StatusOK, gin.H{
		"repositories": repositories, "page": page, "limit": limit, "has_more": hasMore,
	})
}

// SyncRepository handles POST /projects/:id/repositories/:repoId/sync. The
// provider remains read-only; the handler reconciles SPM's cached inventory,
// records an audit entry and surfaces missing/renamed/error state explicitly.
func (h *Handler) SyncRepository(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok {
		return
	}
	if !requireGiteaProvider(c, target.provider) {
		return
	}
	if h.repoSyncer == nil {
		apiError(c, http.StatusServiceUnavailable, "GIT_SYNC_UNAVAILABLE", "Repository synchronization is not configured")
		return
	}
	state, err := h.repoSyncer.SyncRepository(c.Request.Context(), target.projectID, target.repoID, "manual")
	if err != nil && state.RepositoryID == uuid.Nil {
		switch {
		case errors.Is(err, reposync.ErrUnsupportedProvider):
			apiError(c, http.StatusUnprocessableEntity, "GIT_PROVIDER_UNSUPPORTED", "Repository synchronization is available for Gitea repositories")
		case errors.Is(err, pgx.ErrNoRows):
			apiError(c, http.StatusNotFound, "NOT_FOUND", "Repository not found")
		default:
			apiError(c, http.StatusBadGateway, "GIT_SYNC_FAILED", "Repository synchronization failed: "+err.Error())
		}
		return
	}

	status := state.SyncStatus
	action := "synced"
	summary := "Synchronized repository " + target.name + " from Gitea"
	result := "success"
	if status != "ok" {
		action = "sync_failed"
		summary = "Repository " + target.name + " sync " + status
		result = "failure"
	}
	metadata := map[string]interface{}{
		"sync_status": status, "default_branch": state.DefaultBranch,
		"default_branch_protected": state.DefaultBranchProtected,
		"provider_full_name":       state.ProviderFullName,
		"branches":                 state.BranchCount, "tags": state.TagCount, "commits": state.CommitCount,
	}
	if state.LastSyncError != "" {
		metadata["error"] = state.LastSyncError
	}
	h.recordActivity(c.Request.Context(), target.projectID, actorID(c), "repository", &target.repoID, action, summary, metadata)
	h.recordAudit(c, target.projectID, audit.Entry{
		Action: "repository.sync", TargetType: "repository", TargetID: target.repoID.String(),
		Result: result, Reason: state.LastSyncError,
		After: map[string]any{
			"sync_status": status, "default_branch": state.DefaultBranch,
			"default_branch_sha":       state.DefaultBranchSHA,
			"default_branch_protected": state.DefaultBranchProtected,
			"provider_full_name":       state.ProviderFullName,
			"branch_count":             state.BranchCount, "tag_count": state.TagCount, "commit_count": state.CommitCount,
			"last_synced_at": state.LastSyncedAt,
		},
	})
	c.JSON(http.StatusOK, state)
}

// GetPullRequestFiles handles GET /projects/:id/pull-requests/:prId/files.
func (h *Handler) GetPullRequestFiles(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	var number int
	var provider, repoName string
	err := h.store.DB().QueryRow(c.Request.Context(), `
		SELECT p.number, r.provider, r.name
		FROM pull_requests p JOIN git_repositories r ON r.id = p.repository_id
		WHERE p.id=$1 AND r.project_id=$2`, prID, projectID).Scan(&number, &provider, &repoName)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	if !h.requireGiteaRepository(c, provider) {
		return
	}
	files, err := h.git.GetPullRequestFiles(c.Request.Context(), repoName, number)
	if err != nil {
		gitReadError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"number": number, "files": files})
}

// ProvisionRepository handles POST /projects/:id/repositories/:repoId/provision.
// It repairs a missing remote repository and re-registers the SPM webhook. The
// operation is idempotent and is useful when a local Gitea volume was reset.
func (h *Handler) ProvisionRepository(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	repoID, ok := parseParamID(c, "repoId")
	if !ok {
		return
	}
	var name, provider, webhookURL, webhookToken string
	err := h.store.DB().QueryRow(c.Request.Context(), `
		SELECT name, provider, COALESCE(webhook_url, ''), COALESCE(webhook_token, '')
		FROM git_repositories WHERE id=$1 AND project_id=$2`, repoID, projectID).
		Scan(&name, &provider, &webhookURL, &webhookToken)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Repository not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repository")
		return
	}
	if !h.requireGiteaRepository(c, provider) {
		return
	}
	if err := h.git.ProvisionRepo(c.Request.Context(), projectID.String(), name); err != nil {
		gitReadError(c, err)
		return
	}
	webhookTarget := webhookURL
	if internal := strings.TrimSpace(os.Getenv("SPM_INTERNAL_WEBHOOK_URL")); internal != "" {
		// Gitea must call the API over the Compose network, not the host's
		// localhost alias. Prefer the explicitly configured internal URL.
		webhookTarget = internal
	}
	if webhookTarget != "" {
		// Each repository has its own signing token. Using it here keeps
		// projects isolated and matches the signature verifier.
		if webhookToken == "" {
			apiError(c, http.StatusInternalServerError, "CONFIGURATION_ERROR", "Repository webhook token is not configured")
			return
		}
		if err := h.git.EnsureRepoWebhook(c.Request.Context(), name, webhookTarget, webhookToken); err != nil {
			gitReadError(c, err)
			return
		}
		if _, err := h.store.DB().Exec(c.Request.Context(), `
			UPDATE git_repositories SET webhook_url=$1, updated_at=NOW() WHERE id=$2`, webhookTarget, repoID); err != nil {
			gitReadError(c, err)
			return
		}
	}
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "repository", &repoID, "provisioned", "Provisioned Git repository "+name, nil)
	c.JSON(http.StatusOK, gin.H{"id": repoID, "name": name, "status": "ready"})
}
