package gitengine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListPullRequestsPagePushesFiltersAndNormalizesProjection(t *testing.T) {
	var seen url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "token test-token", r.Header.Get("Authorization"))
		require.Equal(t, "/api/v1/repos/org/atlas/pulls", r.URL.Path)
		seen = r.URL.Query()
		w.Header().Set("X-HasMore", "true")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"id": 101, "number": 12, "title": "Add checks", "body": "Required checks",
				"state": "open", "draft": false, "merged": false, "mergeable": true,
				"merge_commit_sha": "", "html_url": "http://gitea/org/atlas/pulls/12",
				"user":                map[string]any{"login": "ada", "full_name": "Ada Lovelace"},
				"labels":              []map[string]any{{"id": 7, "name": "bug", "color": "dc2626", "description": "Defect"}},
				"requested_reviewers": []map[string]any{{"login": "grace"}},
				"requested_reviewers_teams": []map[string]any{
					{"name": "platform"},
				},
				"head":            map[string]any{"ref": "feature/code-prs", "sha": "headsha"},
				"base":            map[string]any{"ref": "main", "sha": "basesha"},
				"additions":       42,
				"deletions":       7,
				"changed_files":   3,
				"comments":        2,
				"review_comments": 4,
				"created_at":      "2026-12-25T10:00:00Z",
				"updated_at":      "2026-12-25T11:00:00Z",
			},
		})
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "test-token", "org")
	items, hasMore, err := c.ListPullRequestsPage(context.Background(), "atlas", ListPullRequestsOptions{
		State: "closed", Author: "ada", LabelIDs: []int64{7, 8}, Page: 2, Limit: 20,
	})
	require.NoError(t, err)
	assert.True(t, hasMore)
	assert.Equal(t, "closed", seen.Get("state"))
	assert.Equal(t, "recentupdate", seen.Get("sort"))
	assert.Equal(t, "ada", seen.Get("poster"))
	assert.Equal(t, "7,8", seen.Get("labels"))
	assert.Equal(t, "2", seen.Get("page"))
	assert.Equal(t, "20", seen.Get("limit"))
	require.Len(t, items, 1)
	item := items[0]
	assert.Equal(t, int64(101), item.ProviderID)
	assert.Equal(t, 12, item.Number)
	assert.Equal(t, "open", item.State)
	assert.Equal(t, "ada", item.Author)
	assert.Equal(t, "Ada Lovelace", item.AuthorName)
	assert.Equal(t, []string{"grace"}, item.RequestedReviewers)
	assert.Equal(t, []string{"platform"}, item.RequestedReviewerTeams)
	assert.Equal(t, "feature/code-prs", item.HeadRef)
	assert.Equal(t, "headsha", item.HeadSHA)
	assert.Equal(t, "main", item.BaseRef)
	assert.Equal(t, "basesha", item.BaseSHA)
	assert.Equal(t, 42, item.Additions)
	assert.Equal(t, 7, item.Deletions)
	assert.Equal(t, 3, item.ChangedFiles)
	assert.Equal(t, 4, item.ReviewComments)
	require.Len(t, item.Labels, 1)
	assert.Equal(t, "bug", item.Labels[0].Name)
}

func TestGetPullRequestAndSubResourcesNormalizeProviderData(t *testing.T) {
	base := "/api/v1/repos/org/atlas"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "token test-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		write := func(value any) { _ = json.NewEncoder(w).Encode(value) }
		switch r.URL.Path {
		case base + "/labels":
			assert.Equal(t, "1", r.URL.Query().Get("page"))
			write([]map[string]any{
				{"id": 2, "name": "needs QA", "color": "0ea5e9"},
				{"id": 1, "name": "bug", "color": "dc2626"},
				{"id": 1, "name": "bug duplicate", "color": "dc2626"},
			})
		case base + "/pulls/12":
			write(map[string]any{
				"id": 101, "number": 12, "title": "Add checks", "state": "closed", "merged": true,
				"merge_commit_sha": "mergesha", "user": map[string]any{"login": "ada"},
				"merged_by": map[string]any{"login": "grace"},
				"closed_at": "2026-12-25T12:00:00Z", "merged_at": "2026-12-25T12:00:00Z",
				"head": map[string]any{"ref": "feature", "sha": "headsha"},
				"base": map[string]any{"ref": "main", "sha": "basesha"},
			})
		case base + "/pulls/12/commits":
			assert.Equal(t, "true", r.URL.Query().Get("files"))
			w.Header().Set("X-HasMore", "false")
			write([]map[string]any{
				{
					"sha": "c1", "html_url": "http://gitea/commit/c1", "author": map[string]any{"login": "ada"},
					"commit": map[string]any{
						"message": "One commit",
						"author":  map[string]any{"name": "Ada", "email": "ada@example.com", "date": "2026-12-25T10:00:00Z"},
					},
					"stats": map[string]any{"additions": 4, "deletions": 2},
					"files": []map[string]any{{"filename": "a.go"}, {"filename": "b.go"}},
				},
			})
		case base + "/issues/12/comments":
			w.Header().Set("X-HasMore", "false")
			write([]map[string]any{{
				"id": 3, "body": "Looks good", "html_url": "http://gitea/comment/3",
				"user":       map[string]any{"login": "grace", "full_name": "Grace Hopper"},
				"created_at": "2026-12-25T10:10:00Z", "updated_at": "2026-12-25T10:11:00Z",
			}})
		case base + "/pulls/12/reviews":
			w.Header().Set("X-HasMore", "false")
			write([]map[string]any{{
				"id": 9, "state": "approved", "body": "Ship it", "commit_id": "headsha",
				"user":           map[string]any{"login": "grace", "full_name": "Grace Hopper"},
				"comments_count": 1, "submitted_at": "2026-12-25T10:15:00Z",
			}})
		case base + "/pulls/12/reviews/9/comments":
			w.Header().Set("X-HasMore", "false")
			write([]map[string]any{{
				"id": 11, "pull_request_review_id": 9, "body": "nit", "path": "src/app.ts",
				"commit_id": "headsha", "diff_hunk": "@@ -1 +1 @@", "position": 4,
				"user":       map[string]any{"login": "grace"},
				"created_at": "2026-12-25T10:14:00Z",
			}})
		case base + "/issues/12/timeline":
			w.Header().Set("X-HasMore", "false")
			write([]map[string]any{{
				"id": 20, "type": "label", "user": map[string]any{"login": "ada"},
				"label":      map[string]any{"name": "bug", "color": "dc2626"},
				"created_at": "2026-12-25T10:05:00Z",
			}})
		case base + "/commits/headsha/status":
			w.Header().Set("X-HasMore", "false")
			write(map[string]any{
				"sha": "headsha", "state": "failure", "total_count": 2,
				"statuses": []map[string]any{
					{"id": 1, "context": "ci/lint", "status": "success", "description": "ok", "creator": map[string]any{"login": "gitea"}},
					{"id": 2, "context": "ci/test", "status": "failure", "description": "2 tests failed", "target_url": "http://gitea/job/2", "created_at": "2026-12-25T10:20:00Z"},
				},
			})
		case base + "/branch_protections":
			write([]map[string]any{{"branch_name": "main", "enable_status_check": true, "status_check_contexts": []string{"ci/lint", "ci/test"}}})
		case base + "/pulls/12/files":
			assert.Equal(t, "1", r.URL.Query().Get("page"))
			assert.True(t, r.URL.Query().Get("limit") == "50" || r.URL.Query().Get("limit") == "100")
			w.Header().Set("X-HasMore", "true")
			write([]map[string]any{
				{"filename": "src/app.ts", "status": "modified", "additions": 1, "deletions": 1, "changes": 2},
				{"filename": "assets/logo.png", "status": "added", "additions": 0, "deletions": 0, "changes": 0},
				{"filename": "src/new_name.ts", "previous_filename": "src/old_name.ts", "status": "renamed", "additions": 0, "deletions": 0, "changes": 0},
			})
		case base + "/pulls/12.diff":
			_, _ = w.Write([]byte("diff --git a/src/app.ts b/src/app.ts\n--- a/src/app.ts\n+++ b/src/app.ts\n@@ -1,2 +1,2 @@\n const x = 1\n-const y = 2\n+const y = 3\n" +
				"diff --git a/assets/logo.png b/assets/logo.png\nBinary files /dev/null and b/assets/logo.png differ\n" +
				"diff --git a/src/old_name.ts b/src/new_name.ts\nsimilarity index 100%\nrename from src/old_name.ts\nrename to src/new_name.ts\n"))
		case base + "/actions/jobs/42/logs":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("job started\njob failed\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "test-token", "org")
	ctx := context.Background()

	labels, err := c.ListRepositoryLabels(ctx, "atlas")
	require.NoError(t, err)
	require.Len(t, labels, 2)
	assert.Equal(t, "bug", labels[0].Name)
	assert.Equal(t, "needs QA", labels[1].Name)

	pr, err := c.GetPullRequest(ctx, "atlas", 12)
	require.NoError(t, err)
	assert.True(t, pr.Merged)
	assert.Equal(t, "grace", pr.MergedBy)
	assert.Equal(t, "mergesha", pr.MergeCommitSHA)
	require.NotNil(t, pr.ClosedAt)
	require.NotNil(t, pr.MergedAt)

	commits, hasMore, err := c.ListPullRequestCommits(ctx, "atlas", 12, 1, 10)
	require.NoError(t, err)
	assert.False(t, hasMore)
	require.Len(t, commits, 1)
	assert.Equal(t, "ada", commits[0].AuthorLogin)
	assert.Equal(t, 2, commits[0].FilesCount)
	assert.Equal(t, 4, commits[0].Additions)

	comments, err := c.ListIssueComments(ctx, "atlas", 12)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "Grace Hopper", comments[0].AuthorName)

	reviews, err := c.ListPullRequestReviews(ctx, "atlas", 12)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	assert.Equal(t, "APPROVED", reviews[0].State)
	assert.Equal(t, 1, reviews[0].CommentsCount)

	reviewComments, err := c.ListPullRequestReviewComments(ctx, "atlas", 12, 9)
	require.NoError(t, err)
	require.Len(t, reviewComments, 1)
	assert.Equal(t, 4, reviewComments[0].Line)
	assert.Equal(t, "src/app.ts", reviewComments[0].Path)

	timeline, err := c.ListIssueTimeline(ctx, "atlas", 12)
	require.NoError(t, err)
	require.Len(t, timeline, 1)
	assert.Equal(t, "bug", timeline[0].Label)
	assert.Equal(t, "dc2626", timeline[0].LabelColor)

	status, err := c.GetCombinedCommitStatus(ctx, "atlas", "headsha")
	require.NoError(t, err)
	assert.Equal(t, "failure", status.State)
	assert.Equal(t, 2, status.TotalCount)
	require.Len(t, status.Statuses, 2)

	rules, err := c.ListBranchProtections(ctx, "atlas")
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, "main", rules[0].RuleName)
	assert.Equal(t, []string{"ci/lint", "ci/test"}, rules[0].StatusCheckContexts)

	files, filesHasMore, patchLimited, err := c.ListPullRequestFilesPage(ctx, "atlas", 12, 1, 50)
	require.NoError(t, err)
	assert.True(t, filesHasMore)
	assert.False(t, patchLimited)
	require.Len(t, files, 3)
	assert.Contains(t, files[0].Patch, "-const y = 2\n+const y = 3")
	assert.True(t, files[1].Binary)
	assert.Contains(t, files[0].Patch, "@@ -1,2 +1,2 @@")
	assert.Empty(t, files[2].Patch)
	assert.False(t, files[2].Binary)
	all, err := c.GetPullRequestFiles(ctx, "atlas", 12)
	require.NoError(t, err)
	assert.Len(t, all, 3)

	logs, truncated, err := c.GetWorkflowJobLogs(ctx, "atlas", 42)
	require.NoError(t, err)
	assert.False(t, truncated)
	assert.Contains(t, string(logs), "job failed")
}

func TestGitEngineBoundsDiffAndJobLogs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".diff"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strings.Repeat("x", MaxPullRequestDiffBytes+10)))
		case strings.HasSuffix(r.URL.Path, "/logs"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strings.Repeat("y", MaxWorkflowJobLogBytes+10)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "test-token", "org")
	diff, diffTruncated, err := c.GetPullRequestDiff(context.Background(), "atlas", 1)
	require.NoError(t, err)
	assert.True(t, diffTruncated)
	assert.Len(t, diff, MaxPullRequestDiffBytes)

	logs, logTruncated, err := c.GetWorkflowJobLogs(context.Background(), "atlas", 7)
	require.NoError(t, err)
	assert.True(t, logTruncated)
	assert.Len(t, logs, MaxWorkflowJobLogBytes)
}

func TestCombinedCommitStatusKeepsLatestPerContextAcrossPages(t *testing.T) {
	pageCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageCalls++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			w.Header().Set("X-HasMore", "true")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha": "abc", "state": "pending", "total_count": 2,
				"statuses": []map[string]any{
					{"id": 1, "context": "ci/test", "status": "pending", "created_at": "2026-12-25T10:00:00Z"},
				},
			})
			return
		}
		w.Header().Set("X-HasMore", "false")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sha": "abc", "state": "success", "total_count": 2,
			"statuses": []map[string]any{
				{"id": 2, "context": "ci/lint", "status": "success", "created_at": "2026-12-25T10:01:00Z"},
			},
		})
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "test-token", "org")
	combined, err := c.GetCombinedCommitStatus(context.Background(), "atlas", "abc")
	require.NoError(t, err)
	assert.Equal(t, 2, pageCalls)
	assert.Len(t, combined.Statuses, 2)
	assert.Equal(t, "success", combined.State)

	// A newer status for the same context wins when it appears on a later page.
	pageCalls = 0
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			w.Header().Set("X-HasMore", "true")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha": "abc", "statuses": []map[string]any{
					{"id": 1, "context": "ci/test", "status": "pending", "created_at": "2026-12-25T10:00:00Z"},
				},
			})
			return
		}
		w.Header().Set("X-HasMore", "false")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sha": "abc", "statuses": []map[string]any{
				{"id": 2, "context": "ci/test", "status": "failure", "created_at": "2026-12-25T10:02:00Z"},
			},
		})
	}))
	defer srv2.Close()
	combined, err = NewWithConfig(srv2.URL, "test-token", "org").GetCombinedCommitStatus(context.Background(), "atlas", "abc")
	require.NoError(t, err)
	require.Len(t, combined.Statuses, 1)
	assert.Equal(t, "failure", combined.Statuses[0].Status)
}

func TestParsePullRequestDiffMapsRenamesDeletionsQuotedPathsAndBinarySections(t *testing.T) {
	diff := `diff --git a/src/app.go b/src/app.go
--- a/src/app.go
+++ b/src/app.go
@@ -1,2 +1,2 @@
 keep
-old
+new
diff --git "a/dir/with space.txt" "b/dir/with space.txt"
--- "a/dir/with space.txt"
+++ "b/dir/with space.txt"
@@ -1 +1 @@
-a
+b
diff --git a/gone.txt b/gone.txt
--- a/gone.txt
+++ /dev/null
@@ -1 +0,0 @@
-bye
diff --git a/src/old.go b/src/new.go
similarity index 100%
rename from src/old.go
rename to src/new.go
diff --git a/assets/logo.png b/assets/logo.png
Binary files /dev/null and b/assets/logo.png differ
`
	patches := parsePullRequestDiff([]byte(diff))
	require.Contains(t, patches, "src/app.go")
	assert.Contains(t, patches["src/app.go"].Patch, "-old\n+new")
	assert.False(t, patches["src/app.go"].Binary)

	require.Contains(t, patches, "dir/with space.txt")
	assert.Contains(t, patches["dir/with space.txt"].Patch, "-a\n+b")

	require.Contains(t, patches, "gone.txt")
	assert.Contains(t, patches["gone.txt"].Patch, "-bye")

	require.Contains(t, patches, "src/new.go")
	assert.Equal(t, patches["src/new.go"], patches["src/old.go"])
	assert.Empty(t, patches["src/new.go"].Patch)

	require.Contains(t, patches, "assets/logo.png")
	assert.True(t, patches["assets/logo.png"].Binary)
}

func TestParsePullRequestDiffHandlesCRLFAndNoNewlineMarkers(t *testing.T) {
	diff := "--- a/a.txt\r\n+++ b/a.txt\r\n@@ -1 +1 @@\r\n-old\r\n\\ No newline at end of file\r\n+new\r\n"
	patches := parsePullRequestDiff([]byte(diff))
	require.Contains(t, patches, "a.txt")
	assert.Equal(t, "@@ -1 +1 @@\n-old\n\\ No newline at end of file\n+new", patches["a.txt"].Patch)
}
