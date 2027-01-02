//go:build integration

package integration

import (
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/models"
	"spm-platform/api/internal/workspace"
)

func TestMergePolicy_StrategyConflictFreshnessAndIdempotency(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("cod05-repo-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)

	var workItemID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO work_items (project_id, type, title)
		VALUES ($1, 'bug', 'Resolve merge conflict evidence')
		RETURNING id`, projectID).Scan(&workItemID))

	const headSHA = "cod05head111111111111111111111111111111"
	const mergeSHA = "cod05merge22222222222222222222222222222"
	const sourceBranch = "feature/merge-policy"
	var branchID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO git_branches (repository_id, work_item_id, name, head_commit_sha, status)
		VALUES ($1, $2, $3, $4, 'active')
		RETURNING id`, repoID, workItemID, sourceBranch, headSHA).Scan(&branchID))

	var prID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO pull_requests (
			repository_id, work_item_id, source_branch_id, number, title, description,
			author, status, review_status, target_branch, head_sha, source_branch
		) VALUES ($1, $2, $3, 7, 'Merge policy PR', 'Exercises COD-05.',
			'ada', 'open', 'pending', 'main', $4, $5)
		RETURNING id`, repoID, workItemID, branchID, headSHA, sourceBranch).Scan(&prID))

	var mu sync.Mutex
	mergeable := true
	behindBy := 0
	raceConflict := false
	compareCalls := 0
	mergeCalls := 0
	var mergeBody map[string]interface{}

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
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base+"/pulls/7":
			mu.Lock()
			currentMergeable := mergeable
			mu.Unlock()
			writeJSON(map[string]any{
				"id": 77, "number": 7, "title": "Merge policy PR", "body": "Exercises COD-05.",
				"state": "open", "draft": false, "merged": false, "mergeable": currentMergeable,
				"html_url":            "http://gitea/org/" + repoName + "/pulls/7",
				"user":                map[string]any{"login": "ada", "full_name": "Ada Lovelace"},
				"labels":              []map[string]any{},
				"requested_reviewers": []map[string]any{},
				"head":                map[string]any{"ref": sourceBranch, "sha": headSHA},
				"base":                map[string]any{"ref": "main", "sha": "cod05base"},
				"additions":           5, "deletions": 1, "changed_files": 1, "comments": 0,
				"created_at": "2026-12-26T09:00:00Z", "updated_at": "2026-12-26T10:00:00Z",
			})
		case r.Method == http.MethodGet && r.URL.Path == base+"/issues/7/timeline":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == base+"/issues/7/comments":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == base+"/pulls/7/reviews":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == base+"/labels":
			writeJSON([]map[string]any{})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, base+"/compare/"):
			mu.Lock()
			compareCalls++
			currentBehind := behindBy
			mu.Unlock()
			writeJSON(map[string]any{
				"total_commits": currentBehind,
				"commits":       []map[string]any{},
			})
		case r.Method == http.MethodPost && r.URL.Path == base+"/pulls/7/merge":
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			mergeCalls++
			mergeBody = body
			shouldConflict := raceConflict
			mu.Unlock()
			if shouldConflict {
				w.WriteHeader(http.StatusConflict)
				writeJSON(map[string]any{"message": "Merge conflict between branches"})
				return
			}
			w.WriteHeader(http.StatusOK)
			writeJSON(map[string]any{"merged": true})
		case r.Method == http.MethodGet && r.URL.Path == base+"/branches/main":
			writeJSON(map[string]any{"commit": map[string]any{"id": mergeSHA}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)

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
	router.PUT("/api/v1/projects/:id/settings", handler.UpdateSettings)
	router.GET("/api/v1/projects/:id/pull-requests/:prId", handler.GetPullRequest)
	router.POST("/api/v1/projects/:id/pull-requests/:prId/merge", handler.MergePullRequest)
	router.PUT("/api/v1/projects/:id/pull-requests/:prId", handler.UpdatePullRequest)
	prPath := fmt.Sprintf("/api/v1/projects/%s/pull-requests/%s", projectID, prID)
	settingsPath := fmt.Sprintf("/api/v1/projects/%s/settings", projectID)

	// Settings validation rejects empty/unsupported merge methods and a
	// default outside the allowed subset before persisting anything.
	baseSettings := workspace.DefaultProjectSettings()
	baseSettings.MergePolicy.RequireLinkedWorkItem = false
	baseSettings.MergePolicy.RequireApprovedReview = false
	baseSettings.MergePolicy.RequirePassingChecks = false
	baseSettings.MergePolicy.RequiredApprovals = 0
	baseSettings.MergePolicy.RequireCodeOwners = false

	emptyMethods := baseSettings
	emptyMethods.MergePolicy.AllowedMergeMethods = []string{}
	emptyResp := reviewAPIRequest(t, router, http.MethodPut, settingsPath, uuid.Nil, emptyMethods)
	assert.Equal(t, http.StatusBadRequest, emptyResp.Code, emptyResp.Body.String())
	assert.Contains(t, emptyResp.Body.String(), "At least one merge method must be allowed")

	unsupportedMethods := baseSettings
	unsupportedMethods.MergePolicy.AllowedMergeMethods = []string{"merge", "octopus"}
	unsupportedResp := reviewAPIRequest(t, router, http.MethodPut, settingsPath, uuid.Nil, unsupportedMethods)
	assert.Equal(t, http.StatusBadRequest, unsupportedResp.Code, unsupportedResp.Body.String())
	assert.Contains(t, unsupportedResp.Body.String(), "Unsupported merge method")

	invalidDefault := baseSettings
	invalidDefault.MergePolicy.AllowedMergeMethods = []string{"squash"}
	invalidDefault.MergePolicy.DefaultMergeMethod = "merge"
	invalidDefaultResp := reviewAPIRequest(t, router, http.MethodPut, settingsPath, uuid.Nil, invalidDefault)
	assert.Equal(t, http.StatusBadRequest, invalidDefaultResp.Code, invalidDefaultResp.Body.String())
	assert.Contains(t, invalidDefaultResp.Body.String(), "must be one of the allowed methods")

	validSettings := baseSettings
	validSettings.MergePolicy.AllowedMergeMethods = []string{"squash", "merge"}
	validSettings.MergePolicy.DefaultMergeMethod = "squash"
	validSettings.MergePolicy.RequireBranchUpToDate = true
	validSettings.MergePolicy.DeleteBranchOnMerge = false
	settingsResp := reviewAPIRequest(t, router, http.MethodPut, settingsPath, uuid.Nil, validSettings)
	require.Equal(t, http.StatusOK, settingsResp.Code, settingsResp.Body.String())
	var savedSettings workspace.ProjectSettings
	require.NoError(t, json.Unmarshal(settingsResp.Body.Bytes(), &savedSettings))
	assert.Equal(t, []string{"merge", "squash"}, savedSettings.MergePolicy.AllowedMergeMethods)
	assert.Equal(t, "squash", savedSettings.MergePolicy.DefaultMergeMethod)
	assert.True(t, savedSettings.MergePolicy.RequireBranchUpToDate)

	// Detail publishes merge methods, default, conflict and freshness state.
	detailResp := reviewAPIRequest(t, router, http.MethodGet, prPath, uuid.Nil, nil)
	require.Equal(t, http.StatusOK, detailResp.Code, detailResp.Body.String())
	var detail codeReviewDetailResponse
	require.NoError(t, json.Unmarshal(detailResp.Body.Bytes(), &detail))
	assert.False(t, detail.MergeBox.Blocked, detail.MergeBox.Reasons)
	assert.Equal(t, []string{"merge", "squash"}, detail.MergeBox.AllowedMergeMethods)
	assert.Equal(t, "squash", detail.MergeBox.DefaultMergeMethod)
	assert.True(t, detail.MergeBox.RequireBranchUpToDate)
	assert.False(t, detail.MergeBox.DeleteBranchOnMerge)
	assert.Equal(t, "main", detail.MergeBox.TargetBranch)
	assert.True(t, detail.MergeBox.MergeableKnown)
	assert.True(t, detail.MergeBox.Mergeable)
	assert.False(t, detail.MergeBox.HasConflicts)
	assert.True(t, detail.MergeBox.BranchUpToDateKnown)
	assert.True(t, detail.MergeBox.BranchUpToDate)
	assert.Equal(t, 0, detail.MergeBox.BranchBehindBy)

	// Conflicts are detected before merge and block provider invocation.
	mu.Lock()
	mergeable = false
	mu.Unlock()
	conflictDetail := reviewAPIRequest(t, router, http.MethodGet, prPath, uuid.Nil, nil)
	require.Equal(t, http.StatusOK, conflictDetail.Code, conflictDetail.Body.String())
	detail = codeReviewDetailResponse{}
	require.NoError(t, json.Unmarshal(conflictDetail.Body.Bytes(), &detail))
	assert.True(t, detail.MergeBox.Blocked)
	assert.True(t, detail.MergeBox.HasConflicts)
	assert.Contains(t, strings.Join(detail.MergeBox.Reasons, " "), "Merge conflict")
	assert.Contains(t, strings.Join(detail.MergeBox.Reasons, " "), "main")
	conflictMerge := reviewAPIRequest(t, router, http.MethodPost, prPath+"/merge", uuid.Nil, map[string]any{"strategy": "squash"})
	assert.Equal(t, http.StatusUnprocessableEntity, conflictMerge.Code, conflictMerge.Body.String())
	assert.Contains(t, conflictMerge.Body.String(), "MERGE_POLICY_BLOCKED")
	assert.Contains(t, conflictMerge.Body.String(), "Merge conflict")
	mu.Lock()
	assert.Equal(t, 0, mergeCalls)
	mergeable = true
	mu.Unlock()

	// A provider-side conflict race is classified explicitly and not merged.
	mu.Lock()
	raceConflict = true
	mu.Unlock()
	raceResp := reviewAPIRequest(t, router, http.MethodPost, prPath+"/merge", uuid.Nil, map[string]any{"strategy": "squash"})
	assert.Equal(t, http.StatusUnprocessableEntity, raceResp.Code, raceResp.Body.String())
	assert.Contains(t, raceResp.Body.String(), "MERGE_CONFLICT")
	assert.Contains(t, raceResp.Body.String(), `"has_conflicts":true`)
	mu.Lock()
	raceConflict = false
	assert.Equal(t, 1, mergeCalls)
	mu.Unlock()

	// Disallowed methods and behind branches are blocked with explicit reasons.
	disallowedResp := reviewAPIRequest(t, router, http.MethodPost, prPath+"/merge", uuid.Nil, map[string]any{"strategy": "rebase"})
	assert.Equal(t, http.StatusUnprocessableEntity, disallowedResp.Code, disallowedResp.Body.String())
	assert.Contains(t, disallowedResp.Body.String(), "not allowed by project policy")

	mu.Lock()
	behindBy = 2
	mu.Unlock()
	behindResp := reviewAPIRequest(t, router, http.MethodPost, prPath+"/merge", uuid.Nil, map[string]any{"strategy": "merge"})
	assert.Equal(t, http.StatusUnprocessableEntity, behindResp.Code, behindResp.Body.String())
	assert.Contains(t, behindResp.Body.String(), "2 commit(s) behind")
	mu.Lock()
	assert.Equal(t, 1, mergeCalls)
	assert.GreaterOrEqual(t, compareCalls, 4)
	behindBy = 0
	mu.Unlock()

	// The default strategy (squash), explicit commit message and delete-branch
	// override reach the provider and update local links atomically.
	mergeResp := reviewAPIRequest(t, router, http.MethodPost, prPath+"/merge", uuid.Nil, map[string]any{
		"commit_message": "Squash merge COD-05", "delete_branch": true,
	})
	require.Equal(t, http.StatusOK, mergeResp.Code, mergeResp.Body.String())
	var mergeResult struct {
		ID             uuid.UUID                     `json:"id"`
		Status         string                        `json:"status"`
		Number         int                           `json:"number"`
		MergeCommitSHA string                        `json:"merge_commit_sha"`
		Strategy       string                        `json:"strategy"`
		DeleteBranch   bool                          `json:"delete_branch"`
		AlreadyMerged  bool                          `json:"already_merged"`
		MergeBox       workspace.PullRequestMergeBox `json:"merge_box"`
	}
	require.NoError(t, json.Unmarshal(mergeResp.Body.Bytes(), &mergeResult))
	assert.Equal(t, prID, mergeResult.ID)
	assert.Equal(t, "merged", mergeResult.Status)
	assert.Equal(t, 7, mergeResult.Number)
	assert.Equal(t, mergeSHA, mergeResult.MergeCommitSHA)
	assert.Equal(t, "squash", mergeResult.Strategy)
	assert.True(t, mergeResult.DeleteBranch)
	assert.False(t, mergeResult.AlreadyMerged)
	assert.False(t, mergeResult.MergeBox.Blocked)
	mu.Lock()
	assert.Equal(t, 2, mergeCalls)
	assert.Equal(t, "squash", mergeBody["do"])
	assert.Equal(t, "Squash merge COD-05", mergeBody["merge_message_field"])
	assert.Equal(t, headSHA, mergeBody["head_commit_id"])
	assert.Equal(t, true, mergeBody["delete_branch_after_merge"])
	for key := range mergeBody {
		assert.Equal(t, strings.ToLower(key), key, "provider merge payload keys must be lowercase")
	}
	mu.Unlock()

	var storedStatus, storedSHA string
	var mergedAt *time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT status, merge_commit_sha, merged_at FROM pull_requests WHERE id=$1`, prID).
		Scan(&storedStatus, &storedSHA, &mergedAt))
	assert.Equal(t, "merged", storedStatus)
	assert.Equal(t, mergeSHA, storedSHA)
	assert.NotNil(t, mergedAt)

	var branchStatus string
	var branchMergedAt *time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT status, merged_at FROM git_branches WHERE id=$1`, branchID).
		Scan(&branchStatus, &branchMergedAt))
	assert.Equal(t, "deleted", branchStatus)
	assert.NotNil(t, branchMergedAt)

	var workItemStatus string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM work_items WHERE id=$1`, workItemID).Scan(&workItemStatus))
	assert.Equal(t, "fixed", workItemStatus)

	assert.Equal(t, 1, reviewAuditCount(t, pool, projectID, "pull_request.merge"))
	var auditStrategy string
	var auditDelete bool
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COALESCE(after_state->>'strategy',''), COALESCE((after_state->>'delete_branch')::boolean,false)
		FROM audit_events WHERE project_id=$1 AND action='pull_request.merge'
		ORDER BY occurred_at DESC LIMIT 1`, projectID).Scan(&auditStrategy, &auditDelete))
	assert.Equal(t, "squash", auditStrategy)
	assert.True(t, auditDelete)

	var mergeActivityCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM activity_events
		WHERE project_id=$1 AND entity_id=$2 AND action='merged'`, projectID, prID).Scan(&mergeActivityCount))
	assert.Equal(t, 1, mergeActivityCount)

	// Repeated POST and PUT merges return the stable merged result without a
	// second provider call, audit row or merge activity.
	repeatResp := reviewAPIRequest(t, router, http.MethodPost, prPath+"/merge", uuid.Nil, map[string]any{})
	require.Equal(t, http.StatusOK, repeatResp.Code, repeatResp.Body.String())
	var repeatResult struct {
		Status         string `json:"status"`
		MergeCommitSHA string `json:"merge_commit_sha"`
		AlreadyMerged  bool   `json:"already_merged"`
	}
	require.NoError(t, json.Unmarshal(repeatResp.Body.Bytes(), &repeatResult))
	assert.Equal(t, "merged", repeatResult.Status)
	assert.Equal(t, mergeSHA, repeatResult.MergeCommitSHA)
	assert.True(t, repeatResult.AlreadyMerged)

	repeatPutResp := reviewAPIRequest(t, router, http.MethodPut, prPath, uuid.Nil, map[string]any{
		"title": "Merge policy PR", "description": "Exercises COD-05.",
		"status": "merged", "target_branch": "main",
	})
	require.Equal(t, http.StatusOK, repeatPutResp.Code, repeatPutResp.Body.String())

	mu.Lock()
	assert.Equal(t, 2, mergeCalls)
	mu.Unlock()
	assert.Equal(t, 1, reviewAuditCount(t, pool, projectID, "pull_request.merge"))
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM activity_events
		WHERE project_id=$1 AND entity_id=$2 AND action='merged'`, projectID, prID).Scan(&mergeActivityCount))
	assert.Equal(t, 1, mergeActivityCount)
}
