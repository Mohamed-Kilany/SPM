package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"spm-platform/api/internal/gitengine"
)

const (
	defaultPullRequestPageSize   = 20
	maxPullRequestPageSize       = 100
	maxProviderPullRequestPages  = 20
	providerPullRequestScanLimit = 50
	maxReviewerLookupCalls       = 150
	maxReviewDetailReviews       = 50
)

const pullRequestSelectColumns = `
	p.id, p.repository_id, COALESCE(p.work_item_id::text, ''), p.number, p.title,
	COALESCE(p.description, ''), COALESCE(p.source_branch_id::text, ''), COALESCE(NULLIF(p.target_branch, ''), 'main'),
	COALESCE(p.author, ''), COALESCE(p.author_id::text, ''), p.status, p.review_status, COALESCE(p.merge_commit_sha, ''),
	COALESCE(p.labels, '[]'::jsonb), COALESCE(p.requested_reviewers, '[]'::jsonb),
	COALESCE(p.requested_reviewer_teams, '[]'::jsonb),
	COALESCE(p.head_sha, ''), COALESCE(p.base_sha, ''), COALESCE(p.source_branch, ''),
	COALESCE(p.html_url, ''), p.additions, p.deletions, p.changed_files, p.comments_count,
	p.draft, p.mergeable, p.closed_at, COALESCE(p.merged_by, ''),
	p.created_at, p.updated_at, p.merged_at`

func scanPullRequestRow(row rowScanner) (PullRequest, error) {
	var pr PullRequest
	var item, source, authorID string
	var labels, reviewers, reviewerTeams []byte
	if err := row.Scan(&pr.ID, &pr.RepositoryID, &item, &pr.Number, &pr.Title, &pr.Description,
		&source, &pr.TargetBranch, &pr.Author, &authorID, &pr.Status, &pr.ReviewStatus, &pr.MergeCommitSHA,
		&labels, &reviewers, &reviewerTeams, &pr.HeadSHA, &pr.BaseSHA, &pr.SourceBranch, &pr.HTMLURL,
		&pr.Additions, &pr.Deletions, &pr.ChangedFiles, &pr.CommentsCount, &pr.Draft,
		&pr.Mergeable, &pr.ClosedAt, &pr.MergedBy, &pr.CreatedAt, &pr.UpdatedAt, &pr.MergedAt); err != nil {
		return pr, err
	}
	pr.WorkItemID = parseUUIDPtr(item)
	pr.SourceBranchID = parseUUIDPtr(source)
	pr.AuthorID = parseUUIDPtr(authorID)
	pr.Labels = []PullRequestLabel{}
	if len(labels) > 0 {
		_ = json.Unmarshal(labels, &pr.Labels)
	}
	if pr.Labels == nil {
		pr.Labels = []PullRequestLabel{}
	}
	pr.RequestedReviewers = []string{}
	if len(reviewers) > 0 {
		_ = json.Unmarshal(reviewers, &pr.RequestedReviewers)
	}
	if pr.RequestedReviewers == nil {
		pr.RequestedReviewers = []string{}
	}
	pr.RequestedReviewerTeams = []string{}
	if len(reviewerTeams) > 0 {
		_ = json.Unmarshal(reviewerTeams, &pr.RequestedReviewerTeams)
	}
	if pr.RequestedReviewerTeams == nil {
		pr.RequestedReviewerTeams = []string{}
	}
	return pr, nil
}

type pullRequestTarget struct {
	ProjectID      uuid.UUID
	RepositoryID   uuid.UUID
	RepositoryName string
	Provider       string
	DefaultBranch  string
	PullRequest    PullRequest
	ProviderInfo   *gitengine.PullRequestInfo
}

type pullRequestQueryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (h *Handler) loadPullRequestTarget(ctx context.Context, projectID, prID uuid.UUID) (pullRequestTarget, error) {
	return h.loadPullRequestTargetWith(ctx, h.store.DB(), projectID, prID, false)
}

func (h *Handler) loadPullRequestTargetWith(ctx context.Context, q pullRequestQueryer, projectID, prID uuid.UUID, forUpdate bool) (pullRequestTarget, error) {
	query := `
		SELECT ` + pullRequestSelectColumns + `
		FROM pull_requests p
		JOIN git_repositories r ON r.id = p.repository_id
		WHERE p.id = $1 AND r.project_id = $2`
	if forUpdate {
		query += ` FOR UPDATE OF p`
	}
	pr, err := scanPullRequestRow(q.QueryRow(ctx, query, prID, projectID))
	if err != nil {
		return pullRequestTarget{}, err
	}
	var name, provider, defaultBranch string
	if err := q.QueryRow(ctx, `
		SELECT name, provider, COALESCE(NULLIF(default_branch, ''), 'main')
		FROM git_repositories WHERE id = $1 AND project_id = $2`, pr.RepositoryID, projectID).
		Scan(&name, &provider, &defaultBranch); err != nil {
		return pullRequestTarget{}, err
	}
	return pullRequestTarget{
		ProjectID: projectID, RepositoryID: pr.RepositoryID, RepositoryName: name,
		Provider: provider, DefaultBranch: defaultBranch, PullRequest: pr,
	}, nil
}

func pullRequestStatusFromInfo(info gitengine.PullRequestInfo) string {
	if info.Merged {
		return "merged"
	}
	if strings.EqualFold(strings.TrimSpace(info.State), "closed") {
		return "closed"
	}
	if info.Draft {
		return "draft"
	}
	return "open"
}

var pullRequestWorkItemKeyRe = regexp.MustCompile(`(?i)([a-z][a-z0-9]{1,11})-(\d+)`)

func inferPullRequestWorkItem(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, projectID uuid.UUID, text string) *uuid.UUID {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	for _, part := range strings.FieldsFunc(text, func(r rune) bool {
		return r == '/' || r == ' ' || r == ':' || r == '#' || r == '(' || r == ')'
	}) {
		if id, err := uuid.Parse(part); err == nil {
			var exists bool
			if db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM work_items WHERE id=$1 AND project_id=$2)`, id, projectID).Scan(&exists) == nil && exists {
				return &id
			}
		}
	}
	for _, match := range pullRequestWorkItemKeyRe.FindAllStringSubmatch(text, -1) {
		if len(match) < 3 {
			continue
		}
		number, err := strconv.ParseInt(match[2], 10, 64)
		if err != nil {
			continue
		}
		var id uuid.UUID
		if err := db.QueryRow(ctx, `SELECT id FROM work_items WHERE project_id=$1 AND item_number=$2 LIMIT 1`, projectID, number).Scan(&id); err == nil {
			return &id
		}
	}
	return nil
}

type providerPullRequestProjection struct {
	ID                     uuid.UUID
	WorkItemID             *uuid.UUID
	SourceBranchID         *uuid.UUID
	AuthorID               *uuid.UUID
	ReviewStatus           string
	RequestedReviewers     []string
	RequestedReviewerTeams []string
}

func (h *Handler) upsertProviderPullRequest(ctx context.Context, projectID uuid.UUID, target repositoryTarget, info gitengine.PullRequestInfo, reviewStatus string) (providerPullRequestProjection, error) {
	var result providerPullRequestProjection
	if strings.TrimSpace(reviewStatus) == "" {
		reviewStatus = "pending"
	}
	workItemID := inferPullRequestWorkItem(ctx, h.store.DB(), projectID, info.HeadRef+" "+info.Title)
	var branchID *uuid.UUID
	if strings.TrimSpace(info.HeadRef) != "" {
		var id uuid.UUID
		if err := h.store.DB().QueryRow(ctx, `
			SELECT id FROM git_branches WHERE repository_id=$1 AND name=$2`,
			target.repoID, info.HeadRef).Scan(&id); err == nil {
			branchID = &id
		}
	}
	labels := make([]PullRequestLabel, 0, len(info.Labels))
	for _, label := range info.Labels {
		labels = append(labels, PullRequestLabel{
			ID: label.ID, Name: label.Name, Color: label.Color, Description: label.Description,
		})
	}
	labelsJSON, _ := json.Marshal(labels)
	reviewers := sanitizeReviewerList(info.RequestedReviewers)
	projectTeams, teamErr := loadReviewTeams(ctx, h.store.DB(), projectID)
	if teamErr != nil {
		return result, teamErr
	}
	reviewerTeams, teamErr := canonicalizeReviewTeamTokens(projectTeams, sanitizeReviewerList(info.RequestedReviewerTeams), false)
	if teamErr != nil {
		return result, teamErr
	}
	reviewersJSON, _ := json.Marshal(reviewers)
	reviewerTeamsJSON, _ := json.Marshal(reviewerTeams)
	createdAt := info.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	updatedAt := info.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	status := pullRequestStatusFromInfo(info)
	var itemID any
	if workItemID != nil {
		itemID = *workItemID
	}
	var sourceID any
	if branchID != nil {
		sourceID = *branchID
	}
	mergedBy := strings.TrimSpace(info.MergedBy)
	var itemText, sourceText, reviewStatusText string
	var authorText string
	err := h.store.DB().QueryRow(ctx, `
		INSERT INTO pull_requests (
			repository_id, work_item_id, number, title, description, source_branch_id, target_branch,
			author, author_id, status, review_status, merge_commit_sha, merged_at, labels, requested_reviewers,
			requested_reviewer_teams, head_sha, base_sha, source_branch, html_url, additions, deletions, changed_files,
			comments_count, draft, mergeable, closed_at, merged_by, created_at, updated_at
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,
			(SELECT id FROM users WHERE lower(username)=lower($8::varchar) LIMIT 1),
			$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29)
		ON CONFLICT (repository_id, number) DO UPDATE SET
			work_item_id=COALESCE(pull_requests.work_item_id, EXCLUDED.work_item_id),
			title=CASE WHEN EXCLUDED.title<>'' THEN EXCLUDED.title ELSE pull_requests.title END,
			description=EXCLUDED.description,
			source_branch_id=COALESCE(pull_requests.source_branch_id, EXCLUDED.source_branch_id),
			target_branch=CASE WHEN EXCLUDED.target_branch<>'' THEN EXCLUDED.target_branch ELSE pull_requests.target_branch END,
			author=CASE WHEN EXCLUDED.author<>'' THEN EXCLUDED.author ELSE pull_requests.author END,
			author_id=COALESCE(pull_requests.author_id, EXCLUDED.author_id),
			status=EXCLUDED.status,
			review_status=CASE WHEN EXCLUDED.review_status<>'pending' THEN EXCLUDED.review_status ELSE pull_requests.review_status END,
			merge_commit_sha=CASE WHEN EXCLUDED.merge_commit_sha<>'' THEN EXCLUDED.merge_commit_sha ELSE pull_requests.merge_commit_sha END,
			merged_at=COALESCE(EXCLUDED.merged_at, pull_requests.merged_at),
			labels=EXCLUDED.labels,
			requested_reviewers=CASE WHEN pull_requests.requested_reviewers IS NULL OR pull_requests.requested_reviewers='[]'::jsonb THEN EXCLUDED.requested_reviewers ELSE pull_requests.requested_reviewers END,
			requested_reviewer_teams=CASE WHEN pull_requests.requested_reviewer_teams IS NULL OR pull_requests.requested_reviewer_teams='[]'::jsonb THEN EXCLUDED.requested_reviewer_teams ELSE pull_requests.requested_reviewer_teams END,
			head_sha=CASE WHEN EXCLUDED.head_sha<>'' THEN EXCLUDED.head_sha ELSE pull_requests.head_sha END,
			base_sha=CASE WHEN EXCLUDED.base_sha<>'' THEN EXCLUDED.base_sha ELSE pull_requests.base_sha END,
			source_branch=CASE WHEN EXCLUDED.source_branch<>'' THEN EXCLUDED.source_branch ELSE pull_requests.source_branch END,
			html_url=CASE WHEN EXCLUDED.html_url<>'' THEN EXCLUDED.html_url ELSE pull_requests.html_url END,
			additions=EXCLUDED.additions, deletions=EXCLUDED.deletions, changed_files=EXCLUDED.changed_files,
			comments_count=EXCLUDED.comments_count, draft=EXCLUDED.draft, mergeable=EXCLUDED.mergeable,
			closed_at=COALESCE(EXCLUDED.closed_at, pull_requests.closed_at),
			merged_by=CASE WHEN EXCLUDED.merged_by<>'' THEN EXCLUDED.merged_by ELSE pull_requests.merged_by END,
			updated_at=GREATEST(pull_requests.updated_at, EXCLUDED.updated_at)
		RETURNING id, COALESCE(work_item_id::text, ''), COALESCE(source_branch_id::text, ''),
			COALESCE(author_id::text, ''), review_status,
			COALESCE(requested_reviewers, '[]'::jsonb), COALESCE(requested_reviewer_teams, '[]'::jsonb)`,
		target.repoID, itemID, info.Number, info.Title, info.Body, sourceID,
		firstNonEmptyText(info.BaseRef, target.defaultBranch), info.Author, status, reviewStatus,
		info.MergeCommitSHA, info.MergedAt, labelsJSON, reviewersJSON, reviewerTeamsJSON,
		info.HeadSHA, info.BaseSHA, info.HeadRef, info.HTMLURL, info.Additions, info.Deletions,
		info.ChangedFiles, info.Comments, info.Draft, info.Mergeable, info.ClosedAt, mergedBy,
		createdAt.UTC(), updatedAt.UTC()).
		Scan(&result.ID, &itemText, &sourceText, &authorText, &reviewStatusText, &reviewersJSON, &reviewerTeamsJSON)
	if err != nil {
		return result, err
	}
	result.WorkItemID = parseUUIDPtr(itemText)
	result.SourceBranchID = parseUUIDPtr(sourceText)
	result.AuthorID = parseUUIDPtr(authorText)
	result.ReviewStatus = reviewStatusText
	result.RequestedReviewers = []string{}
	_ = json.Unmarshal(reviewersJSON, &result.RequestedReviewers)
	if result.RequestedReviewers == nil {
		result.RequestedReviewers = []string{}
	}
	result.RequestedReviewerTeams = []string{}
	_ = json.Unmarshal(reviewerTeamsJSON, &result.RequestedReviewerTeams)
	if result.RequestedReviewerTeams == nil {
		result.RequestedReviewerTeams = []string{}
	}
	if strings.TrimSpace(info.HeadSHA) != "" {
		if changed, staleErr := markStaleApprovals(ctx, h.store.DB(), result.ID, info.HeadSHA); staleErr == nil && changed > 0 {
			if recomputed, statusErr := recomputePullRequestReviewStatus(ctx, h.store.DB(), result.ID); statusErr == nil {
				result.ReviewStatus = recomputed
			}
		}
	}
	if seedErr := h.seedPullRequestAssignmentsFromStored(ctx, projectID, result.ID, nil); seedErr != nil {
		return result, seedErr
	}
	return result, nil
}

func firstNonEmptyText(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func pullRequestFromProviderInfo(projectID uuid.UUID, target repositoryTarget, info gitengine.PullRequestInfo, projection providerPullRequestProjection) PullRequest {
	labels := make([]PullRequestLabel, 0, len(info.Labels))
	for _, label := range info.Labels {
		labels = append(labels, PullRequestLabel{
			ID: label.ID, Name: label.Name, Color: label.Color, Description: label.Description,
		})
	}
	reviewers := append([]string(nil), info.RequestedReviewers...)
	if projection.RequestedReviewers != nil {
		reviewers = append([]string(nil), projection.RequestedReviewers...)
	}
	if reviewers == nil {
		reviewers = []string{}
	}
	reviewerTeams := append([]string(nil), info.RequestedReviewerTeams...)
	if projection.RequestedReviewerTeams != nil {
		reviewerTeams = append([]string(nil), projection.RequestedReviewerTeams...)
	}
	if reviewerTeams == nil {
		reviewerTeams = []string{}
	}
	return PullRequest{
		ID: projection.ID, RepositoryID: target.repoID, WorkItemID: projection.WorkItemID,
		Number: info.Number, Title: info.Title, Description: info.Body,
		SourceBranchID: projection.SourceBranchID, TargetBranch: firstNonEmptyText(info.BaseRef, target.defaultBranch),
		Author: info.Author, AuthorID: projection.AuthorID, Status: pullRequestStatusFromInfo(info), ReviewStatus: projection.ReviewStatus,
		MergeCommitSHA: info.MergeCommitSHA, Labels: labels,
		RequestedReviewers: reviewers, RequestedReviewerTeams: reviewerTeams,
		HeadSHA: info.HeadSHA, BaseSHA: info.BaseSHA, SourceBranch: info.HeadRef, HTMLURL: info.HTMLURL,
		Additions: info.Additions, Deletions: info.Deletions, ChangedFiles: info.ChangedFiles,
		CommentsCount: info.Comments, Draft: info.Draft, Mergeable: info.Mergeable,
		ClosedAt: info.ClosedAt, MergedBy: info.MergedBy, CreatedAt: info.CreatedAt,
		UpdatedAt: info.UpdatedAt, MergedAt: info.MergedAt,
	}
}

// ListPullRequests handles GET /projects/:id/pull-requests. The provider is
// the source of truth; exact reviewer/draft/merged filtering is completed
// locally over bounded provider pages. When Gitea is unavailable the
// synchronized projection cache is served and labeled source=cache.
func (h *Handler) ListPullRequests(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	state := strings.ToLower(strings.TrimSpace(c.DefaultQuery("state", "all")))
	if !oneOf(state, "all", "open", "draft", "merged", "closed") {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Pull request state filter is not valid")
		return
	}
	author := strings.TrimSpace(c.Query("author"))
	reviewer := strings.TrimSpace(c.Query("reviewer"))
	label := strings.TrimSpace(c.Query("label"))
	page, limit := parsePageLimit(c, defaultPullRequestPageSize, maxPullRequestPageSize)

	var repoID uuid.UUID
	if raw := strings.TrimSpace(c.Query("repository_id")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "repository_id is not a valid UUID")
			return
		}
		repoID = parsed
	}

	if repoID == uuid.Nil {
		items, available, err := h.cachedPullRequestList(c.Request.Context(), projectID, nil, state, author, reviewer, label, page, limit)
		if err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull requests")
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"pull_requests": items, "page": page, "limit": limit, "has_more": false,
			"source": "cache", "warnings": []string{"No repository selected; showing synchronized pull request cache."},
			"available_labels": available,
			"filters":          gin.H{"state": state, "author": author, "reviewer": reviewer, "label": label},
		})
		return
	}

	target, err := h.loadRepositoryTargetForList(c.Request.Context(), projectID, repoID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Repository not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load repository")
		return
	}

	warnings := []string{}
	if target.provider == "gitea" && h.git != nil {
		items, hasMore, available, providerWarnings, providerErr := h.listProviderPullRequests(
			c.Request.Context(), projectID, target, state, author, reviewer, label, page, limit)
		if providerErr == nil {
			c.JSON(http.StatusOK, gin.H{
				"pull_requests": items, "page": page, "limit": limit, "has_more": hasMore,
				"source": "provider", "warnings": providerWarnings, "available_labels": available,
				"filters": gin.H{"state": state, "author": author, "reviewer": reviewer, "label": label},
			})
			return
		}
		warnings = append(warnings, "Live Gitea read failed; showing synchronized pull request cache: "+providerErr.Error())
	} else if target.provider == "gitea" {
		warnings = append(warnings, "Git integration is not configured; showing synchronized pull request cache.")
	} else {
		warnings = append(warnings, "Pull request provider reads are available for Gitea repositories only; showing synchronized cache.")
	}

	rows, err := h.loadCachedPullRequests(c.Request.Context(), projectID, &repoID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull requests")
		return
	}
	available := availableLabelsFromRows(rows)
	filtered := filterPullRequestRows(rows, state, author, reviewer, label)
	items, hasMore := paginatePullRequests(filtered, page, limit)
	c.JSON(http.StatusOK, gin.H{
		"pull_requests": items, "page": page, "limit": limit, "has_more": hasMore,
		"source": "cache", "warnings": warnings, "available_labels": available,
		"filters": gin.H{"state": state, "author": author, "reviewer": reviewer, "label": label},
	})
}

func (h *Handler) loadRepositoryTargetForList(ctx context.Context, projectID, repoID uuid.UUID) (repositoryTarget, error) {
	var name, defaultBranch, provider string
	err := h.store.DB().QueryRow(ctx, `
		SELECT name, COALESCE(NULLIF(default_branch, ''), 'main'), provider
		FROM git_repositories WHERE id=$1 AND project_id=$2`, repoID, projectID).
		Scan(&name, &defaultBranch, &provider)
	if err != nil {
		return repositoryTarget{}, err
	}
	return repositoryTarget{projectID: projectID, repoID: repoID, name: name, defaultBranch: defaultBranch, provider: provider}, nil
}

func (h *Handler) listProviderPullRequests(ctx context.Context, projectID uuid.UUID, target repositoryTarget, state, author, reviewer, label string, page, limit int) ([]PullRequest, bool, []PullRequestLabel, []string, error) {
	warnings := []string{}
	coarseState := "all"
	switch state {
	case "open", "draft":
		coarseState = "open"
	case "merged", "closed":
		coarseState = "closed"
	}

	available := []PullRequestLabel{}
	var labelIDs []int64
	if label != "" || true {
		labels, err := h.git.ListRepositoryLabels(ctx, target.name)
		if err != nil {
			if label != "" {
				return nil, false, nil, warnings, fmt.Errorf("list labels: %w", err)
			}
			warnings = append(warnings, "Repository labels could not be loaded: "+err.Error())
		} else {
			for _, entry := range labels {
				available = append(available, PullRequestLabel{
					ID: entry.ID, Name: entry.Name, Color: entry.Color, Description: entry.Description,
				})
			}
		}
	}
	if label != "" {
		for _, entry := range available {
			if strings.EqualFold(strings.TrimSpace(entry.Name), label) {
				labelIDs = append(labelIDs, entry.ID)
			}
		}
		if len(labelIDs) == 0 {
			return []PullRequest{}, false, available, warnings, nil
		}
	}

	requiredMatches := page*limit + 1
	if requiredMatches < 1 {
		requiredMatches = 1
	}
	maxPages := (requiredMatches+providerPullRequestScanLimit-1)/providerPullRequestScanLimit + 4
	if maxPages < 2 {
		maxPages = 2
	}
	if maxPages > maxProviderPullRequestPages {
		maxPages = maxProviderPullRequestPages
	}

	matched := make([]gitengine.PullRequestInfo, 0)
	scanned := make([]gitengine.PullRequestInfo, 0)
	reviewCache := map[int]bool{}
	reviewLookups := 0
	providerHasMore := false
	scanTruncated := false
	for providerPage := 1; providerPage <= maxPages; providerPage++ {
		pageItems, hasMore, err := h.git.ListPullRequestsPage(ctx, target.name, gitengine.ListPullRequestsOptions{
			State: coarseState, Author: author, LabelIDs: labelIDs, Page: providerPage, Limit: providerPullRequestScanLimit,
		})
		if err != nil {
			return nil, false, nil, warnings, err
		}
		scanned = append(scanned, pageItems...)
		for _, info := range pageItems {
			if !matchesProviderPullRequest(info, state, author, label) {
				continue
			}
			if reviewer != "" && !matchesReviewerRequested(info, reviewer) {
				matchedReviewer, cached := reviewCache[info.Number]
				if !cached {
					if reviewLookups >= maxReviewerLookupCalls {
						warnings = append(warnings, "Reviewer filter scan was bounded; older pull requests may not have been inspected.")
						continue
					}
					reviewLookups++
					reviews, reviewErr := h.git.ListPullRequestReviews(ctx, target.name, info.Number)
					if reviewErr != nil {
						warnings = append(warnings, fmt.Sprintf("Reviews for PR #%d could not be loaded: %v", info.Number, reviewErr))
						reviewCache[info.Number] = false
						continue
					}
					for _, review := range reviews {
						if strings.EqualFold(strings.TrimSpace(review.Reviewer), reviewer) {
							matchedReviewer = true
							break
						}
					}
					reviewCache[info.Number] = matchedReviewer
				}
				if !matchedReviewer {
					continue
				}
			}
			matched = append(matched, info)
		}
		providerHasMore = hasMore
		if len(matched) >= requiredMatches || !hasMore {
			break
		}
		if providerPage == maxPages {
			scanTruncated = true
		}
	}

	start := (page - 1) * limit
	if start > len(matched) {
		start = len(matched)
	}
	end := start + limit
	if end > len(matched) {
		end = len(matched)
	}
	hasMore := len(matched) > end || (scanTruncated && providerHasMore)
	if scanTruncated && providerHasMore {
		warnings = append(warnings, fmt.Sprintf("Pull request scan was bounded to %d pages; use filters to narrow results.", maxPages))
	}
	if len(available) == 0 {
		available = availableLabelsFromInfos(scanned)
	}
	pageInfos := matched[start:end]
	items := make([]PullRequest, 0, len(pageInfos))
	for _, info := range pageInfos {
		projection, err := h.upsertProviderPullRequest(ctx, projectID, target, info, "")
		if err != nil {
			return nil, false, nil, warnings, err
		}
		items = append(items, pullRequestFromProviderInfo(projectID, target, info, projection))
	}
	return items, hasMore, available, warnings, nil
}

func matchesProviderPullRequest(info gitengine.PullRequestInfo, state, author, label string) bool {
	if state != "" && state != "all" && pullRequestStatusFromInfo(info) != state {
		return false
	}
	if author != "" && !strings.EqualFold(strings.TrimSpace(info.Author), author) {
		return false
	}
	if label != "" {
		found := false
		for _, entry := range info.Labels {
			if strings.EqualFold(strings.TrimSpace(entry.Name), label) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func matchesReviewerRequested(info gitengine.PullRequestInfo, reviewer string) bool {
	for _, login := range info.RequestedReviewers {
		if strings.EqualFold(strings.TrimSpace(login), reviewer) {
			return true
		}
	}
	return false
}

func availableLabelsFromInfos(infos []gitengine.PullRequestInfo) []PullRequestLabel {
	seen := map[string]bool{}
	labels := []PullRequestLabel{}
	for _, info := range infos {
		for _, label := range info.Labels {
			key := strings.ToLower(strings.TrimSpace(label.Name))
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			labels = append(labels, PullRequestLabel{
				ID: label.ID, Name: label.Name, Color: label.Color, Description: label.Description,
			})
		}
	}
	sort.SliceStable(labels, func(i, j int) bool {
		return strings.ToLower(labels[i].Name) < strings.ToLower(labels[j].Name)
	})
	return labels
}

func availableLabelsFromRows(rows []PullRequest) []PullRequestLabel {
	seen := map[string]bool{}
	labels := []PullRequestLabel{}
	for _, pr := range rows {
		for _, label := range pr.Labels {
			key := strings.ToLower(strings.TrimSpace(label.Name))
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			labels = append(labels, label)
		}
	}
	sort.SliceStable(labels, func(i, j int) bool {
		return strings.ToLower(labels[i].Name) < strings.ToLower(labels[j].Name)
	})
	return labels
}

func (h *Handler) loadCachedPullRequests(ctx context.Context, projectID uuid.UUID, repoID *uuid.UUID) ([]PullRequest, error) {
	query := `SELECT ` + pullRequestSelectColumns + `
		FROM pull_requests p
		JOIN git_repositories r ON r.id = p.repository_id
		WHERE r.project_id = $1`
	args := []any{projectID}
	if repoID != nil {
		query += ` AND p.repository_id = $2`
		args = append(args, *repoID)
	}
	query += ` ORDER BY p.updated_at DESC, p.number DESC LIMIT 2000`
	rows, err := h.store.DB().Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []PullRequest{}
	for rows.Next() {
		pr, err := scanPullRequestRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, pr)
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	return items, nil
}

func (h *Handler) cachedPullRequestList(ctx context.Context, projectID uuid.UUID, repoID *uuid.UUID, state, author, reviewer, label string, page, limit int) ([]PullRequest, []PullRequestLabel, error) {
	rows, err := h.loadCachedPullRequests(ctx, projectID, repoID)
	if err != nil {
		return nil, nil, err
	}
	available := availableLabelsFromRows(rows)
	filtered := filterPullRequestRows(rows, state, author, reviewer, label)
	items, _ := paginatePullRequests(filtered, page, limit)
	return items, available, nil
}

func filterPullRequestRows(rows []PullRequest, state, author, reviewer, label string) []PullRequest {
	filtered := make([]PullRequest, 0, len(rows))
	for _, pr := range rows {
		if state != "" && state != "all" && pr.Status != state {
			continue
		}
		if author != "" && !strings.EqualFold(strings.TrimSpace(pr.Author), author) {
			continue
		}
		if label != "" {
			found := false
			for _, entry := range pr.Labels {
				if strings.EqualFold(strings.TrimSpace(entry.Name), label) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		if reviewer != "" {
			found := false
			for _, login := range pr.RequestedReviewers {
				if strings.EqualFold(strings.TrimSpace(login), reviewer) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		filtered = append(filtered, pr)
	}
	return filtered
}

func paginatePullRequests(rows []PullRequest, page, limit int) ([]PullRequest, bool) {
	if limit < 1 {
		limit = defaultPullRequestPageSize
	}
	if page < 1 {
		page = 1
	}
	start := (page - 1) * limit
	if start >= len(rows) {
		return []PullRequest{}, false
	}
	end := start + limit
	if end > len(rows) {
		end = len(rows)
	}
	return rows[start:end], end < len(rows)
}

// PullRequestTimelineEvent is one attributable conversation event. Comment and
// review bodies are plain text and must be rendered escaped by clients.
type PullRequestTimelineEvent struct {
	ID                 string    `json:"id"`
	Type               string    `json:"type"`
	Actor              string    `json:"actor"`
	ActorName          string    `json:"actor_name"`
	Body               string    `json:"body"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
	CommitSHA          string    `json:"commit_sha,omitempty"`
	Path               string    `json:"path,omitempty"`
	Line               int       `json:"line,omitempty"`
	DiffHunk           string    `json:"diff_hunk,omitempty"`
	ReviewID           int64     `json:"review_id,omitempty"`
	ReviewState        string    `json:"review_state,omitempty"`
	ReviewCommentCount int       `json:"review_comment_count,omitempty"`
	Label              string    `json:"label,omitempty"`
	LabelColor         string    `json:"label_color,omitempty"`
	OldTitle           string    `json:"old_title,omitempty"`
	NewTitle           string    `json:"new_title,omitempty"`
	OldRef             string    `json:"old_ref,omitempty"`
	NewRef             string    `json:"new_ref,omitempty"`
	Assignee           string    `json:"assignee,omitempty"`
	AssigneeTeam       string    `json:"assignee_team,omitempty"`
	RemovedAssignee    bool      `json:"removed_assignee,omitempty"`
	RefIssueNumber     int       `json:"ref_issue_number,omitempty"`
	RefIssueTitle      string    `json:"ref_issue_title,omitempty"`
	RefAction          string    `json:"ref_action,omitempty"`
	HTMLURL            string    `json:"html_url,omitempty"`
}

func normalizeTimelineType(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "comment", "":
		return "commented"
	case "code":
		return "review_comment"
	case "review":
		return "reviewed"
	case "merge_pull":
		return "merged"
	case "close":
		return "closed"
	case "reopen":
		return "reopened"
	case "pull_push":
		return "commits_pushed"
	case "label":
		return "labeled"
	case "assignees", "assignee":
		return "assigned"
	case "review_request":
		return "review_requested"
	case "change_title":
		return "renamed"
	case "change_target_branch":
		return "retargeted"
	case "dismiss_review":
		return "review_dismissed"
	case "delete_branch":
		return "branch_deleted"
	case "pin":
		return "pinned"
	case "unpin":
		return "unpinned"
	default:
		return strings.ToLower(strings.TrimSpace(kind))
	}
}

func actorOrUnknown(login string) string {
	if trimmed := strings.TrimSpace(login); trimmed != "" {
		return trimmed
	}
	return "unknown"
}

func actorNameOrUnknown(name, login string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	if trimmed := strings.TrimSpace(login); trimmed != "" {
		return trimmed
	}
	return "unknown"
}

func derivePullRequestReviewStatus(reviews []gitengine.PullRequestReview, existing string) string {
	latest := map[string]gitengine.PullRequestReview{}
	for _, review := range reviews {
		state := strings.ToUpper(strings.TrimSpace(review.State))
		if review.Dismissed || state == "" || state == "PENDING" {
			continue
		}
		key := review.Reviewer
		if key == "" {
			key = fmt.Sprintf("review-%d", review.ID)
		}
		prev, ok := latest[key]
		if !ok || review.SubmittedAt.After(prev.SubmittedAt) {
			latest[key] = review
		}
	}
	changesRequested, approved := false, false
	for _, review := range latest {
		switch strings.ToUpper(strings.TrimSpace(review.State)) {
		case "REQUEST_CHANGES":
			changesRequested = true
		case "APPROVED":
			approved = true
		}
	}
	if changesRequested {
		return "changes_requested"
	}
	if approved {
		return "approved"
	}
	if existing != "" {
		return existing
	}
	return "pending"
}

func mergePullRequestTimeline(pr PullRequest, timeline []gitengine.PullRequestTimelineItem, comments []gitengine.PullRequestComment, reviews []gitengine.PullRequestReview, reviewComments []gitengine.PullRequestReviewComment) []PullRequestTimelineEvent {
	events := make([]PullRequestTimelineEvent, 0, len(timeline)+len(comments)+len(reviews)+len(reviewComments)+2)
	seen := map[string]bool{}
	timelineIDs := map[int64]bool{}
	reviewEventIndex := map[int64]int{}

	add := func(event PullRequestTimelineEvent) {
		if event.ID == "" {
			event.ID = fmt.Sprintf("%s:%d", event.Type, len(events))
		}
		if seen[event.ID] {
			return
		}
		seen[event.ID] = true
		event.Actor = actorOrUnknown(event.Actor)
		event.ActorName = actorNameOrUnknown(event.ActorName, event.Actor)
		events = append(events, event)
	}

	add(PullRequestTimelineEvent{
		ID: "opened:0", Type: "opened", Actor: pr.Author, ActorName: pr.Author,
		Body: pr.Description, CreatedAt: pr.CreatedAt, CommitSHA: pr.HeadSHA,
	})
	if pr.MergedAt != nil && pr.MergedBy != "" {
		// The provider timeline usually carries the merge event; this fallback
		// only fills cached projection details when the provider is offline.
	}
	for _, item := range timeline {
		timelineIDs[item.ID] = true
		kind := normalizeTimelineType(item.Type)
		id := fmt.Sprintf("timeline:%d", item.ID)
		if kind == "review_comment" {
			id = fmt.Sprintf("rc:%d", item.ID)
		}
		event := PullRequestTimelineEvent{
			ID: id, Type: kind, Actor: item.Author, ActorName: item.AuthorName,
			Body: item.Body, CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
			CommitSHA: item.RefCommitSHA, ReviewID: item.ReviewID, Label: item.Label,
			LabelColor: item.LabelColor, OldTitle: item.OldTitle, NewTitle: item.NewTitle,
			OldRef: item.OldRef, NewRef: item.NewRef, Assignee: item.Assignee,
			AssigneeTeam: item.AssigneeTeam, RemovedAssignee: item.RemovedAssignee,
			RefIssueNumber: item.RefIssueNumber, RefIssueTitle: item.RefIssueTitle,
			RefAction: item.RefAction, HTMLURL: item.HTMLURL,
		}
		add(event)
		if kind == "reviewed" && item.ReviewID != 0 {
			reviewEventIndex[item.ReviewID] = len(events) - 1
		}
	}
	for _, comment := range comments {
		if timelineIDs[comment.ID] {
			continue
		}
		add(PullRequestTimelineEvent{
			ID: fmt.Sprintf("comment:%d", comment.ID), Type: "commented", Actor: comment.Author,
			ActorName: comment.AuthorName, Body: comment.Body, CreatedAt: comment.CreatedAt,
			UpdatedAt: comment.UpdatedAt, HTMLURL: comment.HTMLURL,
		})
	}
	for _, review := range reviews {
		if index, ok := reviewEventIndex[review.ID]; ok {
			events[index].ReviewState = strings.ToUpper(strings.TrimSpace(review.State))
			events[index].ReviewCommentCount = review.CommentsCount
			if events[index].CommitSHA == "" {
				events[index].CommitSHA = review.CommitID
			}
			if events[index].Body == "" {
				events[index].Body = review.Body
			}
			if events[index].HTMLURL == "" {
				events[index].HTMLURL = review.HTMLURL
			}
			continue
		}
		created := review.SubmittedAt
		if created.IsZero() {
			created = review.UpdatedAt
		}
		event := PullRequestTimelineEvent{
			ID: fmt.Sprintf("review:%d", review.ID), Type: "reviewed", Actor: review.Reviewer,
			ActorName: review.ReviewerName, Body: review.Body, CreatedAt: created,
			UpdatedAt: review.UpdatedAt, CommitSHA: review.CommitID, ReviewID: review.ID,
			ReviewState:        strings.ToUpper(strings.TrimSpace(review.State)),
			ReviewCommentCount: review.CommentsCount, HTMLURL: review.HTMLURL,
		}
		before := len(events)
		add(event)
		if len(events) > before {
			reviewEventIndex[review.ID] = len(events) - 1
		}
	}
	for _, comment := range reviewComments {
		add(PullRequestTimelineEvent{
			ID: fmt.Sprintf("rc:%d", comment.ID), Type: "review_comment", Actor: comment.Author,
			ActorName: comment.AuthorName, Body: comment.Body, CreatedAt: comment.CreatedAt,
			UpdatedAt: comment.UpdatedAt, CommitSHA: comment.CommitID, Path: comment.Path,
			Line: comment.Line, DiffHunk: comment.DiffHunk, ReviewID: comment.ReviewID,
			HTMLURL: comment.HTMLURL,
		})
	}
	sort.SliceStable(events, func(i, j int) bool {
		left, right := events[i].CreatedAt, events[j].CreatedAt
		if left.IsZero() && right.IsZero() {
			return false
		}
		if left.IsZero() {
			return false
		}
		if right.IsZero() {
			return true
		}
		return left.Before(right)
	})
	return events
}

func cachedPullRequestTimeline(pr PullRequest) []PullRequestTimelineEvent {
	events := []PullRequestTimelineEvent{{
		ID: "opened:0", Type: "opened", Actor: actorOrUnknown(pr.Author), ActorName: actorNameOrUnknown("", pr.Author),
		Body: pr.Description, CreatedAt: pr.CreatedAt, CommitSHA: pr.HeadSHA,
	}}
	if pr.MergedAt != nil {
		actor := pr.MergedBy
		if actor == "" {
			actor = pr.Author
		}
		events = append(events, PullRequestTimelineEvent{
			ID: "cached:merged", Type: "merged", Actor: actorOrUnknown(actor), ActorName: actorNameOrUnknown("", actor),
			CreatedAt: *pr.MergedAt, CommitSHA: pr.MergeCommitSHA,
		})
	} else if pr.ClosedAt != nil {
		events = append(events, PullRequestTimelineEvent{
			ID: "cached:closed", Type: "closed", Actor: actorOrUnknown(pr.Author), ActorName: actorNameOrUnknown("", pr.Author),
			CreatedAt: *pr.ClosedAt,
		})
	}
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].CreatedAt.Before(events[j].CreatedAt)
	})
	return events
}

// GetPullRequest handles GET /projects/:id/pull-requests/:prId and returns the
// normalized PR projection plus its complete, attributable conversation
// timeline. Provider sub-read failures degrade to warnings instead of hiding
// the local projection.
func (h *Handler) GetPullRequest(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	target, err := h.loadPullRequestTarget(c.Request.Context(), projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	ctx := c.Request.Context()
	warnings := []string{}
	if target.Provider == "gitea" && h.git != nil {
		info, err := h.git.GetPullRequest(ctx, target.RepositoryName, target.PullRequest.Number)
		if err == nil {
			timeline, timelineErr := h.git.ListIssueTimeline(ctx, target.RepositoryName, target.PullRequest.Number)
			if timelineErr != nil {
				warnings = append(warnings, "Conversation timeline could not be loaded: "+timelineErr.Error())
			}
			comments, commentsErr := h.git.ListIssueComments(ctx, target.RepositoryName, target.PullRequest.Number)
			if commentsErr != nil {
				warnings = append(warnings, "Conversation comments could not be loaded: "+commentsErr.Error())
			}
			reviews, reviewsErr := h.git.ListPullRequestReviews(ctx, target.RepositoryName, target.PullRequest.Number)
			if reviewsErr != nil {
				warnings = append(warnings, "Reviews could not be loaded: "+reviewsErr.Error())
			}
			reviewComments := make([]gitengine.PullRequestReviewComment, 0)
			for index, review := range reviews {
				if index >= maxReviewDetailReviews {
					warnings = append(warnings, fmt.Sprintf("Inline review comments were bounded to the first %d reviews.", maxReviewDetailReviews))
					break
				}
				if review.CommentsCount <= 0 {
					continue
				}
				items, reviewErr := h.git.ListPullRequestReviewComments(ctx, target.RepositoryName, target.PullRequest.Number, review.ID)
				if reviewErr != nil {
					warnings = append(warnings, fmt.Sprintf("Inline comments for review %d could not be loaded: %v", review.ID, reviewErr))
					continue
				}
				reviewComments = append(reviewComments, items...)
			}
			providerLabels, labelsErr := h.git.ListRepositoryLabels(ctx, target.RepositoryName)
			available := []PullRequestLabel{}
			if labelsErr != nil {
				warnings = append(warnings, "Repository labels could not be loaded: "+labelsErr.Error())
				available = availableLabelsFromInfos([]gitengine.PullRequestInfo{info})
			} else {
				for _, entry := range providerLabels {
					available = append(available, PullRequestLabel{
						ID: entry.ID, Name: entry.Name, Color: entry.Color, Description: entry.Description,
					})
				}
			}
			reviewStatus := ""
			if reviewsErr != nil {
				reviewStatus = target.PullRequest.ReviewStatus
			}
			repositoryTarget := repositoryTarget{
				projectID: projectID, repoID: target.RepositoryID, name: target.RepositoryName,
				defaultBranch: target.DefaultBranch, provider: target.Provider,
			}
			projection, upsertErr := h.upsertProviderPullRequest(ctx, projectID, repositoryTarget, info, reviewStatus)
			if upsertErr != nil {
				apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to cache pull request projection")
				return
			}
			if reviewsErr == nil {
				if syncErr := syncProviderReviews(ctx, h.store.DB(), projection.ID, info.HeadSHA, reviews); syncErr != nil {
					apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to synchronize provider reviews")
					return
				}
				if status, statusErr := recomputePullRequestReviewStatus(ctx, h.store.DB(), projection.ID); statusErr == nil {
					projection.ReviewStatus = status
				}
			}
			pr := pullRequestFromProviderInfo(projectID, repositoryTarget, info, projection)
			events := mergePullRequestTimeline(pr, timeline, comments, reviews, reviewComments)
			dbReviews, err := loadPullRequestReviews(ctx, h.store.DB(), projection.ID)
			if err != nil {
				apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request reviews")
				return
			}
			threads, err := loadPullRequestReviewThreads(ctx, h.store.DB(), projection.ID, pr.HeadSHA)
			if err != nil {
				apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review threads")
				return
			}
			providerInfo := info
			detailTarget := pullRequestTarget{
				ProjectID: projectID, RepositoryID: target.RepositoryID, RepositoryName: target.RepositoryName,
				Provider: target.Provider, DefaultBranch: target.DefaultBranch, PullRequest: pr,
				ProviderInfo: &providerInfo,
			}
			mergeBox, boxErr := h.buildPullRequestMergeBox(ctx, projectID, detailTarget, pr.HeadSHA)
			if boxErr != nil {
				apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to evaluate merge policy")
				return
			}
			c.JSON(http.StatusOK, gin.H{
				"pull_request": pr, "timeline": events, "available_labels": available,
				"warnings": warnings, "source": "provider",
				"reviews": dbReviews, "review_threads": threads, "merge_box": mergeBox,
			})
			return
		}
		warnings = append(warnings, "Live Gitea pull request read failed; showing synchronized projection: "+err.Error())
	} else if target.Provider == "gitea" {
		warnings = append(warnings, "Git integration is not configured; showing synchronized pull request projection.")
	} else {
		warnings = append(warnings, "Pull request provider reads are available for Gitea repositories only; showing synchronized projection.")
	}
	events := cachedPullRequestTimeline(target.PullRequest)
	dbReviews, err := loadPullRequestReviews(ctx, h.store.DB(), target.PullRequest.ID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request reviews")
		return
	}
	headSHA := h.resolvePullRequestHeadSHA(ctx, target)
	threads, err := loadPullRequestReviewThreads(ctx, h.store.DB(), target.PullRequest.ID, headSHA)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review threads")
		return
	}
	mergeBox, err := h.buildPullRequestMergeBox(ctx, projectID, target, headSHA)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to evaluate merge policy")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"pull_request": target.PullRequest, "timeline": events,
		"available_labels": availableLabelsFromRows([]PullRequest{target.PullRequest}),
		"warnings":         warnings, "source": "cache",
		"reviews": dbReviews, "review_threads": threads, "merge_box": mergeBox,
	})
}

// GetPullRequestCommits handles GET /projects/:id/pull-requests/:prId/commits.
func (h *Handler) GetPullRequestCommits(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	target, err := h.loadPullRequestTarget(c.Request.Context(), projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	if !h.requireGiteaRepository(c, target.Provider) {
		return
	}
	page, limit := parsePageLimit(c, 30, 100)
	commits, hasMore, err := h.git.ListPullRequestCommits(c.Request.Context(), target.RepositoryName, target.PullRequest.Number, page, limit)
	if err != nil {
		gitReadError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"number": target.PullRequest.Number, "commits": commits,
		"page": page, "limit": limit, "has_more": hasMore,
	})
}

// PullRequestCheckStep is one step inside a pull request check job.
type PullRequestCheckStep struct {
	Number     int    `json:"number"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DurationMS int64  `json:"duration_ms"`
}

// PullRequestCheck is a required or optional check derived from local build
// evidence and provider commit statuses/branch protections.
type PullRequestCheck struct {
	ID            string                 `json:"id"`
	Kind          string                 `json:"kind"`
	Name          string                 `json:"name"`
	Context       string                 `json:"context"`
	Workflow      string                 `json:"workflow"`
	JobName       string                 `json:"job_name"`
	Event         string                 `json:"event"`
	Status        string                 `json:"status"`
	Conclusion    string                 `json:"conclusion"`
	Required      bool                   `json:"required"`
	RequiredKnown bool                   `json:"required_known"`
	DurationMS    int64                  `json:"duration_ms"`
	FailureReason string                 `json:"failure_reason"`
	Description   string                 `json:"description"`
	LogsURL       string                 `json:"logs_url"`
	ProviderURL   string                 `json:"provider_url"`
	CommitSHA     string                 `json:"commit_sha"`
	BuildID       string                 `json:"build_id,omitempty"`
	JobID         string                 `json:"job_id,omitempty"`
	ExternalID    string                 `json:"external_id,omitempty"`
	Attempt       int                    `json:"attempt,omitempty"`
	StartedAt     *time.Time             `json:"started_at"`
	CompletedAt   *time.Time             `json:"completed_at"`
	Steps         []PullRequestCheckStep `json:"steps"`
}

func normalizeCheckStatus(status, conclusion string) string {
	normalize := func(value string) string {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "success", "succeeded", "passed", "pass":
			return "success"
		case "failure", "failed", "error", "errored":
			return "failure"
		case "cancelled", "canceled", "cancel":
			return "cancelled"
		case "timed_out", "timeout":
			return "timed_out"
		case "skipped", "skip":
			return "skipped"
		case "neutral":
			return "neutral"
		case "warning", "warn":
			return "warning"
		case "pending", "waiting", "requested":
			return "pending"
		case "queued", "waiting_for_runner":
			return "queued"
		case "running", "in_progress", "inprogress":
			return "running"
		case "completed", "complete", "done":
			return ""
		default:
			return ""
		}
	}
	if mapped := normalize(status); mapped != "" {
		return mapped
	}
	if mapped := normalize(conclusion); mapped != "" {
		return mapped
	}
	if strings.EqualFold(strings.TrimSpace(status), "completed") {
		return "success"
	}
	return "queued"
}

func isFailingCheckStatus(status string) bool {
	switch status {
	case "failure", "error", "timed_out", "cancelled":
		return true
	}
	return false
}

func checkFailureReason(status, conclusion, jobName string, steps []PullRequestCheckStep, fallback string) string {
	if !isFailingCheckStatus(status) {
		return ""
	}
	for _, step := range steps {
		if isFailingCheckStatus(step.Status) {
			verb := "failed"
			switch step.Status {
			case "timed_out":
				verb = "timed out"
			case "cancelled":
				verb = "was cancelled"
			}
			return fmt.Sprintf("Step %q %s", step.Name, verb)
		}
	}
	if trimmed := strings.TrimSpace(conclusion); trimmed != "" && !strings.EqualFold(trimmed, "failure") {
		if jobName != "" {
			return fmt.Sprintf("Job %q concluded %s", jobName, trimmed)
		}
		return "Build concluded " + trimmed
	}
	if trimmed := strings.TrimSpace(fallback); trimmed != "" {
		return trimmed
	}
	verb := "failed"
	switch status {
	case "timed_out":
		verb = "timed out"
	case "cancelled":
		verb = "was cancelled"
	}
	if jobName != "" {
		return fmt.Sprintf("Job %q %s", jobName, verb)
	}
	return "Build " + verb
}

func durationMillis(started, completed *time.Time, stored int64) int64 {
	if stored > 0 {
		return stored
	}
	if started != nil && completed != nil && completed.After(*started) {
		return completed.Sub(*started).Milliseconds()
	}
	return 0
}

func buildCheckContext(workflow, jobName, event string) string {
	workflow = strings.TrimSpace(workflow)
	jobName = strings.TrimSpace(jobName)
	event = strings.TrimSpace(event)
	context := ""
	switch {
	case workflow != "" && jobName != "":
		context = workflow + " / " + jobName
	case jobName != "":
		context = jobName
	default:
		context = workflow
	}
	if context != "" && event != "" {
		context += " (" + event + ")"
	}
	return context
}

func matchRequiredContext(pattern, context string) bool {
	pattern = strings.TrimSpace(pattern)
	context = strings.TrimSpace(context)
	if pattern == "" || context == "" {
		return false
	}
	if pattern == context {
		return true
	}
	return wildcardMatch(pattern, context)
}

func wildcardMatch(pattern, value string) bool {
	// Small glob matcher: '*' matches any sequence (including '/'), '?' one
	// rune. Gitea branch protection contexts commonly use exact names or
	// workflow/job prefix globs.
	p, v := []rune(pattern), []rune(value)
	pi, vi := 0, 0
	star, match := -1, 0
	for vi < len(v) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == v[vi]) {
			pi++
			vi++
			continue
		}
		if pi < len(p) && p[pi] == '*' {
			star = pi
			match = vi
			pi++
			continue
		}
		if star >= 0 {
			pi = star + 1
			match++
			vi = match
			continue
		}
		return false
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func requiredContextsForBranch(rules []gitengine.BranchProtection, branch string) []string {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		branch = "main"
	}
	seen := map[string]bool{}
	contexts := []string{}
	for _, rule := range rules {
		ruleName := strings.TrimSpace(rule.RuleName)
		if ruleName == "" || !matchBranchRule(ruleName, branch) {
			continue
		}
		if !rule.EnableStatusCheck {
			continue
		}
		for _, contextPattern := range rule.StatusCheckContexts {
			pattern := strings.TrimSpace(contextPattern)
			if pattern == "" || seen[pattern] {
				continue
			}
			seen[pattern] = true
			contexts = append(contexts, pattern)
		}
	}
	sort.Strings(contexts)
	return contexts
}

func matchBranchRule(rule, branch string) bool {
	if rule == branch {
		return true
	}
	return wildcardMatch(rule, branch)
}

func buildPullRequestChecks(pr PullRequest, builds []Build, requiredContexts []string, requiredKnown bool, statuses []gitengine.CommitStatus, warnings []string) []PullRequestCheck {
	checks := make([]PullRequestCheck, 0)
	jobByContext := map[string]int{}
	for _, build := range builds {
		workflow := ""
		if build.Metadata != nil {
			workflow, _ = build.Metadata["workflow"].(string)
		}
		if strings.TrimSpace(workflow) == "" {
			workflow = firstNonEmptyText(build.Branch, "Build")
		}
		event := firstNonEmptyText(build.TriggerEvent, metadataString(build.Metadata, "event"))
		buildLabel := workflow
		if build.Number != "" {
			buildLabel = workflow + " #" + build.Number
		}
		if len(build.Jobs) > 0 {
			for _, job := range build.Jobs {
				context := buildCheckContext(workflow, job.Name, event)
				status := normalizeCheckStatus(job.Status, job.Conclusion)
				steps := make([]PullRequestCheckStep, 0, len(job.Steps))
				for _, step := range job.Steps {
					steps = append(steps, PullRequestCheckStep{
						Number: step.Number, Name: step.Name,
						Status:     normalizeCheckStatus(step.Status, step.Conclusion),
						Conclusion: step.Conclusion, DurationMS: durationMillis(step.StartedAt, step.CompletedAt, step.DurationMS),
					})
				}
				duration := durationMillis(job.StartedAt, job.CompletedAt, job.DurationMS)
				if duration == 0 && len(build.Jobs) == 1 {
					duration = durationMillis(build.StartedAt, build.CompletedAt, build.DurationMS)
				}
				commitSHA := firstNonEmptyText(job.HeadSHA, build.CommitSHA, pr.HeadSHA)
				check := PullRequestCheck{
					ID: "job:" + job.ID.String(), Kind: "job", Name: job.Name, Context: context,
					Workflow: workflow, JobName: job.Name, Event: event, Status: status,
					Conclusion: job.Conclusion, RequiredKnown: requiredKnown, DurationMS: duration,
					FailureReason: checkFailureReason(status, job.Conclusion, job.Name, steps, ""),
					CommitSHA:     commitSHA, BuildID: build.ID.String(), JobID: job.ID.String(),
					ExternalID: job.ExternalID, Attempt: build.Attempt, StartedAt: job.StartedAt,
					CompletedAt: job.CompletedAt, Steps: steps,
				}
				if check.Conclusion == "" {
					check.Conclusion = job.Conclusion
				}
				if check.ProviderURL == "" {
					check.ProviderURL = job.LogsURL
				}
				if check.Description == "" && buildLabel != "" {
					check.Description = buildLabel
				}
				jobByContext[context] = len(checks)
				checks = append(checks, check)
			}
			continue
		}
		context := strings.TrimSpace(workflow)
		if event != "" {
			context += " (" + event + ")"
		}
		status := normalizeCheckStatus(build.Status, "")
		check := PullRequestCheck{
			ID: "build:" + build.ID.String(), Kind: "run", Name: workflow, Context: context,
			Workflow: workflow, Event: event, Status: status, RequiredKnown: requiredKnown,
			DurationMS:    durationMillis(build.StartedAt, build.CompletedAt, build.DurationMS),
			FailureReason: checkFailureReason(status, "", "", nil, ""),
			Description:   buildLabel, CommitSHA: firstNonEmptyText(build.CommitSHA, pr.HeadSHA),
			BuildID: build.ID.String(), ProviderURL: build.LogsURL, StartedAt: build.StartedAt,
			CompletedAt: build.CompletedAt, Steps: []PullRequestCheckStep{},
		}
		jobByContext[context] = len(checks)
		checks = append(checks, check)
	}
	for _, status := range statuses {
		mapped := normalizeCheckStatus(status.Status, "")
		if index, ok := jobByContext[status.Context]; ok {
			check := &checks[index]
			if check.Description == "" {
				check.Description = status.Description
			}
			if check.ProviderURL == "" {
				check.ProviderURL = status.TargetURL
			}
			if (check.Status == "queued" || check.Status == "pending" || check.Status == "running") && mapped != check.Status {
				if mapped == "success" || isFailingCheckStatus(mapped) || mapped == "skipped" || mapped == "warning" {
					check.Status = mapped
					if isFailingCheckStatus(mapped) {
						check.FailureReason = firstNonEmptyText(check.FailureReason, status.Description, fmt.Sprintf("Commit status %q failed", status.Context))
					}
				}
			}
			continue
		}
		name := strings.TrimSpace(status.Context)
		if name == "" {
			name = "commit status"
		}
		check := PullRequestCheck{
			ID: fmt.Sprintf("status:%d:%s", status.ID, status.Context), Kind: "status", Name: name,
			Context: name, Status: mapped, Conclusion: status.Status, RequiredKnown: requiredKnown,
			Description: status.Description, ProviderURL: status.TargetURL,
			CommitSHA: pr.HeadSHA, Steps: []PullRequestCheckStep{},
			FailureReason: checkFailureReason(mapped, status.Status, "", nil, status.Description),
		}
		checks = append(checks, check)
	}
	matchedRequired := map[string]bool{}
	for i := range checks {
		required := false
		for _, pattern := range requiredContexts {
			if matchRequiredContext(pattern, checks[i].Context) {
				required = true
				matchedRequired[pattern] = true
				break
			}
		}
		checks[i].Required = required
		checks[i].RequiredKnown = requiredKnown
		if checks[i].Steps == nil {
			checks[i].Steps = []PullRequestCheckStep{}
		}
	}
	if requiredKnown {
		for _, pattern := range requiredContexts {
			if matchedRequired[pattern] {
				continue
			}
			checks = append(checks, PullRequestCheck{
				ID: "required:" + pattern, Kind: "required", Name: pattern, Context: pattern,
				Status: "missing", Required: true, RequiredKnown: true,
				FailureReason: "Required check has not reported for this commit",
				CommitSHA:     pr.HeadSHA, Steps: []PullRequestCheckStep{},
			})
		}
	}
	sort.SliceStable(checks, func(i, j int) bool {
		left, right := checks[i], checks[j]
		if left.Required != right.Required {
			return left.Required
		}
		lRank, rRank := checkStatusRank(left.Status), checkStatusRank(right.Status)
		if lRank != rRank {
			return lRank < rRank
		}
		if left.Context != right.Context {
			return left.Context < right.Context
		}
		return left.ID < right.ID
	})
	_ = warnings
	return checks
}

func metadataString(metadata map[string]interface{}, key string) string {
	if metadata == nil {
		return ""
	}
	if value, ok := metadata[key].(string); ok {
		return value
	}
	return ""
}

func checkStatusRank(status string) int {
	switch status {
	case "failure", "error":
		return 0
	case "missing":
		return 1
	case "timed_out", "cancelled":
		return 2
	case "running":
		return 3
	case "queued", "pending":
		return 4
	case "warning":
		return 5
	case "skipped", "neutral":
		return 6
	default:
		return 7
	}
}

func (h *Handler) loadPullRequestBuilds(ctx context.Context, projectID, repoID, prID uuid.UUID, headSHA string) ([]Build, error) {
	rows, err := h.store.DB().Query(ctx, `
		SELECT b.id, b.project_id, COALESCE(b.repository_id::text, ''), b.commit_sha, b.branch, b.provider,
		       COALESCE(b.external_id, ''), COALESCE(b.number, ''), b.status, COALESCE(b.logs_url, ''),
		       COALESCE(b.triggered_by::text, ''), COALESCE(b.metadata, '{}'::jsonb), b.started_at,
		       b.completed_at, b.created_at, b.updated_at, COALESCE(b.pull_request_id::text, ''),
		       COALESCE(b.work_item_id::text, ''), b.attempt, b.trigger_event, b.trigger_actor,
		       COALESCE(b.duration_ms, 0), b.last_seen_at, b.evidence_synced_at
		FROM builds b
		WHERE b.project_id = $1 AND b.repository_id = $2
		  AND (b.pull_request_id = $3 OR ($4 <> '' AND b.commit_sha = $4))
		ORDER BY b.created_at DESC
		LIMIT 60`, projectID, repoID, prID, headSHA)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	builds := []Build{}
	for rows.Next() {
		var b Build
		var repo, triggered, pullRequest, workItem string
		var metadata []byte
		if err := rows.Scan(&b.ID, &b.ProjectID, &repo, &b.CommitSHA, &b.Branch, &b.Provider,
			&b.ExternalID, &b.Number, &b.Status, &b.LogsURL, &triggered, &metadata, &b.StartedAt,
			&b.CompletedAt, &b.CreatedAt, &b.UpdatedAt, &pullRequest, &workItem, &b.Attempt,
			&b.TriggerEvent, &b.TriggerActor, &b.DurationMS, &b.LastSeenAt, &b.EvidenceSyncedAt); err != nil {
			return nil, err
		}
		b.RepositoryID = parseUUIDPtr(repo)
		b.TriggeredBy = parseUUIDPtr(triggered)
		b.PullRequestID = parseUUIDPtr(pullRequest)
		b.WorkItemID = parseUUIDPtr(workItem)
		b.Metadata = map[string]interface{}{}
		if len(metadata) > 0 {
			_ = json.Unmarshal(metadata, &b.Metadata)
		}
		b.Jobs = []BuildJob{}
		b.Artifacts = []BuildArtifact{}
		builds = append(builds, b)
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	if len(builds) == 0 {
		return builds, nil
	}
	workspace := Workspace{Builds: builds}
	index := make(map[uuid.UUID]int, len(builds))
	for i := range workspace.Builds {
		index[workspace.Builds[i].ID] = i
	}
	if err := h.store.loadBuildEvidence(ctx, &workspace, index); err != nil {
		return nil, err
	}
	return workspace.Builds, nil
}

// GetPullRequestChecks handles GET /projects/:id/pull-requests/:prId/checks.
func (h *Handler) GetPullRequestChecks(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	target, err := h.loadPullRequestTarget(c.Request.Context(), projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	ctx := c.Request.Context()
	builds, err := h.loadPullRequestBuilds(ctx, projectID, target.RepositoryID, target.PullRequest.ID, target.PullRequest.HeadSHA)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request checks")
		return
	}
	warnings := []string{}
	statuses := []gitengine.CommitStatus{}
	requiredContexts := []string{}
	requiredKnown := false
	source := "local"
	if target.Provider == "gitea" && h.git != nil {
		source = "provider"
		if strings.TrimSpace(target.PullRequest.HeadSHA) != "" {
			combined, statusErr := h.git.GetCombinedCommitStatus(ctx, target.RepositoryName, target.PullRequest.HeadSHA)
			if statusErr != nil {
				warnings = append(warnings, "Commit statuses could not be loaded: "+statusErr.Error())
			} else {
				statuses = combined.Statuses
			}
		} else {
			warnings = append(warnings, "Pull request has no head commit SHA; provider commit statuses are unavailable.")
		}
		rules, rulesErr := h.git.ListBranchProtections(ctx, target.RepositoryName)
		if rulesErr != nil {
			warnings = append(warnings, "Branch protection rules could not be loaded; required badges are unknown: "+rulesErr.Error())
		} else {
			requiredKnown = true
			branch := firstNonEmptyText(target.PullRequest.TargetBranch, target.DefaultBranch)
			requiredContexts = requiredContextsForBranch(rules, branch)
		}
	} else if target.Provider == "gitea" {
		warnings = append(warnings, "Git integration is not configured; showing local build evidence without provider statuses or required rules.")
	} else {
		warnings = append(warnings, "Provider status checks are available for Gitea repositories only; showing local build evidence.")
	}
	checks := buildPullRequestChecks(target.PullRequest, builds, requiredContexts, requiredKnown, statuses, warnings)
	for i := range checks {
		if checks[i].Kind == "job" && strings.TrimSpace(checks[i].ExternalID) != "" {
			checks[i].LogsURL = fmt.Sprintf("/api/v1/projects/%s/pull-requests/%s/checks/%s/logs",
				projectID.String(), target.PullRequest.ID.String(), checks[i].ExternalID)
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"pull_request_id": target.PullRequest.ID, "number": target.PullRequest.Number,
		"head_sha": target.PullRequest.HeadSHA, "base_branch": firstNonEmptyText(target.PullRequest.TargetBranch, target.DefaultBranch),
		"checks": checks, "required_contexts": requiredContexts, "required_known": requiredKnown,
		"warnings": warnings, "source": source,
	})
}

// GetPullRequestJobLogs handles GET /projects/:id/pull-requests/:prId/checks/:jobId/logs.
// The provider token stays server-side and the job must belong to a build
// associated with this pull request.
func (h *Handler) GetPullRequestJobLogs(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	externalID := strings.TrimSpace(c.Param("jobId"))
	jobID, err := strconv.ParseInt(externalID, 10, 64)
	if err != nil || jobID <= 0 {
		apiError(c, http.StatusBadRequest, "INVALID_ID", "Job ID is not valid")
		return
	}
	target, err := h.loadPullRequestTarget(c.Request.Context(), projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	var exists bool
	err = h.store.DB().QueryRow(c.Request.Context(), `
		SELECT EXISTS (
			SELECT 1 FROM build_jobs bj
			JOIN builds b ON b.id = bj.build_id
			WHERE bj.external_id = $1 AND b.project_id = $2 AND b.repository_id = $3
			  AND (b.pull_request_id = $4 OR ($5 <> '' AND b.commit_sha = $5))
		)`, externalID, projectID, target.RepositoryID, target.PullRequest.ID, target.PullRequest.HeadSHA).Scan(&exists)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to verify check job")
		return
	}
	if !exists {
		apiError(c, http.StatusNotFound, "CHECK_JOB_NOT_FOUND", "Check job not found for this pull request")
		return
	}
	if !h.requireGiteaRepository(c, target.Provider) {
		return
	}
	body, truncated, err := h.git.GetWorkflowJobLogs(c.Request.Context(), target.RepositoryName, jobID)
	if err != nil {
		if strings.Contains(err.Error(), "status 404") {
			apiError(c, http.StatusNotFound, "CHECK_LOG_NOT_FOUND", "The provider has no log for this job")
			return
		}
		gitReadError(c, err)
		return
	}
	text := strings.ToValidUTF8(string(body), "\uFFFD")
	if truncated {
		text += "\n… log truncated by SPM at the 1 MiB bound …\n"
	}
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.String(http.StatusOK, text)
}

// GetPullRequestFiles handles GET /projects/:id/pull-requests/:prId/files with
// provider pagination and diff-backed patches.
func (h *Handler) GetPullRequestFiles(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	target, err := h.loadPullRequestTarget(c.Request.Context(), projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	if !h.requireGiteaRepository(c, target.Provider) {
		return
	}
	page, limit := parsePageLimit(c, 50, 100)
	files, hasMore, patchLimited, err := h.git.ListPullRequestFilesPage(c.Request.Context(), target.RepositoryName, target.PullRequest.Number, page, limit)
	if err != nil {
		gitReadError(c, err)
		return
	}
	warnings := []string{}
	if patchLimited {
		warnings = append(warnings, "Diff exceeded the 2 MiB browser patch bound; some file patches are omitted.")
	}
	c.JSON(http.StatusOK, gin.H{
		"number": target.PullRequest.Number, "files": files, "page": page, "limit": limit,
		"has_more": hasMore, "patch_limited": patchLimited, "warnings": warnings,
	})
}
