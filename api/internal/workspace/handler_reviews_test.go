package workspace

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func reviewRow(id string, reviewerID *uuid.UUID, reviewer, name, state, commit string, at time.Time) PullRequestReview {
	return PullRequestReview{
		ID: uuid.MustParse(id), ReviewerID: reviewerID, Reviewer: reviewer,
		ReviewerName: name, State: state, CommitSHA: commit, SubmittedAt: at,
		CreatedAt: at, UpdatedAt: at,
	}
}

func TestCanonicalReviewStateAndProviderMapping(t *testing.T) {
	for raw, want := range map[string]string{
		"approved": "approved", "APPROVE": "approved",
		"changes_requested": "changes_requested", "request-changes": "",
		"request_changes": "changes_requested", "commented": "commented",
		"bogus": "",
	} {
		got, ok := canonicalReviewState(raw)
		if want == "" {
			assert.False(t, ok, raw)
			continue
		}
		require.True(t, ok, raw)
		assert.Equal(t, want, got, raw)
	}
	assert.Equal(t, "approved", mapProviderReviewState("approved", false))
	assert.Equal(t, "changes_requested", mapProviderReviewState("REQUEST_CHANGES", false))
	assert.Equal(t, "changes_requested", mapProviderReviewState("rejected", false))
	assert.Equal(t, "commented", mapProviderReviewState("comment", false))
	assert.Equal(t, "dismissed", mapProviderReviewState("approved", true))
	assert.Equal(t, "dismissed", mapProviderReviewState("dismissed", false))
	assert.Equal(t, "", mapProviderReviewState("pending", false))
}

func TestIsPullRequestAuthorMatchesIdentityClaims(t *testing.T) {
	authorID, otherID := uuid.New(), uuid.New()
	assert.True(t, isPullRequestAuthor(&authorID, "ada", &authorID, "someone", "Someone"))
	assert.True(t, isPullRequestAuthor(nil, "Ada", &otherID, "ada", "Ada Lovelace"))
	assert.True(t, isPullRequestAuthor(nil, "ada", nil, "grace", "Ada"))
	assert.False(t, isPullRequestAuthor(&authorID, "ada", &otherID, "grace", "Grace Hopper"))
}

func TestEvaluateMergeBoxRequiresDistinctNonAuthorApprovals(t *testing.T) {
	authorID, reviewerB, reviewerC := uuid.New(), uuid.New(), uuid.New()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	policy := MergePolicy{RequireApprovedReview: true, RequiredApprovals: 2}
	reviewB := reviewRow(uuid.NewString(), &reviewerB, "grace", "Grace Hopper", "approved", "sha2", base)
	reviewC := reviewRow(uuid.NewString(), &reviewerC, "linus", "Linus Torvalds", "approved", "sha2", base.Add(time.Minute))
	self := reviewRow(uuid.NewString(), &authorID, "ada", "Ada Lovelace", "approved", "sha2", base.Add(2*time.Minute))
	box := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{self, reviewB},
	})
	assert.True(t, box.Blocked)
	assert.Equal(t, 1, box.ApprovalCount)
	assert.Equal(t, []string{"Grace Hopper"}, box.Approvals)
	assert.Contains(t, box.Reasons, "Merge requires 2 distinct non-author approval(s) on the current head; 1 valid approval(s) found")
	assert.Contains(t, box.Reasons, "Self-approval by Ada Lovelace does not count")

	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{self, reviewB, reviewC},
	})
	assert.False(t, box.Blocked, box.Reasons)
	assert.Equal(t, 2, box.ApprovalCount)
	assert.ElementsMatch(t, []string{"Grace Hopper", "Linus Torvalds"}, box.Approvals)

	// Duplicate reviews from the same reviewer are collapsed to the latest decision.
	duplicate := reviewRow(uuid.NewString(), &reviewerB, "grace", "Grace Hopper", "approved", "sha2", base.Add(3*time.Minute))
	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{reviewB, duplicate},
	})
	assert.True(t, box.Blocked)
	assert.Equal(t, 1, box.ApprovalCount)

	// Self-approval only counts when the project explicitly allows it.
	allowSelf := MergePolicy{RequireApprovedReview: true, RequiredApprovals: 1, AllowSelfApproval: true}
	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: allowSelf, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{self},
	})
	assert.False(t, box.Blocked, box.Reasons)
	assert.Equal(t, 1, box.ApprovalCount)
}

func TestEvaluateMergeBoxStaleApprovalsDoNotCount(t *testing.T) {
	reviewer := uuid.New()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	policy := MergePolicy{RequireApprovedReview: true, RequiredApprovals: 1}
	stale := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "approved", "old-sha", base)
	box := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, Author: "ada", HeadSHA: "new-sha",
		Reviews: []PullRequestReview{stale},
	})
	assert.True(t, box.Blocked)
	assert.Equal(t, 0, box.ApprovalCount)
	assert.Equal(t, []string{"Grace Hopper"}, box.StaleApprovals)
	assert.Contains(t, box.Reasons, "Stale approvals from Grace Hopper must be renewed on the current commit")

	// A current-head re-review unblocks merge.
	renewed := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "approved", "new-sha", base.Add(time.Hour))
	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, Author: "ada", HeadSHA: "new-sha",
		Reviews: []PullRequestReview{stale, renewed},
	})
	assert.False(t, box.Blocked, box.Reasons)
	assert.Equal(t, []string{"Grace Hopper"}, box.Approvals)
	assert.Empty(t, box.StaleApprovals)
}

func TestEvaluateMergeBoxChangesRequestedBlocksUntilDismissed(t *testing.T) {
	reviewer := uuid.New()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	changes := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "changes_requested", "sha1", base)
	policy := MergePolicy{}
	box := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{changes},
	})
	assert.True(t, box.Blocked)
	assert.Equal(t, []string{"Grace Hopper"}, box.ChangesRequestedBy)
	require.NotEmpty(t, box.Reasons)
	assert.Contains(t, box.Reasons[0], "Changes requested by Grace Hopper")

	dismissed := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "dismissed", "sha1", base.Add(time.Hour))
	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{changes, dismissed},
	})
	assert.False(t, box.Blocked, box.Reasons)
	assert.Empty(t, box.ChangesRequestedBy)

	approval := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "approved", "sha2", base.Add(2*time.Hour))
	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{changes, approval},
	})
	assert.False(t, box.Blocked, box.Reasons)
	assert.Equal(t, []string{"Grace Hopper"}, box.Approvals)
}

func TestEvaluateMergeBoxRequiresAllRequiredChecks(t *testing.T) {
	policy := MergePolicy{RequirePassingChecks: true}
	input := mergePolicyInput{
		Policy: policy, HeadSHA: "sha", RequiredChecksKnown: true,
		RequiredContexts: []string{"CI / test (pull_request)", "docs"},
		Checks: []PullRequestCheck{
			{Context: "CI / test (pull_request)", Required: true, Status: "failure", FailureReason: `Step "Run tests" failed`},
			{Context: "docs", Required: true, Status: "missing", FailureReason: "Required check has not reported for this commit"},
			{Context: "lint", Required: false, Status: "success"},
		},
	}
	box := evaluatePullRequestMergeBox(input)
	assert.True(t, box.Blocked)
	assert.Equal(t, []string{"CI / test (pull_request)", "docs"}, box.FailingChecks)
	require.Len(t, box.Reasons, 2)
	assert.Contains(t, box.Reasons[0], `Required check "CI / test (pull_request)" did not pass (failure): Step "Run tests" failed`)
	assert.Contains(t, box.Reasons[1], `Required check "docs" did not pass (missing)`)

	input.Checks = []PullRequestCheck{
		{Context: "CI / test (pull_request)", Required: true, Status: "success"},
		{Context: "docs", Required: true, Status: "pending"},
	}
	box = evaluatePullRequestMergeBox(input)
	assert.True(t, box.Blocked)
	assert.Equal(t, []string{"docs"}, box.PendingChecks)
	assert.Contains(t, box.Reasons[0], `Required check "docs" is still pending`)

	input.Checks = []PullRequestCheck{
		{Context: "CI / test (pull_request)", Required: true, Status: "success"},
		{Context: "docs", Required: true, Status: "skipped"},
	}
	box = evaluatePullRequestMergeBox(input)
	assert.False(t, box.Blocked, box.Reasons)

	// Unknown or empty required contexts use the legacy successful-build fallback.
	input.RequiredChecksKnown = false
	input.Checks = nil
	input.FallbackChecksPassed = false
	box = evaluatePullRequestMergeBox(input)
	assert.True(t, box.Blocked)
	input.FallbackChecksPassed = true
	box = evaluatePullRequestMergeBox(input)
	assert.False(t, box.Blocked, box.Reasons)

	input.RequiredChecksKnown = true
	input.RequiredContexts = nil
	input.FallbackChecksPassed = false
	box = evaluatePullRequestMergeBox(input)
	assert.True(t, box.Blocked)
}

func TestEvaluateMergeBoxLinkedWorkItemAndPolicyDefaults(t *testing.T) {
	box := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy:  MergePolicy{RequireLinkedWorkItem: true, RequireApprovedReview: true},
		HeadSHA: "sha",
	})
	assert.True(t, box.Blocked)
	assert.Equal(t, 1, box.RequiredApprovals)
	assert.Contains(t, box.Reasons, "A linked work item is required")
	assert.Contains(t, box.Reasons, "Merge requires 1 distinct non-author approval(s) on the current head; 0 valid approval(s) found")
	assert.NotNil(t, box.Reasons)
	assert.NotNil(t, box.Approvals)
	assert.NotNil(t, box.StaleApprovals)
	assert.NotNil(t, box.ChangesRequestedBy)
}

func TestDeriveReviewStatusFromReviews(t *testing.T) {
	authorID, reviewer := uuid.New(), uuid.New()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, "pending", deriveReviewStatusFromReviews(nil, &authorID, "ada", "sha", MergePolicy{}))
	stale := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "approved", "old", base)
	assert.Equal(t, "pending", deriveReviewStatusFromReviews([]PullRequestReview{stale}, &authorID, "ada", "sha", MergePolicy{}))
	approval := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "approved", "sha", base)
	assert.Equal(t, "approved", deriveReviewStatusFromReviews([]PullRequestReview{approval}, &authorID, "ada", "sha", MergePolicy{}))
	self := reviewRow(uuid.NewString(), &authorID, "ada", "Ada Lovelace", "approved", "sha", base)
	assert.Equal(t, "pending", deriveReviewStatusFromReviews([]PullRequestReview{self}, &authorID, "ada", "sha", MergePolicy{}))
	assert.Equal(t, "approved", deriveReviewStatusFromReviews([]PullRequestReview{self}, &authorID, "ada", "sha", MergePolicy{AllowSelfApproval: true}))
	changes := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "changes_requested", "sha", base.Add(time.Minute))
	assert.Equal(t, "changes_requested", deriveReviewStatusFromReviews([]PullRequestReview{approval, changes}, &authorID, "ada", "sha", MergePolicy{}))
	commented := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "commented", "sha", base.Add(2*time.Minute))
	assert.Equal(t, "changes_requested", deriveReviewStatusFromReviews([]PullRequestReview{approval, changes, commented}, &authorID, "ada", "sha", MergePolicy{}))
	dismissed := reviewRow(uuid.NewString(), &reviewer, "grace", "Grace Hopper", "dismissed", "sha", base.Add(3*time.Minute))
	assert.Equal(t, "pending", deriveReviewStatusFromReviews([]PullRequestReview{approval, changes, dismissed}, &authorID, "ada", "sha", MergePolicy{}))
}

func TestNormalizeRequestedReviewers(t *testing.T) {
	reviewers, err := normalizeRequestedReviewers([]string{" grace ", "Grace", "", "linus"})
	require.NoError(t, err)
	assert.Equal(t, []string{"grace", "linus"}, reviewers)
	tooMany := make([]string, maxRequestedReviewers+1)
	for i := range tooMany {
		tooMany[i] = uuid.NewString()
	}
	_, err = normalizeRequestedReviewers(tooMany)
	assert.Error(t, err)
}
