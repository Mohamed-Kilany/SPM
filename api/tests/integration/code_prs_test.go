//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/workspace"
)

type codePRListResponse struct {
	PullRequests    []workspace.PullRequest      `json:"pull_requests"`
	Page            int                          `json:"page"`
	Limit           int                          `json:"limit"`
	HasMore         bool                         `json:"has_more"`
	Source          string                       `json:"source"`
	Warnings        []string                     `json:"warnings"`
	AvailableLabels []workspace.PullRequestLabel `json:"available_labels"`
	Filters         struct {
		State    string `json:"state"`
		Author   string `json:"author"`
		Reviewer string `json:"reviewer"`
		Label    string `json:"label"`
	} `json:"filters"`
}

type codePRDetailResponse struct {
	PullRequest     workspace.PullRequest                `json:"pull_request"`
	Timeline        []workspace.PullRequestTimelineEvent `json:"timeline"`
	AvailableLabels []workspace.PullRequestLabel         `json:"available_labels"`
	Warnings        []string                             `json:"warnings"`
	Source          string                               `json:"source"`
}

type codePRChecksResponse struct {
	PullRequestID    string                       `json:"pull_request_id"`
	Number           int                          `json:"number"`
	HeadSHA          string                       `json:"head_sha"`
	BaseBranch       string                       `json:"base_branch"`
	Checks           []workspace.PullRequestCheck `json:"checks"`
	RequiredContexts []string                     `json:"required_contexts"`
	RequiredKnown    bool                         `json:"required_known"`
	Warnings         []string                     `json:"warnings"`
	Source           string                       `json:"source"`
}

type codePRCommitsResponse struct {
	Number  int                           `json:"number"`
	Commits []gitengine.PullRequestCommit `json:"commits"`
	Page    int                           `json:"page"`
	Limit   int                           `json:"limit"`
	HasMore bool                          `json:"has_more"`
}

type codePRFilesResponse struct {
	Number       int                         `json:"number"`
	Files        []gitengine.PullRequestFile `json:"files"`
	Page         int                         `json:"page"`
	Limit        int                         `json:"limit"`
	HasMore      bool                        `json:"has_more"`
	PatchLimited bool                        `json:"patch_limited"`
	Warnings     []string                    `json:"warnings"`
}

func TestCodePullRequests_ListDetailChecksFilesLogsAndCacheFallback(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("cod03-repo-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)

	const headSHA = "headsha1234567890abcdef1234567890abcdef12"
	pr := map[string]any{
		"id": 101, "number": 12, "title": "Add required checks", "body": "Makes checks visible.",
		"state": "open", "draft": false, "merged": false, "mergeable": true,
		"html_url": "http://gitea/org/" + repoName + "/pulls/12",
		"user":     map[string]any{"login": "ada", "full_name": "Ada Lovelace"},
		"labels":   []map[string]any{{"id": 1, "name": "bug", "color": "dc2626", "description": "Defect"}},
		"requested_reviewers": []map[string]any{
			{"login": "grace", "full_name": "Grace Hopper"},
		},
		"head":      map[string]any{"ref": "feature/code-prs", "sha": headSHA},
		"base":      map[string]any{"ref": "main", "sha": "basesha1234567890abcdef1234567890abcdef"},
		"additions": 12, "deletions": 3, "changed_files": 2, "comments": 1, "review_comments": 1,
		"created_at": "2026-12-25T09:00:00Z", "updated_at": "2026-12-25T10:20:00Z",
	}
	secondPR := map[string]any{
		"id": 102, "number": 13, "title": "Second request", "body": "",
		"state": "open", "draft": false, "merged": false,
		"user":                map[string]any{"login": "ada"},
		"labels":              []map[string]any{{"id": 1, "name": "bug", "color": "dc2626"}},
		"requested_reviewers": []map[string]any{{"login": "grace"}},
		"head":                map[string]any{"ref": "feature/second", "sha": "secondsha"},
		"base":                map[string]any{"ref": "main", "sha": "basesha"},
		"created_at":          "2026-12-24T09:00:00Z", "updated_at": "2026-12-24T10:00:00Z",
	}

	var providerDown atomic.Bool
	base := "/api/v1/repos/org/" + repoName
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if providerDown.Load() {
			http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "token test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		writeJSON := func(value any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		}
		switch r.URL.Path {
		case base + "/labels":
			writeJSON([]map[string]any{{"id": 1, "name": "bug", "color": "dc2626", "description": "Defect"}})
		case base + "/pulls":
			assert.Equal(t, "open", r.URL.Query().Get("state"))
			assert.Equal(t, "ada", r.URL.Query().Get("poster"))
			assert.Equal(t, "1", r.URL.Query().Get("labels"))
			w.Header().Set("X-HasMore", "false")
			if r.URL.Query().Get("page") == "2" {
				// The API scans provider pages independently of the local page
				// offset; returning both matching PRs keeps the mock stateless.
				writeJSON([]map[string]any{pr, secondPR})
				return
			}
			writeJSON([]map[string]any{pr, secondPR})
		case base + "/pulls/12":
			writeJSON(pr)
		case base + "/issues/12/timeline":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{
				{
					"id": 20, "type": "review", "review_id": 9,
					"user": map[string]any{"login": "grace"}, "created_at": "2026-12-25T10:15:00Z",
				},
				{
					"id": 21, "type": "label", "user": map[string]any{"login": "ada"},
					"label":      map[string]any{"name": "bug", "color": "dc2626"},
					"created_at": "2026-12-25T09:05:00Z",
				},
			})
		case base + "/issues/12/comments":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{{
				"id": 23, "body": "Please add a check for docs.",
				"user":       map[string]any{"login": "linus", "full_name": "Linus Torvalds"},
				"created_at": "2026-12-25T09:20:00Z",
			}})
		case base + "/pulls/12/reviews":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{{
				"id": 9, "state": "approved", "body": "Ship it after the docs check.",
				"commit_id": headSHA, "comments_count": 1,
				"user":         map[string]any{"login": "grace", "full_name": "Grace Hopper"},
				"submitted_at": "2026-12-25T10:15:00Z",
			}})
		case base + "/pulls/12/reviews/9/comments":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{{
				"id": 31, "pull_request_review_id": 9, "body": "Rename this variable.",
				"path": "src/app.ts", "commit_id": headSHA, "diff_hunk": "@@ -1 +1 @@",
				"position": 4, "user": map[string]any{"login": "grace", "full_name": "Grace Hopper"},
				"created_at": "2026-12-25T10:14:00Z",
			}})
		case base + "/pulls/12/commits":
			w.Header().Set("X-HasMore", "false")
			writeJSON([]map[string]any{{
				"sha": "c1", "html_url": "http://gitea/commit/c1",
				"author": map[string]any{"login": "ada"},
				"commit": map[string]any{
					"message": "Add checks",
					"author":  map[string]any{"name": "Ada", "email": "ada@example.com", "date": "2026-12-25T09:30:00Z"},
				},
				"stats": map[string]any{"additions": 12, "deletions": 3},
				"files": []map[string]any{{"filename": "src/app.ts"}},
			}})
		case base + "/commits/" + headSHA + "/status":
			w.Header().Set("X-HasMore", "false")
			writeJSON(map[string]any{
				"sha": headSHA, "state": "failure", "total_count": 2,
				"statuses": []map[string]any{
					{"id": 1, "context": "CI / test (pull_request)", "status": "failure", "description": "job failed", "target_url": "http://gitea/job/42"},
					{"id": 2, "context": "lint", "status": "success", "description": "lint passed"},
				},
			})
		case base + "/branch_protections":
			writeJSON([]map[string]any{{
				"rule_name": "main", "enable_status_check": true,
				"status_check_contexts": []string{"CI / test (pull_request)", "docs"},
			}})
		case base + "/pulls/12/files":
			w.Header().Set("X-HasMore", "true")
			writeJSON([]map[string]any{
				{"filename": "src/app.ts", "status": "modified", "additions": 11, "deletions": 2, "changes": 13},
				{"filename": "docs/notes.md", "status": "added", "additions": 1, "deletions": 1, "changes": 2},
			})
		case base + "/pulls/12.diff":
			_, _ = w.Write([]byte("diff --git a/src/app.ts b/src/app.ts\n--- a/src/app.ts\n+++ b/src/app.ts\n@@ -1,2 +1,2 @@\n-const b = 2\n+const b = 3\n+const c = 4\n" +
				"diff --git a/docs/notes.md b/docs/notes.md\n--- /dev/null\n+++ b/docs/notes.md\n@@ -0,0 +1 @@\n+notes\n"))
		case base + "/actions/jobs/42/logs":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "run tests\nfailure: expected 2, got 3\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)

	// Seed the local PR projection and build evidence. The provider list/detail
	// refreshes the projection, while the checks endpoint merges the persisted
	// build jobs with provider statuses and branch protection contexts.
	var prID, buildID, jobID, stepID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO pull_requests (
			repository_id, number, title, description, author, status, review_status,
			target_branch, head_sha, base_sha, source_branch, merged_at
		) VALUES ($1, 12, 'stale local title', '', 'ada', 'open', 'pending', 'main', $2, '', 'feature/code-prs', NULL)
		RETURNING id`, repoID, headSHA).Scan(&prID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO builds (
			project_id, repository_id, commit_sha, branch, provider, external_id, number,
			status, logs_url, metadata, pull_request_id, attempt, trigger_event, trigger_actor,
			started_at, completed_at, duration_ms
		) VALUES ($1, $2, $3, 'feature/code-prs', 'gitea-actions', 'run-1', '12',
			'failure', '', '{"workflow":"CI"}'::jsonb, $4, 1, 'pull_request', 'ada',
			'2026-12-25T10:00:00Z', '2026-12-25T10:01:05Z', 65000)
		RETURNING id`, projectID, repoID, headSHA, prID).Scan(&buildID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO build_jobs (
			build_id, external_id, name, status, conclusion, head_sha, logs_url,
			started_at, completed_at, duration_ms
		) VALUES ($1, '42', 'test', 'failure', 'failure', $2, '',
			'2026-12-25T10:00:00Z', '2026-12-25T10:01:05Z', 65000)
		RETURNING id`, buildID, headSHA).Scan(&jobID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO build_steps (job_id, number, name, status, conclusion, started_at, completed_at, duration_ms)
		VALUES ($1, 1, 'Run tests', 'failure', 'failure', '2026-12-25T10:00:10Z', '2026-12-25T10:01:05Z', 55000)
		RETURNING id`, jobID).Scan(&stepID))

	gin.SetMode(gin.TestMode)
	handler := workspace.NewHandler(pool, nil)
	handler.SetGitClient(gitengine.NewWithConfig(provider.URL, "test-token", "org"))
	router := gin.New()
	router.GET("/api/v1/projects/:id/pull-requests", handler.ListPullRequests)
	router.GET("/api/v1/projects/:id/pull-requests/:prId", handler.GetPullRequest)
	router.GET("/api/v1/projects/:id/pull-requests/:prId/commits", handler.GetPullRequestCommits)
	router.GET("/api/v1/projects/:id/pull-requests/:prId/checks", handler.GetPullRequestChecks)
	router.GET("/api/v1/projects/:id/pull-requests/:prId/checks/:jobId/logs", handler.GetPullRequestJobLogs)
	router.GET("/api/v1/projects/:id/pull-requests/:prId/files", handler.GetPullRequestFiles)
	projectPrefix := fmt.Sprintf("/api/v1/projects/%s", projectID)
	prPrefix := projectPrefix + "/pull-requests/" + prID.String()

	// Filtered, paginated provider-first list.
	list := codeBrowserGET(t, router, projectPrefix+"/pull-requests?repository_id="+repoID.String()+"&state=open&author=ada&reviewer=grace&label=bug&page=1&limit=1")
	require.Equal(t, http.StatusOK, list.Code, list.Body.String())
	var listPayload codePRListResponse
	require.NoError(t, json.Unmarshal(list.Body.Bytes(), &listPayload))
	assert.Equal(t, "provider", listPayload.Source)
	assert.Equal(t, 1, listPayload.Page)
	assert.Equal(t, 1, listPayload.Limit)
	assert.True(t, listPayload.HasMore)
	require.Len(t, listPayload.PullRequests, 1)
	assert.Equal(t, 12, listPayload.PullRequests[0].Number)
	assert.Equal(t, "Add required checks", listPayload.PullRequests[0].Title)
	assert.Equal(t, headSHA, listPayload.PullRequests[0].HeadSHA)
	assert.Equal(t, []string{"grace"}, listPayload.PullRequests[0].RequestedReviewers)
	require.Len(t, listPayload.PullRequests[0].Labels, 1)
	assert.Equal(t, "bug", listPayload.PullRequests[0].Labels[0].Name)
	assert.Equal(t, "open", listPayload.Filters.State)
	require.Len(t, listPayload.AvailableLabels, 1)

	secondPage := codeBrowserGET(t, router, projectPrefix+"/pull-requests?repository_id="+repoID.String()+"&state=open&author=ada&reviewer=grace&label=bug&page=2&limit=1")
	require.Equal(t, http.StatusOK, secondPage.Code, secondPage.Body.String())
	var secondPayload codePRListResponse
	require.NoError(t, json.Unmarshal(secondPage.Body.Bytes(), &secondPayload))
	require.Len(t, secondPayload.PullRequests, 1)
	assert.Equal(t, 13, secondPayload.PullRequests[0].Number)
	assert.False(t, secondPayload.HasMore)

	// Invalid filters are rejected server-side.
	badState := codeBrowserGET(t, router, projectPrefix+"/pull-requests?repository_id="+repoID.String()+"&state=bogus")
	assert.Equal(t, http.StatusBadRequest, badState.Code)

	// Detail merges provider timeline, comments, reviews and inline comments.
	detail := codeBrowserGET(t, router, prPrefix)
	require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
	var detailPayload codePRDetailResponse
	require.NoError(t, json.Unmarshal(detail.Body.Bytes(), &detailPayload))
	assert.Equal(t, "provider", detailPayload.Source)
	assert.Equal(t, "Add required checks", detailPayload.PullRequest.Title)
	assert.Equal(t, "feature/code-prs", detailPayload.PullRequest.SourceBranch)
	require.Len(t, detailPayload.Timeline, 5)
	types := make([]string, 0, len(detailPayload.Timeline))
	for _, event := range detailPayload.Timeline {
		types = append(types, event.Type)
		assert.NotEmpty(t, event.Actor)
		assert.NotEmpty(t, event.ActorName)
	}
	assert.Equal(t, []string{"opened", "labeled", "commented", "review_comment", "reviewed"}, types)
	assert.Equal(t, "Linus Torvalds", detailPayload.Timeline[2].ActorName)
	assert.Equal(t, "src/app.ts", detailPayload.Timeline[3].Path)
	assert.Equal(t, "APPROVED", detailPayload.Timeline[4].ReviewState)
	assert.Equal(t, "Ship it after the docs check.", detailPayload.Timeline[4].Body)

	commits := codeBrowserGET(t, router, prPrefix+"/commits?page=1&limit=30")
	require.Equal(t, http.StatusOK, commits.Code, commits.Body.String())
	var commitPayload codePRCommitsResponse
	require.NoError(t, json.Unmarshal(commits.Body.Bytes(), &commitPayload))
	require.Len(t, commitPayload.Commits, 1)
	assert.Equal(t, "c1", commitPayload.Commits[0].SHA)
	assert.Equal(t, 1, commitPayload.Commits[0].FilesCount)

	// Checks merge local build steps with provider statuses and required rules.
	checks := codeBrowserGET(t, router, prPrefix+"/checks")
	require.Equal(t, http.StatusOK, checks.Code, checks.Body.String())
	var checksPayload codePRChecksResponse
	require.NoError(t, json.Unmarshal(checks.Body.Bytes(), &checksPayload))
	assert.Equal(t, "provider", checksPayload.Source)
	assert.Equal(t, headSHA, checksPayload.HeadSHA)
	assert.True(t, checksPayload.RequiredKnown)
	assert.Equal(t, []string{"CI / test (pull_request)", "docs"}, checksPayload.RequiredContexts)
	var failedCheck, docsMissing, lintCheck *workspace.PullRequestCheck
	for i := range checksPayload.Checks {
		switch checksPayload.Checks[i].Context {
		case "CI / test (pull_request)":
			failedCheck = &checksPayload.Checks[i]
		case "docs":
			docsMissing = &checksPayload.Checks[i]
		case "lint":
			lintCheck = &checksPayload.Checks[i]
		}
	}
	require.NotNil(t, failedCheck)
	assert.True(t, failedCheck.Required)
	assert.Equal(t, "failure", failedCheck.Status)
	assert.Contains(t, failedCheck.FailureReason, `Step "Run tests" failed`)
	assert.Equal(t, int64(65000), failedCheck.DurationMS)
	assert.Equal(t, "42", failedCheck.ExternalID)
	assert.Equal(t, headSHA, failedCheck.CommitSHA)
	assert.Equal(t, 1, len(failedCheck.Steps))
	assert.Contains(t, failedCheck.LogsURL, "/checks/42/logs")
	require.NotNil(t, docsMissing)
	assert.True(t, docsMissing.Required)
	assert.Equal(t, "missing", docsMissing.Status)
	require.NotNil(t, lintCheck)
	assert.False(t, lintCheck.Required)
	assert.Equal(t, "success", lintCheck.Status)

	// Job logs stream through the authenticated SPM route without exposing tokens.
	logs := codeBrowserGET(t, router, prPrefix+"/checks/42/logs")
	require.Equal(t, http.StatusOK, logs.Code, logs.Body.String())
	assert.Contains(t, logs.Body.String(), "failure: expected 2, got 3")
	assert.Equal(t, "nosniff", logs.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "no-store", logs.Header().Get("Cache-Control"))
	assert.Contains(t, logs.Header().Get("Content-Type"), "text/plain")
	missingLog := codeBrowserGET(t, router, prPrefix+"/checks/999/logs")
	assert.Equal(t, http.StatusNotFound, missingLog.Code)
	assert.Contains(t, missingLog.Body.String(), "CHECK_JOB_NOT_FOUND")

	// Files changed backfill patches from the bounded provider diff and page.
	files := codeBrowserGET(t, router, prPrefix+"/files?page=1&limit=2")
	require.Equal(t, http.StatusOK, files.Code, files.Body.String())
	var filesPayload codePRFilesResponse
	require.NoError(t, json.Unmarshal(files.Body.Bytes(), &filesPayload))
	assert.Equal(t, 12, filesPayload.Number)
	assert.Equal(t, 1, filesPayload.Page)
	assert.Equal(t, 2, filesPayload.Limit)
	assert.True(t, filesPayload.HasMore)
	require.Len(t, filesPayload.Files, 2)
	assert.Contains(t, filesPayload.Files[0].Patch, "+const b = 3")
	assert.Contains(t, filesPayload.Files[1].Patch, "+notes")

	// Provider outage degrades to the synchronized projection cache with a warning.
	providerDown.Store(true)
	cached := codeBrowserGET(t, router, projectPrefix+"/pull-requests?repository_id="+repoID.String()+"&state=open&author=ada&reviewer=grace&label=bug&page=1&limit=5")
	require.Equal(t, http.StatusOK, cached.Code, cached.Body.String())
	var cachedPayload codePRListResponse
	require.NoError(t, json.Unmarshal(cached.Body.Bytes(), &cachedPayload))
	assert.Equal(t, "cache", cachedPayload.Source)
	assert.NotEmpty(t, cachedPayload.Warnings)
	require.Len(t, cachedPayload.PullRequests, 2)
}
