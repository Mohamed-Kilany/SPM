package workspace

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeMergePolicyMatrix(t *testing.T) {
	settings := DefaultProjectSettings()
	assert.Equal(t, []string{"merge", "squash", "rebase"}, settings.MergePolicy.AllowedMergeMethods)
	assert.Equal(t, "merge", settings.MergePolicy.DefaultMergeMethod)
	assert.False(t, settings.MergePolicy.RequireBranchUpToDate)
	assert.False(t, settings.MergePolicy.DeleteBranchOnMerge)

	// Omitting allowed_merge_methods on an update payload permits all three
	// methods, and an explicit default must be one of them.
	policy, err := normalizeMergePolicy(MergePolicy{DefaultMergeMethod: "rebase"}, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"merge", "squash", "rebase"}, policy.AllowedMergeMethods)
	assert.Equal(t, "rebase", policy.DefaultMergeMethod)

	// Tokens are trimmed, deduplicated and stored in canonical order.
	policy, err = normalizeMergePolicy(MergePolicy{
		AllowedMergeMethods: []string{" SQUASH ", "merge", "squash", ""},
	}, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"merge", "squash"}, policy.AllowedMergeMethods)
	assert.Equal(t, "merge", policy.DefaultMergeMethod)

	// An empty default derives merge when allowed, otherwise the first allowed.
	policy, err = normalizeMergePolicy(MergePolicy{
		AllowedMergeMethods:   []string{"rebase"},
		RequireBranchUpToDate: true,
		DeleteBranchOnMerge:   true,
	}, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"rebase"}, policy.AllowedMergeMethods)
	assert.Equal(t, "rebase", policy.DefaultMergeMethod)
	assert.True(t, policy.RequireBranchUpToDate)
	assert.True(t, policy.DeleteBranchOnMerge)

	// Explicit empty lists, unsupported tokens and invalid defaults are rejected.
	_, err = normalizeMergePolicy(MergePolicy{AllowedMergeMethods: []string{}}, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "At least one merge method")
	for _, candidate := range []MergePolicy{
		{AllowedMergeMethods: []string{"merge", "octopus"}},
		{AllowedMergeMethods: []string{"squash"}, DefaultMergeMethod: "merge"},
		{AllowedMergeMethods: []string{"merge"}, DefaultMergeMethod: "cherry-pick"},
	} {
		_, err := normalizeMergePolicy(candidate, true)
		require.Error(t, err, "%+v", candidate)
	}

	// Zero-value policy models historical merge-only behavior without changing
	// the approval/check defaults used by existing callers.
	zero := MergePolicy{}
	assert.Equal(t, []string{"merge"}, zero.EffectiveAllowedMergeMethods())
	assert.Equal(t, "merge", zero.EffectiveDefaultMergeMethod())
}

func TestDecodeSettingsNormalizesMergePolicy(t *testing.T) {
	settings := decodeSettings([]byte(`{"merge_policy":{"allowed_merge_methods":["REBASE","bogus","squash"],"default_merge_method":"merge","require_branch_up_to_date":true,"delete_branch_on_merge":true}}`))
	assert.Equal(t, []string{"squash", "rebase"}, settings.MergePolicy.AllowedMergeMethods)
	assert.Equal(t, "squash", settings.MergePolicy.DefaultMergeMethod)
	assert.True(t, settings.MergePolicy.RequireBranchUpToDate)
	assert.True(t, settings.MergePolicy.DeleteBranchOnMerge)

	// Existing defaults survive partial stored documents written before the
	// merge-method fields existed.
	partial := decodeSettings([]byte(`{"merge_policy":{"require_linked_work_item":true}}`))
	assert.Equal(t, []string{"merge", "squash", "rebase"}, partial.MergePolicy.AllowedMergeMethods)
	assert.Equal(t, "merge", partial.MergePolicy.DefaultMergeMethod)
}

func TestEvaluateMergeBoxConflictsAndFreshness(t *testing.T) {
	box := evaluatePullRequestMergeBox(mergePolicyInput{Policy: MergePolicy{}})
	assert.False(t, box.Blocked)
	assert.Equal(t, []string{"merge"}, box.AllowedMergeMethods)
	assert.Equal(t, "merge", box.DefaultMergeMethod)
	assert.False(t, box.RequireBranchUpToDate)
	assert.False(t, box.DeleteBranchOnMerge)
	assert.False(t, box.MergeableKnown)
	assert.False(t, box.HasConflicts)
	assert.False(t, box.BranchUpToDateKnown)
	assert.Equal(t, 0, box.BranchBehindBy)

	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy:         MergePolicy{AllowedMergeMethods: []string{"squash"}, DefaultMergeMethod: "squash", DeleteBranchOnMerge: true},
		TargetBranch:   "main",
		MergeableKnown: true,
		Mergeable:      false,
	})
	assert.True(t, box.Blocked)
	assert.True(t, box.HasConflicts)
	assert.True(t, box.MergeableKnown)
	assert.False(t, box.Mergeable)
	assert.Equal(t, []string{"squash"}, box.AllowedMergeMethods)
	assert.Equal(t, "squash", box.DefaultMergeMethod)
	assert.True(t, box.DeleteBranchOnMerge)
	assert.Equal(t, "main", box.TargetBranch)
	reasons := strings.Join(box.Reasons, " ")
	assert.Contains(t, reasons, "Merge conflict")
	assert.Contains(t, reasons, "main")

	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: MergePolicy{RequireBranchUpToDate: true}, TargetBranch: "main",
		MergeableKnown: true, Mergeable: true,
		BranchUpToDateKnown: true, BranchUpToDate: false, BranchBehindBy: 2,
	})
	assert.True(t, box.Blocked)
	assert.False(t, box.HasConflicts)
	assert.Equal(t, 2, box.BranchBehindBy)
	assert.Contains(t, strings.Join(box.Reasons, " "), "2 commit(s) behind")

	// Unknown freshness fails closed when the policy requires an up-to-date branch.
	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: MergePolicy{RequireBranchUpToDate: true}, FreshnessError: "provider timeout",
	})
	assert.True(t, box.Blocked)
	assert.False(t, box.BranchUpToDateKnown)
	assert.Contains(t, strings.Join(box.Reasons, " "), "not confirmed up to date")
	assert.Contains(t, strings.Join(box.Reasons, " "), "provider timeout")

	// Behind count is informational when freshness is not enforced.
	box = evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: MergePolicy{}, MergeableKnown: true, Mergeable: true,
		BranchUpToDateKnown: true, BranchUpToDate: false, BranchBehindBy: 3,
	})
	assert.False(t, box.Blocked, box.Reasons)
	assert.Equal(t, 3, box.BranchBehindBy)

	// Provider conflict verification failures fail closed with an explicit reason.
	box = evaluatePullRequestMergeBox(mergePolicyInput{Policy: MergePolicy{}, ConflictCheckError: "gitea unavailable"})
	assert.True(t, box.Blocked)
	assert.False(t, box.HasConflicts)
	assert.Contains(t, strings.Join(box.Reasons, " "), "Merge conflicts could not be verified: gitea unavailable")
}

func TestResolveMergeStrategyMatrix(t *testing.T) {
	box := PullRequestMergeBox{AllowedMergeMethods: []string{"merge", "squash"}, DefaultMergeMethod: "merge"}
	method, reason := resolveMergeStrategy("", box)
	assert.Equal(t, "merge", method)
	assert.Empty(t, reason)
	method, reason = resolveMergeStrategy(" SQUASH ", box)
	assert.Equal(t, "squash", method)
	assert.Empty(t, reason)
	_, reason = resolveMergeStrategy("rebase", box)
	assert.Contains(t, reason, "not allowed by project policy")
	_, reason = resolveMergeStrategy("octopus", box)
	assert.Contains(t, reason, "not supported")
}

func TestBuildTraceabilityLinksPostMergeEvidence(t *testing.T) {
	now := time.Now().UTC()
	projectID := uuid.New()
	prdID := uuid.New()
	epicID := uuid.New()
	featureID := uuid.New()
	storyID := uuid.New()
	repoID := uuid.New()
	branchID := uuid.New()
	prDirectID := uuid.New()
	prViaBranchID := uuid.New()
	caseID := uuid.New()
	buildByPullRequestID := uuid.New()
	buildByWorkItemID := uuid.New()
	deploymentID := uuid.New()
	mergeSHA := "merge-sha"

	w := Workspace{
		Project: Project{ID: projectID},
		PRDs:    []PRD{{ID: prdID, ProjectID: projectID, Title: "PRD"}},
		Epics:   []Epic{{ID: epicID, ProjectID: projectID, PRDID: &prdID, Title: "Epic"}},
		Features: []Feature{{
			ID: featureID, ProjectID: projectID, EpicID: epicID, Title: "Feature",
		}},
		WorkItems: []WorkItem{{
			ID: storyID, ProjectID: projectID, FeatureID: &featureID,
			Type: TypeStory, Title: "Story", Status: StatusInReview,
		}},
		TestCases: []TestCase{{
			ID: caseID, ProjectID: projectID, FeatureID: &featureID, Title: "Case", Status: "ready",
		}},
		TestResults: []TestResult{{
			ID: uuid.New(), TestCaseID: caseID, Status: TestPassed, UpdatedAt: now, CreatedAt: now,
		}},
		Branches: []GitBranch{{
			ID: branchID, RepositoryID: repoID, WorkItemID: &storyID,
			Name: "feature/merge-policy", Status: "merged",
		}},
		PullRequests: []PullRequest{
			{
				ID: prDirectID, RepositoryID: repoID, WorkItemID: &storyID,
				SourceBranchID: &branchID, Number: 1, Title: "Direct", Status: "merged",
				MergeCommitSHA: mergeSHA,
			},
			{
				// Linked only through the source branch, like provider-synced PRs.
				ID: prViaBranchID, RepositoryID: repoID,
				SourceBranchID: &branchID, Number: 2, Title: "Via branch", Status: "merged",
			},
		},
		Builds: []Build{
			{
				ID: buildByPullRequestID, ProjectID: projectID, RepositoryID: &repoID,
				CommitSHA: "queued-sha", PullRequestID: &prDirectID, Status: "success",
			},
			{
				ID: buildByWorkItemID, ProjectID: projectID, RepositoryID: &repoID,
				CommitSHA: "another-sha", WorkItemID: &storyID, Status: "success",
			},
		},
		Deployments: []Deployment{{
			ID: deploymentID, ProjectID: projectID, BuildID: &buildByPullRequestID,
			Status: "succeeded", HealthStatus: "healthy",
		}},
	}

	resp := buildTraceability(w)
	require.Len(t, resp.Features, 1)
	row := resp.Features[0]
	assert.Equal(t, 2, row.PRCount)
	assert.Equal(t, 1, row.BranchCount)
	assert.Equal(t, 2, row.BuildCount)
	assert.Equal(t, 1, row.Deployments)
	assert.Equal(t, []uuid.UUID{prDirectID, prViaBranchID}, row.PullRequestIDs)
	assert.Equal(t, []uuid.UUID{branchID}, row.BranchIDs)
	assert.Equal(t, []uuid.UUID{buildByPullRequestID, buildByWorkItemID}, row.BuildIDs)
	assert.Equal(t, []uuid.UUID{deploymentID}, row.DeploymentIDs)
	assert.Empty(t, row.Gaps)
}
