package workspace

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/codesearch"
	"spm-platform/api/internal/metrics"
)

// Code search is served from SPM's provider-local PostgreSQL index. The
// project capability middleware authorizes every request before this handler
// runs and every SQL query is scoped to the authorized project and optional
// repository within that project.

type codeSearchIndexRequest struct {
	Branch string `json:"branch"`
}

func parseCodeSearchFilters(c *gin.Context, projectID uuid.UUID, repoID *uuid.UUID) (codesearch.SearchRequest, bool) {
	req := codesearch.SearchRequest{
		ProjectID:    projectID,
		RepositoryID: repoID,
		Query:        c.Query("q"),
		Branch:       c.Query("branch"),
		PathPrefix:   c.Query("path"),
		Language:     c.Query("language"),
	}
	if repoID == nil {
		if rawRepo := strings.TrimSpace(c.Query("repository_id")); rawRepo != "" {
			parsed, err := uuid.Parse(rawRepo)
			if err != nil {
				apiError(c, http.StatusBadRequest, "INVALID_ID", "repository_id is not a valid UUID")
				return req, false
			}
			req.RepositoryID = &parsed
		}
	}
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(c.DefaultQuery("limit", strconv.Itoa(codesearch.DefaultLimit)))
	if err != nil || limit < 1 {
		limit = codesearch.DefaultLimit
	}
	req.Page = page
	req.Limit = limit
	return req, true
}

func mapCodeSearchError(c *gin.Context, err error) string {
	var validationErr *codesearch.ValidationError
	switch {
	case errors.As(err, &validationErr):
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", validationErr.Message)
		return "validation"
	case errors.Is(err, codesearch.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		apiError(c, http.StatusGatewayTimeout, "CODE_SEARCH_TIMEOUT", "Code search exceeded its time limit")
		return "timeout"
	case errors.Is(err, codesearch.ErrNotFound):
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Repository not found")
		return "not_found"
	default:
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Code search failed")
		return "error"
	}
}

func (h *Handler) requireCodeSearch(c *gin.Context) bool {
	if h.codeSearch == nil {
		apiError(c, http.StatusServiceUnavailable, "CODE_SEARCH_UNAVAILABLE", "Code search is not configured")
		return false
	}
	return true
}

// SearchProjectCode handles GET /projects/:id/code-search. It searches every
// authorized indexed repository in the project and supports optional
// repository, branch, path prefix and language filters.
func (h *Handler) SearchProjectCode(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok || !h.requireCodeSearch(c) {
		return
	}
	req, ok := parseCodeSearchFilters(c, projectID, nil)
	if !ok {
		return
	}
	started := time.Now()
	resp, err := h.codeSearch.Search(c.Request.Context(), req)
	if err != nil {
		result := mapCodeSearchError(c, err)
		metrics.Default().ObserveCodeSearchQuery(result, time.Since(started))
		return
	}
	result := "empty"
	if len(resp.Results) > 0 {
		result = "ok"
	}
	metrics.Default().ObserveCodeSearchQuery(result, time.Since(started))
	c.JSON(http.StatusOK, resp)
}

// SearchRepositoryCode handles GET /projects/:id/repositories/:repoId/code-search.
// With q omitted it returns the branch index status only; with q present it
// searches that repository and returns results plus the index status.
func (h *Handler) SearchRepositoryCode(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok || !requireGiteaProvider(c, target.provider) || !h.requireCodeSearch(c) {
		return
	}
	branch := strings.TrimSpace(c.Query("branch"))
	if branch == "" {
		branch = target.defaultBranch
	}
	if branch == "" {
		branch = "main"
	}
	req, ok := parseCodeSearchFilters(c, target.projectID, &target.repoID)
	if !ok {
		return
	}
	req.Branch = branch

	statusCtx, cancelStatus := context.WithTimeout(c.Request.Context(), codesearch.SearchTimeout)
	status, statusErr := h.codeSearch.Status(statusCtx, target.projectID, target.repoID, branch)
	cancelStatus()
	if statusErr != nil {
		mapCodeSearchError(c, statusErr)
		return
	}

	if strings.TrimSpace(req.Query) == "" {
		c.JSON(http.StatusOK, codesearch.SearchResponse{
			Results: []codesearch.SearchResult{}, Page: req.Page, Limit: req.Limit,
			RepositoryID: &target.repoID, Status: &status,
		})
		return
	}

	started := time.Now()
	resp, err := h.codeSearch.Search(c.Request.Context(), req)
	if err != nil {
		result := mapCodeSearchError(c, err)
		metrics.Default().ObserveCodeSearchQuery(result, time.Since(started))
		return
	}
	result := "empty"
	if len(resp.Results) > 0 {
		result = "ok"
	}
	metrics.Default().ObserveCodeSearchQuery(result, time.Since(started))
	resp.RepositoryID = &target.repoID
	resp.Status = &status
	c.JSON(http.StatusOK, resp)
}

// IndexRepositoryCodeSearch handles POST /projects/:id/repositories/:repoId/code-search/index.
// It rebuilds one branch's local index from the read-only provider projection,
// records an audit event and returns the resulting index status.
func (h *Handler) IndexRepositoryCodeSearch(c *gin.Context) {
	target, ok := h.resolveRepository(c)
	if !ok || !requireGiteaProvider(c, target.provider) || !h.requireCodeSearch(c) {
		return
	}
	var req codeSearchIndexRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = strings.TrimSpace(target.defaultBranch)
	}
	if branch == "" {
		branch = "main"
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), codesearch.MaxIndexDuration+10*time.Second)
	defer cancel()
	status, err := h.codeSearch.IndexRepository(ctx, target.projectID, target.repoID, branch, "manual", true)
	result := "success"
	reason := ""
	if err != nil {
		result = "failure"
		reason = codesearch.ErrorSummary(err)
	}
	h.recordAudit(c, target.projectID, audit.Entry{
		Action: "code_search.index", TargetType: "repository", TargetID: target.repoID.String(),
		Result: result, Reason: reason,
		After: map[string]any{
			"branch": branch, "trigger": "manual", "status": status.Status,
			"commit_sha": status.CommitSHA, "file_count": status.FileCount,
			"line_count": status.LineCount, "byte_count": status.ByteCount,
			"skipped_count": status.SkippedCount, "truncated": status.Truncated,
		},
	})
	if err != nil {
		var validationErr *codesearch.ValidationError
		switch {
		case errors.As(err, &validationErr):
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", validationErr.Message)
		case errors.Is(err, codesearch.ErrNotFound):
			apiError(c, http.StatusNotFound, "NOT_FOUND", "Repository not found")
		case errors.Is(err, codesearch.ErrUnsupportedProvider):
			apiError(c, http.StatusUnprocessableEntity, "GIT_PROVIDER_UNSUPPORTED", "Code search indexing is available for Gitea repositories")
		case errors.Is(err, codesearch.ErrGitUnavailable):
			apiError(c, http.StatusServiceUnavailable, "GIT_UNAVAILABLE", "Git integration is not configured")
		case errors.Is(err, context.DeadlineExceeded), strings.Contains(err.Error(), "timed out"):
			apiError(c, http.StatusGatewayTimeout, "CODE_SEARCH_TIMEOUT", "Code search indexing exceeded its time limit")
		case strings.Contains(err.Error(), "gitengine:"):
			gitReadError(c, err)
		default:
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to index repository code")
		}
		return
	}
	h.recordActivity(c.Request.Context(), target.projectID, actorID(c), "repository", &target.repoID,
		"code_search_indexed", "Indexed code search for "+target.name+" ("+branch+")",
		map[string]any{
			"branch": branch, "index_status": status.Status,
			"file_count": status.FileCount, "truncated": status.Truncated,
		})
	c.JSON(http.StatusOK, status)
}
