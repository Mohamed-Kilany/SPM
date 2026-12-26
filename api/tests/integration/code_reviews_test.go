//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/base64"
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
				"allow_self_approval": false,
				"require_codeowners": true
			}
		}`)
	require.NoError(t, err)

	var workItemID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO work_items (project_id, type, title) VALUES ($1, 'story', 'Review identity policy')
		RETURNING id`, projectID).Scan(&workItemID))
	authorID, author := insertReviewUser(t, pool, "author", "Ada Lovelace")
	reviewerID, reviewer := insertReviewUser(t, pool, "reviewer", "Grace Hopper")
	otherID, other := insertReviewUser(t, pool, "other", "Linus Torvalds")
	for _, userID := range []uuid.UUID{authorID, reviewerID, otherID} {
		_, err := pool.Exec(ctx, `
			INSERT INTO project_members (project_id, user_id, role)
			VALUES ($1,$2,'developer')
			ON CONFLICT (project_id, user_id) DO UPDATE SET role='developer'`, projectID, userID)
		require.NoError(t, err)
	}
	codeownersContent := "*.ts @org/platform-reviewers\n"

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
		case r.Method == http.MethodGet && r.URL.Path == base+"/contents-ext/CODEOWNERS":
			writeJSON(map[string]any{
				"file_contents": map[string]any{
					"type": "file", "name": "CODEOWNERS", "path": "CODEOWNERS",
					"size": len(codeownersContent), "encoding": "utf-8",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == base+"/contents/CODEOWNERS":
			writeJSON(map[string]any{
				"type": "file", "name": "CODEOWNERS", "path": "CODEOWNERS",
				"size": len(codeownersContent), "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(codeownersContent)),
			})
		case r.Method == http.MethodGet && r.URL.Path == base+"/pulls/12/files":
			writeJSON([]map[string]any{{
				"filename": "src/reviews.ts", "status": "modified",
				"additions": 2, "deletions": 1, "changes": 3,
			}})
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
	router.GET("/api/v1/projects/:id/review-teams", handler.ListReviewTeams)
	router.POST("/api/v1/projects/:id/review-teams", handler.CreateReviewTeam)
	router.PUT("/api/v1/projects/:id/review-teams/:teamId", handler.UpdateReviewTeam)
	router.DELETE("/api/v1/projects/:id/review-teams/:teamId", handler.DeleteReviewTeam)
	router.GET("/api/v1/projects/:id/review-queue", handler.GetReviewQueue)
	router.POST("/api/v1/projects/:id/pull-requests/:prId/reviewers", handler.AddPullRequestReviewers)
	router.DELETE("/api/v1/projects/:id/pull-requests/:prId/reviewers/:login", handler.RemovePullRequestReviewer)
	router.DELETE("/api/v1/projects/:id/pull-requests/:prId/reviewer-teams/:team", handler.RemovePullRequestReviewerTeam)
	prPrefix := fmt.Sprintf("/api/v1/projects/%s/pull-requests/%s", projectID, prID)
	teamsPrefix := fmt.Sprintf("/api/v1/projects/%s/review-teams", projectID)
	queuePath := fmt.Sprintf("/api/v1/projects/%s/review-queue", projectID)

	// Review teams are project-scoped, validate active members and back CODEOWNERS.
	teamResp := reviewAPIRequest(t, router, http.MethodPost, teamsPrefix, reviewerID, map[string]any{
		"name": "Platform Reviewers", "slug": "platform-reviewers", "members": []string{reviewer},
	})
	require.Equal(t, http.StatusCreated, teamResp.Code, teamResp.Body.String())
	var reviewTeam workspace.ReviewTeam
	require.NoError(t, json.Unmarshal(teamResp.Body.Bytes(), &reviewTeam))
	assert.Equal(t, "platform-reviewers", reviewTeam.Slug)
	assert.Equal(t, []string{reviewer}, reviewTeam.Members)
	badTeam := reviewAPIRequest(t, router, http.MethodPost, teamsPrefix, reviewerID, map[string]any{
		"name": "Unknown Members", "members": []string{"not_a_project_member"},
	})
	require.Equal(t, http.StatusBadRequest, badTeam.Code, badTeam.Body.String())
	listTeams := reviewAPIRequest(t, router, http.MethodGet, teamsPrefix, uuid.Nil, nil)
	require.Equal(t, http.StatusOK, listTeams.Code, listTeams.Body.String())
	var teamList struct {
		Teams []workspace.ReviewTeam `json:"teams"`
		Count int                    `json:"count"`
	}
	require.NoError(t, json.Unmarshal(listTeams.Body.Bytes(), &teamList))
	assert.Equal(t, 1, teamList.Count)
	require.Len(t, teamList.Teams, 1)

	// Provider detail syncs Gitea's review into first-class rows with identity,
	// commit SHA and an evaluated merge box including CODEOWNERS.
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
	assert.True(t, detailPayload.MergeBox.RequireCodeOwners)
	assert.True(t, detailPayload.MergeBox.CodeOwnersLoaded)
	assert.Equal(t, "CODEOWNERS", detailPayload.MergeBox.CodeOwnersSource)
	require.Len(t, detailPayload.MergeBox.CodeOwnersRequirements, 1)
	assert.True(t, detailPayload.MergeBox.CodeOwnersRequirements[0].Satisfied)
	assert.Contains(t, detailPayload.MergeBox.CodeOwnersRequirements[0].ApprovedBy, "Grace Hopper")

	// Reviewers and teams can be requested, appear in the queue and be removed.
	unknownTeamAssign := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviewers", reviewerID, map[string]any{
		"teams": []string{"missing-team"},
	})
	require.Equal(t, http.StatusBadRequest, unknownTeamAssign.Code, unknownTeamAssign.Body.String())
	assignResp := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviewers", reviewerID, map[string]any{
		"reviewers": []string{other}, "teams": []string{"platform-reviewers"},
	})
	require.Equal(t, http.StatusOK, assignResp.Code, assignResp.Body.String())
	var assignmentResult struct {
		PullRequest workspace.PullRequest                   `json:"pull_request"`
		Assignments []workspace.PullRequestReviewAssignment `json:"assignments"`
	}
	require.NoError(t, json.Unmarshal(assignResp.Body.Bytes(), &assignmentResult))
	assert.ElementsMatch(t, []string{reviewer, other}, assignmentResult.PullRequest.RequestedReviewers)
	assert.Equal(t, []string{"platform-reviewers"}, assignmentResult.PullRequest.RequestedReviewerTeams)
	var sawOtherUser, sawTeamAssignment bool
	for _, assignment := range assignmentResult.Assignments {
		if strings.EqualFold(assignment.Reviewer, other) && assignment.TeamName == "" {
			sawOtherUser = true
		}
		if assignment.TeamID != nil && *assignment.TeamID == reviewTeam.ID && assignment.TeamName == "Platform Reviewers" {
			sawTeamAssignment = true
		}
	}
	assert.True(t, sawOtherUser, "missing direct reviewer assignment: %+v", assignmentResult.Assignments)
	assert.True(t, sawTeamAssignment, "missing team assignment: %+v", assignmentResult.Assignments)

	queueResp := reviewAPIRequest(t, router, http.MethodGet, queuePath, otherID, nil)
	require.Equal(t, http.StatusOK, queueResp.Code, queueResp.Body.String())
	var queuePayload struct {
		Items []workspace.ReviewQueueItem `json:"items"`
		Count int                         `json:"count"`
	}
	require.NoError(t, json.Unmarshal(queueResp.Body.Bytes(), &queuePayload))
	require.Equal(t, 1, queuePayload.Count)
	require.Len(t, queuePayload.Items, 1)
	assert.Equal(t, prID, queuePayload.Items[0].ID)
	assert.Equal(t, "pending", queuePayload.Items[0].MyReviewState)

	teamQueueResp := reviewAPIRequest(t, router, http.MethodGet, queuePath, reviewerID, nil)
	require.Equal(t, http.StatusOK, teamQueueResp.Code, teamQueueResp.Body.String())
	queuePayload = struct {
		Items []workspace.ReviewQueueItem `json:"items"`
		Count int                         `json:"count"`
	}{}
	require.NoError(t, json.Unmarshal(teamQueueResp.Body.Bytes(), &queuePayload))
	require.Equal(t, 1, queuePayload.Count)
	assert.Equal(t, prID, queuePayload.Items[0].ID)
	assert.Equal(t, "approved", queuePayload.Items[0].MyReviewState)

	removeResp := reviewAPIRequest(t, router, http.MethodDelete, prPrefix+"/reviewers/"+other, reviewerID, nil)
	require.Equal(t, http.StatusNoContent, removeResp.Code, removeResp.Body.String())
	removeAgain := reviewAPIRequest(t, router, http.MethodDelete, prPrefix+"/reviewers/"+other, reviewerID, nil)
	require.Equal(t, http.StatusNotFound, removeAgain.Code, removeAgain.Body.String())
	queueResp = reviewAPIRequest(t, router, http.MethodGet, queuePath, otherID, nil)
	require.Equal(t, http.StatusOK, queueResp.Code, queueResp.Body.String())
	queuePayload = struct {
		Items []workspace.ReviewQueueItem `json:"items"`
		Count int                         `json:"count"`
	}{}
	require.NoError(t, json.Unmarshal(queueResp.Body.Bytes(), &queuePayload))
	assert.Equal(t, 0, queuePayload.Count)

	removeTeamResp := reviewAPIRequest(t, router, http.MethodDelete, prPrefix+"/reviewer-teams/platform-reviewers", reviewerID, nil)
	require.Equal(t, http.StatusNoContent, removeTeamResp.Code, removeTeamResp.Body.String())
	removeTeamAgain := reviewAPIRequest(t, router, http.MethodDelete, prPrefix+"/reviewer-teams/platform-reviewers", reviewerID, nil)
	require.Equal(t, http.StatusNotFound, removeTeamAgain.Code, removeTeamAgain.Body.String())
	teamAssignAgain := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/reviewers", reviewerID, map[string]any{
		"teams": []string{"platform-reviewers"},
	})
	require.Equal(t, http.StatusOK, teamAssignAgain.Code, teamAssignAgain.Body.String())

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
		"suggestion": "const stale = false;",
	})
	require.Equal(t, http.StatusCreated, threadResp.Code, threadResp.Body.String())
	var thread workspace.PullRequestReviewThread
	require.NoError(t, json.Unmarshal(threadResp.Body.Bytes(), &thread))
	require.Len(t, thread.Comments, 1)
	assert.Equal(t, "src/reviews.ts", thread.Path)
	assert.Equal(t, 42, thread.Line)
	assert.Equal(t, initialHead, thread.CommitSHA)
	assert.Equal(t, "Grace Hopper", thread.Comments[0].AuthorName)
	assert.Equal(t, "const stale = false;", thread.Comments[0].Suggestion)

	commentResp := reviewAPIRequest(t, router, http.MethodPost, prPrefix+"/threads/"+thread.ID.String()+"/comments", authorID, map[string]any{
		"body": "Covered in the next commit.", "suggestion": "return ok(values);",
	})
	require.Equal(t, http.StatusCreated, commentResp.Code, commentResp.Body.String())
	var comment workspace.PullRequestReviewComment
	require.NoError(t, json.Unmarshal(commentResp.Body.Bytes(), &comment))
	assert.Equal(t, "Ada Lovelace", comment.AuthorName)
	assert.Equal(t, "return ok(values);", comment.Suggestion)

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
	// Provider sync preserves local reviewer and team assignments.
	assert.Contains(t, detailPayload.PullRequest.RequestedReviewers, reviewer)
	assert.NotContains(t, detailPayload.PullRequest.RequestedReviewers, other)
	assert.Contains(t, detailPayload.PullRequest.RequestedReviewerTeams, "platform-reviewers")
	require.Len(t, detailPayload.MergeBox.CodeOwnersRequirements, 1)
	assert.False(t, detailPayload.MergeBox.CodeOwnersRequirements[0].Satisfied)
	assert.Contains(t, strings.Join(detailPayload.MergeBox.Reasons, " "),
		"Code owner approval from @org/platform-reviewers is required for src/reviews.ts")
	// Threads anchored to an older commit are marked stale until resolved.
	require.Len(t, detailPayload.ReviewThreads, 1)
	assert.True(t, detailPayload.ReviewThreads[0].Stale)
	staleResolve := reviewAPIRequest(t, router, http.MethodPatch, prPrefix+"/threads/"+thread.ID.String(), reviewerID, map[string]any{"resolved": true})
	require.Equal(t, http.StatusOK, staleResolve.Code, staleResolve.Body.String())
	var staleResolved workspace.PullRequestReviewThread
	require.NoError(t, json.Unmarshal(staleResolve.Body.Bytes(), &staleResolved))
	assert.True(t, staleResolved.Resolved)
	assert.False(t, staleResolved.Stale)
	staleReopen := reviewAPIRequest(t, router, http.MethodPatch, prPrefix+"/threads/"+thread.ID.String(), reviewerID, map[string]any{"resolved": false})
	require.Equal(t, http.StatusOK, staleReopen.Code, staleReopen.Body.String())
	var staleReopened workspace.PullRequestReviewThread
	require.NoError(t, json.Unmarshal(staleReopen.Body.Bytes(), &staleReopened))
	assert.False(t, staleReopened.Resolved)
	assert.True(t, staleReopened.Stale)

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

	// Updating and deleting a review team keeps assignments and PR arrays consistent.
	updateTeamResp := reviewAPIRequest(t, router, http.MethodPut, teamsPrefix+"/"+reviewTeam.ID.String(), reviewerID, map[string]any{
		"name": "Platform Reviewers", "slug": "platform-reviewers",
		"description": "Updated owners", "members": []string{reviewer, author},
	})
	require.Equal(t, http.StatusOK, updateTeamResp.Code, updateTeamResp.Body.String())
	var updatedTeam workspace.ReviewTeam
	require.NoError(t, json.Unmarshal(updateTeamResp.Body.Bytes(), &updatedTeam))
	assert.Equal(t, "Updated owners", updatedTeam.Description)
	assert.ElementsMatch(t, []string{reviewer, author}, updatedTeam.Members)
	deleteTeamResp := reviewAPIRequest(t, router, http.MethodDelete, teamsPrefix+"/"+reviewTeam.ID.String(), reviewerID, nil)
	require.Equal(t, http.StatusNoContent, deleteTeamResp.Code, deleteTeamResp.Body.String())
	var teamArrayRaw string
	require.NoError(t, pool.QueryRow(ctx, `SELECT requested_reviewer_teams::text FROM pull_requests WHERE id=$1`, prID).Scan(&teamArrayRaw))
	assert.NotContains(t, teamArrayRaw, "platform-reviewers")
	var teamAssignmentCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pr_review_assignments WHERE pull_request_id=$1 AND team_name='Platform Reviewers'`, prID).Scan(&teamAssignmentCount))
	assert.Equal(t, 0, teamAssignmentCount)

	// Review audit trail: submitted, dismissed and denied attempts are recorded.
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review.submitted"), 2)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review.dismissed"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review.rejected"), 2)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review_thread.created"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review_comment.created"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review_thread.resolved"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.review_thread.reopened"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.reviewers.assigned"), 2)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "pull_request.reviewers.removed"), 2)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "review_team.created"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "review_team.updated"), 1)
	assert.GreaterOrEqual(t, reviewAuditCount(t, pool, projectID, "review_team.deleted"), 1)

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
