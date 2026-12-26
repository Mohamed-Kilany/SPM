//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/models"
	"spm-platform/api/internal/workspace"
)

type codeReviewDetailResponse struct {
	PullRequest   workspace.PullRequest               `json:"pull_request"`
	Reviews       []workspace.PullRequestReview       `json:"reviews"`
	ReviewThreads []workspace.PullRequestReviewThread `json:"review_threads"`
	MergeBox      workspace.PullRequestMergeBox       `json:"merge_box"`
	Source        string                              `json:"source"`
	Warnings      []string                            `json:"warnings"`
}

func insertReviewUser(t *testing.T, pool *pgxpool.Pool, prefix, displayName string) (uuid.UUID, string) {
	t.Helper()
	username := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(), `
		INSERT INTO users (username, email, password_hash, role, display_name)
		VALUES ($1, $2, 'integration-hash', 'member', $3)
		RETURNING id`, username, username+"@reviews.test", displayName).Scan(&id))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, id)
	})
	return id, username
}

func reviewAPIRequest(t *testing.T, router http.Handler, method, path string, user uuid.UUID, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	request := httptest.NewRequest(method, path, reader)
	request.Header.Set("Content-Type", "application/json")
	if user != uuid.Nil {
		request.Header.Set("X-Test-User", user.String())
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func reviewAuditCount(t *testing.T, pool *pgxpool.Pool, projectID uuid.UUID, action string) int {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(context.Background(), `
		SELECT count(*) FROM audit_events WHERE project_id=$1 AND action=$2`, projectID, action).Scan(&count))
	return count
}

func TestCodeReviews_IdentityStaleDismissThreadsAndMergePolicy(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("gov03-repo-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)

	_, err := pool.Exec(ctx, `
		UPDATE projects SET settings = $2::jsonb WHERE id=$1`, projectID, `{
			"merge_policy": {
				"require_linked_work_item": true,
				"require_approved_review": true,
				"require_passing_checks": true,
				"required_approvals": 1,
				"allow_self_approval": false
			}
		}`)
	require.NoError(t, err)

	var workItemID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO work_items (project_id, type, title) VALUES ($1, 'story', 'Review identity policy')
		RETURNING id`, projectID).Scan(&workItemID))
	authorID, author := insertReviewUser(t, pool, "author", "Ada Lovelace")
	reviewerID, reviewer := insertReviewUser(t, pool, "reviewer", "Grace Hopper")
	otherID, _ := insertReviewUser(t, pool, "other", "Linus Torvalds")

	const initialHead = "reviewshead111111111111111111111111111111"
	const nextHead = "reviewshead222222222222222222222222222222"
	const mergeHead = "reviewsmerge3333333333333333333333333333"
	reviewedAt := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

	var mu sync.Mutex
	headSHA := initialHead
	prUpdatedAt := reviewedAt.Add(time.Hour)
	providerReviews := []map[string]any{{
		"id": 9, "state": "approved", "body": "Looks good on this commit.",
		"commit_id": initialHead, "comments_count": 0,
		"user":         map[string]any{"login": reviewer, "full_name": "Grace Hopper"},
		"submitted_at": reviewedAt.Format(time.RFC3339),
		"updated_at":   reviewedAt.Format(time.RFC3339),
	}}
	mergeCalled := 0
	checkStatus := "success"

	base := "/api/v1/repos/org/" + repoName
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		writeJSON := func(value any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		}
		mu.Lock()
		currentHead := headSHA
		currentUpdatedAt := prUpdatedAt
		reviews := append([]map[string]any(nil), providerReviews...)
		currentCheckStatus := checkStatus
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == base+"/pulls/12":
			writeJSON(map[string]any{
				"id": 101, "number": 12, "title": "Add review identity", "body": "Implements GOV-03.",
				"state": "open", "draft": false, "merged": false, "mergeable": true,
				"html_url": "http://gitea/org/" + repoName + "/pulls/12",
				"user":     map[string]any{"login": author, "full_name": "Ada Lovelace"},
				"labels":   []map[string]any{},
				"requested_reviewers": []map[string]any{
					{"login": reviewer, "full_name": "Grace Hopper"},
				},
				"head":      map[string]any{"ref": "feature/reviews", "sha": currentHead},
				"base":      map[string]any{"ref": "main", "sha": "reviewsbase00000000000000000000000000000"},
				"additions": 20, "deletions": 4, "changed_files": 2, "comments": 1,
				"created_at": reviewedAt.Add(-time.Hour).Format(time.RFC3339),
				"updated_at": currentUpdatedAt.Format(time.RFC3339),
			})
		case r.Method == http.MethodGet && r.URL.Path == base+"/issues/12/timeline":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == base+"/issues/12/comments":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == base+"/pulls/12/reviews":
			w.Header().Set("X-HasMore", "false")
			writeJSON(reviews)
		case r.Method == http.MethodGet && r.URL.Path == base+"/labels":
			writeJSON([]map[string]any{})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, base+"/commits/") && strings.HasSuffix(r.URL.Path, "/status"):
			writeJSON(map[string]any{
				"sha": currentHead, "state": currentCheckStatus, "total_count": 1,
				"statuses": []map[string]any{{
					"id": 1, "context": "CI / test", "status": currentCheckStatus, "description": "tests",
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == base+"/branch_protections":
			writeJSON([]map[string]any{{
				"rule_name": "main", "enable_status_check": true,
				"status_check_contexts": []string{"CI / test"},
			}})
		case r.Method == http.MethodPost && r.URL.Path == base+"/pulls/12/merge":
			mu.Lock()
			mergeCalled++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			writeJSON(map[string]any{"merged": true})
		case r.Method == http.MethodGet && r.URL.Path == base+"/branches/main":
			writeJSON(map[string]any{"commit": map[string]any{"id": mergeHead}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)

	var prID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO pull_requests (
			repository_id, work_item_id, number, title, description, author, author_id,
			status, review_status, target_branch, head_sha, source_branch
		) VALUES ($1,$2,12,'Add review identity','Implements GOV-03.',$3,$4,
			'open','pending','main',$5,'feature/reviews')
		RETURNING id`, repoID, workItemID, author, authorID, initialHead).Scan(&prID))

	gin.SetMode(gin.TestMode)
	handler := workspace.NewHandler(pool, nil)
	handler.SetGitClient(gitengine.NewWithConfig(provider.URL, "test-token", "org"))
	auditLogger := audit.NewLogger(pool)
	require.NoError(t, auditLogger.EnsurePartitions(ctx, 3))
	handler.SetAuditLogger(auditLogger)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if raw := strings.TrimSpace(c.GetHeader("X-Test-User")); raw != "" {
			if id, parseErr := uuid.Parse(raw); parseErr == nil {
				c.Set(auth.ClaimsKey, &models.AuthClaims{UserID: id.String(), Role: "member"})
			}
		}
		c.Next()
	})
	router.GET("/api/v1/projects/:id/pull-requests/:prId", handler.GetPullRequest)
	router.POST("/api/v1/projects/:id/pull-requests/:prId/reviews", handler.SubmitPullRequestReview)
	router.POST("/api/v1/projects/:id/pull-requests/:prId/reviews/:reviewId/dismiss", handler.DismissPullRequestReview)
	router.POST("/api/v1/projects/:id/pull-requests/:prId/threads", handler.CreatePullRequestReviewThread)
	router.POST("/api/v1/projects/:id/pull-requests/:prId/threads/:threadId/comments", handler.AddPullRequestReviewComment)
	router.PATCH("/api/v1/projects/:id/pull-requests/:prId/threads/:threadId", handler.UpdatePullRequestReviewThread)
	router.POST("/api/v1/projects/:id/pull-requests/:prId/merge", handler.MergePullRequest)
	router.PUT("/api/v1/projects/:id/pull-requests/:prId", handler.UpdatePullRequest)
	prPrefix := fmt.Sprintf("/api/v1/projects/%s/pull-requests/%s", projectID, prID)

	// Provider detail syncs Gitea's review into first-class rows with identity,
	// commit SHA and an evaluated merge box.
	detail := reviewAPIRequest(t, router, http.MethodGet, prPrefix, uuid.Nil, nil)
	require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
	var detailPayload codeReviewDetailResponse
	require.NoError(t, json.Unmarshal(detail.Body.Bytes(), &detailPayload))
	assert.Equal(t, "provider", detailPayload.Source)
	require.Len(t, detailPayload.Reviews, 1)
	assert.Equal(t, "approved", detailPayload.Reviews[0].State)
	assert.Equal(t, "gitea", detailPayload.Reviews[0].Provider)
	assert.Equal(t, reviewer, detailPayload.Reviews[0].Reviewer)
	require.NotNil(t, detailPayload.Reviews[0].ReviewerID)
	assert.Equal(t, reviewerID, *detailPayload.Reviews[0].ReviewerID)
	assert.Equal(t, initialHead, detailPayload.Reviews[0].CommitSHA)
	assert.Equal(t, "approved", detailPayload.PullRequest.ReviewStatus)
	assert.False(t, detailPayload.MergeBox.Blocked, detailPayload.MergeBox.Reasons)
	assert.Equal(t, 1, detailPayload.MergeBox.ApprovalCount)
	assert.Equal(t, []string{"Grace Hopper"}, detailPayload.MergeBox.Approvals)

	var storedReviewStatus string
	require.NoError(t, pool.QueryRow(ctx, `SELECT review_status FROM pull_requests WHERE id=$1`, prID).Scan(&storedReviewStatus))
	assert.Equal(t, "approved", storedReviewStatus)

	// Anti-self-approval is enforced server-side from the authenticated actor.
	selfApproval := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviews", authorID, map[string]any{"state": "approved"})
	require.Equal(t, http.StatusForbidden, selfApproval.Code, selfApproval.Body.String())
	assert.Contains(t, selfApproval.Body.String(), "SELF_APPROVAL_FORBIDDEN")

	// Duplicate approval for the same reviewer and head SHA is rejected.
	duplicate := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviews", reviewerID, map[string]any{"state": "approved"})
	require.Equal(t, http.StatusConflict, duplicate.Code, duplicate.Body.String())
	assert.Contains(t, duplicate.Body.String(), "DUPLICATE_REVIEW")

	// Request-changes blocks merge and client review_status cannot override it.
	changes := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviews", otherID, map[string]any{
		"state": "changes_requested", "body": "Please cover the stale approval path.",
	})
	require.Equal(t, http.StatusCreated, changes.Code, changes.Body.String())
	var changeReview workspace.PullRequestReview
	require.NoError(t, json.Unmarshal(changes.Body.Bytes(), &changeReview))
	assert.Equal(t, "changes_requested", changeReview.State)
	assert.Equal(t, "Linus Torvalds", changeReview.ReviewerName)

	override := reviewAPIRequest(t, router, http.MethodPut, prPrefix, otherID, map[string]any{
		"title": "Add review identity", "description": "Implements GOV-03.", "status": "open",
		"target_branch": "main", "review_status": "approved",
	})
	require.Equal(t, http.StatusOK, override.Code, override.Body.String())
	require.NoError(t, pool.QueryRow(ctx, `SELECT review_status FROM pull_requests WHERE id=$1`, prID).Scan(&storedReviewStatus))
	assert.Equal(t, "changes_requested", storedReviewStatus)

	blockedMerge := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/merge", otherID, map[string]any{})
	require.Equal(t, http.StatusUnprocessableEntity, blockedMerge.Code, blockedMerge.Body.String())
	var blockedPayload struct {
		Error    map[string]any                `json:"error"`
		Details  []string                      `json:"details"`
		MergeBox workspace.PullRequestMergeBox `json:"merge_box"`
	}
	require.NoError(t, json.Unmarshal(blockedMerge.Body.Bytes(), &blockedPayload))
	assert.Equal(t, "MERGE_POLICY_BLOCKED", blockedPayload.Error["code"])
	assert.True(t, blockedPayload.MergeBox.Blocked)
	require.NotEmpty(t, blockedPayload.MergeBox.Reasons)
	assert.Contains(t, strings.Join(blockedPayload.MergeBox.Reasons, " "), "Changes requested by Linus Torvalds")
	mu.Lock()
	assert.Equal(t, 0, mergeCalled)
	mu.Unlock()

	// The pull request author cannot dismiss reviews while self-approval is forbidden.
	authorDismiss := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviews/"+changeReview.ID.String()+"/dismiss", authorID, map[string]any{"reason": "ship it"})
	require.Equal(t, http.StatusForbidden, authorDismiss.Code, authorDismiss.Body.String())

	// Another authorized reviewer can dismiss the changes request.
	dismiss := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviews/"+changeReview.ID.String()+"/dismiss", reviewerID, map[string]any{"reason": "Addressed in the follow-up"})
	require.Equal(t, http.StatusOK, dismiss.Code, dismiss.Body.String())
	var dismissed workspace.PullRequestReview
	require.NoError(t, json.Unmarshal(dismiss.Body.Bytes(), &dismissed))
	assert.Equal(t, "dismissed", dismissed.State)
	assert.Equal(t, "Addressed in the follow-up", dismissed.DismissalReason)
	require.NoError(t, pool.QueryRow(ctx, `SELECT review_status FROM pull_requests WHERE id=$1`, prID).Scan(&storedReviewStatus))
	assert.Equal(t, "approved", storedReviewStatus)

	// Threaded comments are created, replied to, resolved and reopened with attribution.
	threadResp := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/threads", reviewerID, map[string]any{
		"path": "src/reviews.ts", "line": 42, "body": "Please handle the stale case.",
	})
	require.Equal(t, http.StatusCreated, threadResp.Code, threadResp.Body.String())
	var thread workspace.PullRequestReviewThread
	require.NoError(t, json.Unmarshal(threadResp.Body.Bytes(), &thread))
	require.Len(t, thread.Comments, 1)
	assert.Equal(t, "src/reviews.ts", thread.Path)
	assert.Equal(t, 42, thread.Line)
	assert.Equal(t, initialHead, thread.CommitSHA)
	assert.Equal(t, "Grace Hopper", thread.Comments[0].AuthorName)

	commentResp := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/threads/"+thread.ID.String()+"/comments", authorID, map[string]any{
		"body": "Covered in the next commit.",
	})
	require.Equal(t, http.StatusCreated, commentResp.Code, commentResp.Body.String())
	var comment workspace.PullRequestReviewComment
	require.NoError(t, json.Unmarshal(commentResp.Body.Bytes(), &comment))
	assert.Equal(t, "Ada Lovelace", comment.AuthorName)

	resolveResp := reviewAPIRequest(t, router, http.MethodPatch, prPrefix+"/threads/"+thread.ID.String(), reviewerID, map[string]any{"resolved": true})
	require.Equal(t, http.StatusOK, resolveResp.Code, resolveResp.Body.String())
	var resolvedThread workspace.PullRequestReviewThread
	require.NoError(t, json.Unmarshal(resolveResp.Body.Bytes(), &resolvedThread))
	assert.True(t, resolvedThread.Resolved)
	require.NotNil(t, resolvedThread.ResolvedBy)
	assert.Equal(t, reviewerID, *resolvedThread.ResolvedBy)
	require.Len(t, resolvedThread.Comments, 2)

	reopenResp := reviewAPIRequest(t, router, http.MethodPatch, prPrefix+"/threads/"+thread.ID.String(), reviewerID, map[string]any{"resolved": false})
	require.Equal(t, http.StatusOK, reopenResp.Code, reopenResp.Body.String())
	var reopenedThread workspace.PullRequestReviewThread
	require.NoError(t, json.Unmarshal(reopenResp.Body.Bytes(), &reopenedThread))
	assert.False(t, reopenedThread.Resolved)
	assert.Nil(t, reopenedThread.ResolvedBy)

	// A new push marks the old approval stale and blocks merge until renewed.
	mu.Lock()
	headSHA = nextHead
	prUpdatedAt = reviewedAt.Add(2 * time.Hour)
	mu.Unlock()
	detail = reviewAPIRequest(t, router, http.MethodGet, prPrefix, uuid.Nil, nil)
	require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
	detailPayload = codeReviewDetailResponse{}
	require.NoError(t, json.Unmarshal(detail.Body.Bytes(), &detailPayload))
	assert.Equal(t, nextHead, detailPayload.PullRequest.HeadSHA)
	assert.Equal(t, "pending", detailPayload.PullRequest.ReviewStatus)
	assert.True(t, detailPayload.MergeBox.Blocked)
	assert.Contains(t, strings.Join(detailPayload.MergeBox.Reasons, " "), "Stale approvals from Grace Hopper")
	assert.ElementsMatch(t, []string{"Grace Hopper"}, detailPayload.MergeBox.StaleApprovals)
	assert.Equal(t, 0, detailPayload.MergeBox.ApprovalCount)

	// A stale approval is rejected as duplicate only after renewal; renewal on
	// the new head succeeds and unblocks merge.
	renew := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviews", reviewerID, map[string]any{
		"state": "approved", "body": "Re-reviewed on the new head.", "commit_sha": "client-sha-ignored",
	})
	require.Equal(t, http.StatusCreated, renew.Code, renew.Body.String())
	var renewed workspace.PullRequestReview
	require.NoError(t, json.Unmarshal(renew.Body.Bytes(), &renewed))
	assert.Equal(t, nextHead, renewed.CommitSHA)
	assert.Equal(t, "spm", renewed.Provider)
	require.NoError(t, pool.QueryRow(ctx, `SELECT review_status FROM pull_requests WHERE id=$1`, prID).Scan(&storedReviewStatus))
	assert.Equal(t, "approved", storedReviewStatus)

	duplicateNew := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviews", reviewerID, map[string]any{"state": "approved"})
	require.Equal(t, http.StatusConflict, duplicateNew.Code, duplicateNew.Body.String())

	// A failing required check blocks merge and is explained in the merge box.
	mu.Lock()
	checkStatus = "failure"
	mu.Unlock()
	detail = reviewAPIRequest(t, router, http.MethodGet, prPrefix, uuid.Nil, nil)
	require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
	detailPayload = codeReviewDetailResponse{}
	require.NoError(t, json.Unmarshal(detail.Body.Bytes(), &detailPayload))
	assert.True(t, detailPayload.MergeBox.Blocked)
	assert.Contains(t, detailPayload.MergeBox.FailingChecks, "CI / test")
	assert.Contains(t, strings.Join(detailPayload.MergeBox.Reasons, " "), `Required check "CI / test" did not pass`)

	// All policy gates pass once the required check is green; the provider merge
	// runs and the merged projection records server-side approval evidence.
	mu.Lock()
	checkStatus = "success"
	mu.Unlock()
	mergeResp := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/merge", reviewerID, map[string]any{})
	require.Equal(t, http.StatusOK, mergeResp.Code, mergeResp.Body.String())
	mu.Lock()
	assert.Equal(t, 1, mergeCalled)
	mu.Unlock()
	var mergedStatus, mergedSHA string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status, merge_commit_sha FROM pull_requests WHERE id=$1`, prID).Scan(&mergedStatus, &mergedSHA))
	assert.Equal(t, "merged", mergedStatus)
	assert.Equal(t, mergeHead, mergedSHA)

	// Review audit trail: submitted, dismissed and denied attempts are recorded.
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review.submitted"), 2)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review.dismissed"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review.rejected"), 2)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review_thread.created"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review_comment.created"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review_thread.resolved"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review_thread.reopened"), 1)

	var threadCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pr_review_threads WHERE pull_request_id=$1`, prID).Scan(&threadCount))
	assert.Equal(t, 1, threadCount)
	var commentCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pr_review_comments WHERE pull_request_id=$1`, prID).Scan(&commentCount))
	assert.Equal(t, 2, commentCount)
	var dismissedCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pr_reviews WHERE pull_request_id=$1 AND state='dismissed'`, prID).Scan(&dismissedCount))
	assert.Equal(t, 1, dismissedCount)
}
