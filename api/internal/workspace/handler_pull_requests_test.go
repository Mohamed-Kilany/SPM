package workspace

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/gitengine"
)

func TestPullRequestStatusMappingAndDerivedReviewStatus(t *testing.T) {
	assert.Equal(t, "merged", pullRequestStatusFromInfo(gitengine.PullRequestInfo{State: "closed", Merged: true}))
	assert.Equal(t, "closed", pullRequestStatusFromInfo(gitengine.PullRequestInfo{State: "closed"}))
	assert.Equal(t, "draft", pullRequestStatusFromInfo(gitengine.PullRequestInfo{State: "open", Draft: true}))
	assert.Equal(t, "open", pullRequestStatusFromInfo(gitengine.PullRequestInfo{State: "open"}))

	now := time.Now().UTC()
	assert.Equal(t, "changes_requested", derivePullRequestReviewStatus([]gitengine.PullRequestReview{
		{Reviewer: "grace", State: "APPROVED", SubmittedAt: now.Add(-2 * time.Hour)},
		{Reviewer: "grace", State: "REQUEST_CHANGES", SubmittedAt: now.Add(-time.Hour)},
		{Reviewer: "ada", State: "APPROVED", SubmittedAt: now.Add(-3 * time.Hour)},
	}, "pending"))
	assert.Equal(t, "approved", derivePullRequestReviewStatus([]gitengine.PullRequestReview{
		{Reviewer: "grace", State: "APPROVED", SubmittedAt: now},
	}, "pending"))
	assert.Equal(t, "pending", derivePullRequestReviewStatus([]gitengine.PullRequestReview{
		{Reviewer: "grace", State: "APPROVED", SubmittedAt: now, Dismissed: true},
	}, "pending"))
	assert.Equal(t, "approved", derivePullRequestReviewStatus(nil, "approved"))
}

func TestRequiredContextsForBranchMatchesGlobsAndProtectionRules(t *testing.T) {
	rules := []gitengine.BranchProtection{
		{RuleName: "main", EnableStatusCheck: false, StatusCheckContexts: []string{"ignored"}},
		{RuleName: "main", EnableStatusCheck: true, StatusCheckContexts: []string{"CI / test (pull_request)", "docs", "docs"}},
		{RuleName: "release/*", EnableStatusCheck: true, StatusCheckContexts: []string{"release-check"}},
	}
	assert.Equal(t, []string{"CI / test (pull_request)", "docs"}, requiredContextsForBranch(rules, "main"))
	assert.Equal(t, []string{"release-check"}, requiredContextsForBranch(rules, "release/1.2"))
	assert.Empty(t, requiredContextsForBranch(rules, "feature/other"))
	assert.True(t, matchRequiredContext("CI / *", "CI / test (pull_request)"))
	assert.False(t, matchRequiredContext("", "docs"))
	assert.True(t, wildcardMatch("a?c*", "abcdef"))
}

func TestBuildPullRequestChecksClassifiesRequiredOptionalAndFailures(t *testing.T) {
	repoID, projectID := uuid.New(), uuid.New()
	buildID, jobID := uuid.New(), uuid.New()
	started := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	completed := started.Add(65 * time.Second)
	build := Build{
		ID: buildID, ProjectID: projectID, RepositoryID: &repoID, CommitSHA: "headsha",
		Branch: "feature/code-prs", Status: "failure", Number: "12", Attempt: 2,
		TriggerEvent: "pull_request", Metadata: map[string]interface{}{"workflow": "CI"},
		StartedAt: &started, CompletedAt: &completed,
		Jobs: []BuildJob{
			{
				ID: jobID, BuildID: buildID, ExternalID: "42", Name: "test", Status: "completed",
				Conclusion: "failure", HeadSHA: "headsha", StartedAt: &started, CompletedAt: &completed,
				DurationMS: 65000,
				Steps: []BuildStep{
					{Number: 1, Name: "Checkout", Status: "completed", Conclusion: "success", StartedAt: &started, CompletedAt: &started},
					{Number: 2, Name: "Run tests", Status: "completed", Conclusion: "failure", StartedAt: &started, CompletedAt: &completed},
				},
			},
		},
	}
	statuses := []gitengine.CommitStatus{
		{ID: 1, Context: "CI / test (pull_request)", Status: "failure", Description: "provider failure", TargetURL: "http://gitea/job/42"},
		{ID: 2, Context: "lint", Status: "success", Description: "lint ok"},
		{ID: 3, Context: "docs", Status: "pending", Description: "building docs"},
	}
	checks := buildPullRequestChecks(
		PullRequest{HeadSHA: "headsha"},
		[]Build{build},
		[]string{"CI / test (pull_request)", "docs", "security"},
		true,
		statuses,
		nil,
	)
	var testCheck, lintCheck, docsCheck, missingCheck *PullRequestCheck
	for i := range checks {
		switch checks[i].Context {
		case "CI / test (pull_request)":
			testCheck = &checks[i]
		case "lint":
			lintCheck = &checks[i]
		case "docs":
			docsCheck = &checks[i]
		case "security":
			missingCheck = &checks[i]
		}
	}
	require.NotNil(t, testCheck)
	assert.True(t, testCheck.Required)
	assert.Equal(t, "failure", testCheck.Status)
	assert.Equal(t, int64(65000), testCheck.DurationMS)
	assert.Contains(t, testCheck.FailureReason, `Step "Run tests" failed`)
	assert.Equal(t, "42", testCheck.ExternalID)
	assert.Equal(t, buildID.String(), testCheck.BuildID)
	assert.Len(t, testCheck.Steps, 2)
	assert.Equal(t, "failure", testCheck.Steps[1].Status)
	assert.Equal(t, "CI #12", testCheck.Description)
	// Provider target URL is retained as metadata, while SPM later rewrites
	// logs_url to the authenticated proxy route.
	assert.Equal(t, "http://gitea/job/42", testCheck.ProviderURL)

	require.NotNil(t, lintCheck)
	assert.False(t, lintCheck.Required)
	assert.Equal(t, "success", lintCheck.Status)
	assert.True(t, lintCheck.RequiredKnown)

	require.NotNil(t, docsCheck)
	assert.True(t, docsCheck.Required)
	assert.Equal(t, "pending", docsCheck.Status)

	require.NotNil(t, missingCheck)
	assert.True(t, missingCheck.Required)
	assert.Equal(t, "missing", missingCheck.Status)
	assert.NotEmpty(t, missingCheck.FailureReason)

	assert.Equal(t, "timed_out", normalizeCheckStatus("completed", "timed_out"))
	assert.Equal(t, "cancelled", normalizeCheckStatus("cancelled", ""))
	assert.Equal(t, "success", normalizeCheckStatus("completed", "succeeded"))
	assert.Equal(t, "queued", normalizeCheckStatus("unknown", ""))
}

func TestBuildPullRequestChecksWithoutProviderRulesMarksRequirementUnknown(t *testing.T) {
	build := Build{
		ID: uuid.New(), Status: "success", Branch: "main", Attempt: 1,
		Jobs: []BuildJob{{ID: uuid.New(), Name: "build", Status: "completed", Conclusion: "success"}},
	}
	checks := buildPullRequestChecks(PullRequest{HeadSHA: "abc"}, []Build{build}, nil, false, nil, nil)
	require.Len(t, checks, 1)
	assert.False(t, checks[0].RequiredKnown)
	assert.False(t, checks[0].Required)
	assert.Equal(t, "success", checks[0].Status)
	assert.Equal(t, "abc", checks[0].CommitSHA)
}

func TestMergePullRequestTimelineCompleteAttributableAndSorted(t *testing.T) {
	pr := PullRequest{
		Author: "ada", Description: "Opened body", HeadSHA: "headsha",
		CreatedAt: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC),
	}
	reviews := []gitengine.PullRequestReview{
		{
			ID: 9, State: "approved", Body: "Ship it", Reviewer: "grace", ReviewerName: "Grace Hopper",
			CommitID: "reviewsha", CommentsCount: 1,
			SubmittedAt: time.Date(2026, 12, 25, 10, 15, 0, 0, time.UTC),
		},
	}
	timeline := []gitengine.PullRequestTimelineItem{
		{
			ID: 20, Type: "review", Author: "grace", AuthorName: "Grace Hopper",
			ReviewID: 9, Label: "review", Body: "", HTMLURL: "http://gitea/review/9",
			CreatedAt: time.Date(2026, 12, 25, 10, 15, 0, 0, time.UTC),
		},
		{
			ID: 21, Type: "label", Author: "ada", Label: "bug", LabelColor: "dc2626",
			CreatedAt: time.Date(2026, 12, 25, 9, 5, 0, 0, time.UTC),
		},
		{
			ID: 22, Type: "comment", Author: "linus", AuthorName: "Linus", Body: "Duplicate comment body",
			CreatedAt: time.Date(2026, 12, 25, 9, 10, 0, 0, time.UTC),
		},
	}
	comments := []gitengine.PullRequestComment{
		{ID: 22, Body: "Duplicate comment body", Author: "linus", AuthorName: "Linus", CreatedAt: time.Date(2026, 12, 25, 9, 10, 0, 0, time.UTC)},
		{ID: 23, Body: "Additional comment", Author: "ada", AuthorName: "Ada Lovelace", CreatedAt: time.Date(2026, 12, 25, 9, 20, 0, 0, time.UTC)},
	}
	reviewComments := []gitengine.PullRequestReviewComment{
		{
			ID: 31, ReviewID: 9, Body: "Please rename", Author: "grace", AuthorName: "Grace Hopper",
			Path: "src/app.ts", Line: 12, DiffHunk: "@@ -1 +1 @@", CommitID: "reviewsha",
			CreatedAt: time.Date(2026, 12, 25, 10, 14, 0, 0, time.UTC),
		},
	}
	events := mergePullRequestTimeline(pr, timeline, comments, reviews, reviewComments)
	require.Len(t, events, 6) // opened + 3 timeline (review enriched) + 1 new comment + 1 inline review comment
	ids := make([]string, 0, len(events))
	for _, event := range events {
		ids = append(ids, event.ID)
		assert.NotEmpty(t, event.Actor)
		assert.NotEmpty(t, event.ActorName)
		assert.False(t, event.CreatedAt.IsZero())
	}
	assert.Equal(t, []string{"opened:0", "timeline:21", "timeline:22", "comment:23", "rc:31", "timeline:20"}, ids)
	var reviewEvent *PullRequestTimelineEvent
	for i := range events {
		if events[i].ID == "timeline:20" {
			reviewEvent = &events[i]
		}
	}
	require.NotNil(t, reviewEvent)
	assert.Equal(t, "reviewed", reviewEvent.Type)
	assert.Equal(t, "APPROVED", reviewEvent.ReviewState)
	assert.Equal(t, 1, reviewEvent.ReviewCommentCount)
	assert.Equal(t, "Grace Hopper", reviewEvent.ActorName)
	assert.Equal(t, "Ship it", reviewEvent.Body)
	assert.Equal(t, "reviewsha", reviewEvent.CommitSHA)
}

func TestFilterAndPaginatePullRequestsBoundedForLargeLists(t *testing.T) {
	rows := make([]PullRequest, 5000)
	for i := range rows {
		author := "ada"
		status := "open"
		if i%3 == 0 {
			author = "grace"
		}
		if i%5 == 0 {
			status = "merged"
		}
		rows[i] = PullRequest{
			Number: 5000 - i, Title: fmt.Sprintf("PR %d", i), Author: author, Status: status,
			RequestedReviewers: []string{"linus"},
			Labels:             []PullRequestLabel{{ID: 1, Name: "bug"}},
		}
	}
	started := time.Now()
	filtered := filterPullRequestRows(rows, "open", "ada", "linus", "bug")
	first, hasMore := paginatePullRequests(filtered, 1, 20)
	second, hasMoreSecond := paginatePullRequests(filtered, 2, 20)
	elapsed := time.Since(started)
	require.Len(t, first, 20)
	require.Len(t, second, 20)
	assert.True(t, hasMore)
	assert.True(t, hasMoreSecond)
	assert.NotEqual(t, first[0].Number, second[0].Number)
	assert.Less(t, elapsed, 250*time.Millisecond, "filtering/paginating 5,000 PR rows must stay bounded")

	// A bounded page beyond the end returns an empty page rather than panicking.
	beyond, beyondMore := paginatePullRequests(filtered, 1000, 20)
	assert.NotNil(t, beyond)
	assert.Empty(t, beyond)
	assert.False(t, beyondMore)

	// Building checks for many jobs/statuses remains bounded.
	builds := make([]Build, 0, 400)
	for i := 0; i < 400; i++ {
		builds = append(builds, Build{
			ID: uuid.New(), Status: "success", Branch: "main",
			Jobs: []BuildJob{
				{ID: uuid.New(), Name: fmt.Sprintf("job-%d-a", i), Status: "completed", Conclusion: "success"},
				{ID: uuid.New(), Name: fmt.Sprintf("job-%d-b", i), Status: "completed", Conclusion: "success"},
			},
		})
	}
	statuses := make([]gitengine.CommitStatus, 0, 400)
	for i := 0; i < 400; i++ {
		statuses = append(statuses, gitengine.CommitStatus{ID: int64(i + 1), Context: fmt.Sprintf("status-%d", i), Status: "success"})
	}
	checkStart := time.Now()
	checks := buildPullRequestChecks(PullRequest{HeadSHA: "sha"}, builds, []string{"docs"}, true, statuses, nil)
	assert.Less(t, time.Since(checkStart), 2*time.Second, "building 1,200 check entries must stay bounded")
	require.Len(t, checks, 1201)
	assert.Equal(t, "required:docs", checks[0].ID, "missing required contexts sort ahead of passing optional checks")
}
