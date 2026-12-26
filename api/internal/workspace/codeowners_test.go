package workspace

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCodeOwnersRulesAndGlobMatching(t *testing.T) {
	content := strings.Join([]string{
		"# comment line",
		"* @fallback",
		"/docs/ @org/docs-team @docs-lead",
		"*.go @go-owner @org/go-team",
		"src/api/**/*.ts @api-owner",
		"docs/generated/** @gen-owner",
		"\\# escaped.md @escaped",
		"not-owner-only",
		"!ignored.md @ignored",
	}, "\n")
	rules := parseCodeOwners(content)
	require.Len(t, rules, 5)
	assert.Equal(t, []string{"@fallback"}, rules[0].Owners)
	assert.Equal(t, []string{"@org/docs-team", "@docs-lead"}, rules[1].Owners)
	assert.Equal(t, []string{"@go-owner", "@org/go-team"}, rules[2].Owners)

	requirements := buildCodeOwnerRequirements(rules, []string{
		"src/api/v2/client.ts",
		"src/api/internal.ts",
		"pkg/server/main.go",
		"docs/runbook.md",
		"docs/generated/api.md",
		"README.md",
		"src/api/v2/client.ts",
		" ",
	})
	byPattern := map[string]CodeOwnerRequirement{}
	for _, requirement := range requirements {
		byPattern[requirement.Pattern] = requirement
	}
	require.Contains(t, byPattern, "src/api/**/*.ts")
	assert.Equal(t, []string{"src/api/internal.ts", "src/api/v2/client.ts"}, byPattern["src/api/**/*.ts"].Paths)
	require.Contains(t, byPattern, "*.go")
	assert.Equal(t, []string{"pkg/server/main.go"}, byPattern["*.go"].Paths)
	require.Contains(t, byPattern, "/docs/")
	assert.Equal(t, []string{"docs/runbook.md"}, byPattern["/docs/"].Paths)
	// Later matching rules win over broader earlier rules.
	require.Contains(t, byPattern, "docs/generated/**")
	assert.Equal(t, []string{"docs/generated/api.md"}, byPattern["docs/generated/**"].Paths)
	require.Contains(t, byPattern, "*")
	assert.Equal(t, []string{"README.md"}, byPattern["*"].Paths)
}

func TestReviewMatchesCodeOwnersIndividualsAndTeams(t *testing.T) {
	teams := map[string][]string{
		"platform":     {"grace", "linus"},
		"docs-team":    {"ada"},
		"security":     {"nobody"},
		"old-platform": {"grace"},
	}
	review := reviewRow(uuid.NewString(), nil, "Grace", "Grace Hopper", "approved", "sha", time.Now())
	assert.True(t, reviewMatchesCodeOwners(review, []string{"@grace"}, teams))
	assert.True(t, reviewMatchesCodeOwners(review, []string{"@org/platform"}, teams))
	assert.True(t, reviewMatchesCodeOwners(review, []string{"@platform"}, teams))
	assert.False(t, reviewMatchesCodeOwners(review, []string{"@docs-team"}, teams))
	assert.False(t, reviewMatchesCodeOwners(review, []string{"@org/security"}, teams))
	assert.False(t, reviewMatchesCodeOwners(reviewRow(uuid.NewString(), nil, "", "", "approved", "sha", time.Now()),
		[]string{"@platform"}, teams))
	displayOnly := reviewRow(uuid.NewString(), nil, "grace", "Grace Hopper", "approved", "sha", time.Now())
	assert.True(t, reviewMatchesCodeOwners(displayOnly, []string{"@grace"}, teams))
}

func TestEvaluateMergeBoxRequiresCodeOwners(t *testing.T) {
	authorID, reviewerID := uuid.New(), uuid.New()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	approval := reviewRow(uuid.NewString(), &reviewerID, "grace", "Grace Hopper", "approved", "sha2", base)
	requirement := CodeOwnerRequirement{
		Pattern: "*.go",
		Paths:   []string{"main.go"},
		Owners:  []string{"@grace", "@org/platform"},
	}
	policy := MergePolicy{RequireCodeOwners: true}

	unloaded := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{approval}, CodeOwnersLoaded: false,
		CodeOwnersError: "provider offline",
	})
	assert.True(t, unloaded.Blocked)
	assert.True(t, unloaded.RequireCodeOwners)
	assert.False(t, unloaded.CodeOwnersLoaded)
	assert.Contains(t, strings.Join(unloaded.Reasons, " "), "CODEOWNERS could not be loaded")
	assert.Contains(t, strings.Join(unloaded.Reasons, " "), "provider offline")

	loadError := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{approval}, CodeOwnersLoaded: true,
		CodeOwnersError: "Failed to load changed files",
	})
	assert.True(t, loadError.Blocked)
	assert.Contains(t, strings.Join(loadError.Reasons, " "), "CODEOWNERS evaluation failed")

	unsatisfied := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		CodeOwnersLoaded:      true,
		CodeOwnersSource:      "CODEOWNERS",
		CodeOwnerRequirements: []CodeOwnerRequirement{requirement},
		CodeOwnerTeams:        map[string][]string{"platform": {"linus"}},
	})
	assert.True(t, unsatisfied.Blocked)
	require.Len(t, unsatisfied.CodeOwnersRequirements, 1)
	assert.False(t, unsatisfied.CodeOwnersRequirements[0].Satisfied)
	assert.Empty(t, unsatisfied.CodeOwnersRequirements[0].ApprovedBy)
	assert.Contains(t, unsatisfied.Reasons, "Code owner approval from @grace, @org/platform is required for main.go")

	satisfied := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{approval}, CodeOwnersLoaded: true,
		CodeOwnersSource:      "CODEOWNERS",
		CodeOwnerRequirements: []CodeOwnerRequirement{requirement},
		CodeOwnerTeams:        map[string][]string{"platform": {"linus"}},
	})
	assert.False(t, satisfied.Blocked, satisfied.Reasons)
	require.Len(t, satisfied.CodeOwnersRequirements, 1)
	assert.True(t, satisfied.CodeOwnersRequirements[0].Satisfied)
	assert.Equal(t, []string{"Grace Hopper"}, satisfied.CodeOwnersRequirements[0].ApprovedBy)

	stale := approval
	stale.CommitSHA = "old-sha"
	staleSatisfied := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{stale}, CodeOwnersLoaded: true,
		CodeOwnerRequirements: []CodeOwnerRequirement{requirement},
	})
	assert.True(t, staleSatisfied.Blocked)
	assert.Contains(t, strings.Join(staleSatisfied.Reasons, " "), "Code owner approval from @grace, @org/platform")

	self := reviewRow(uuid.NewString(), &authorID, "ada", "Ada Lovelace", "approved", "sha2", base)
	selfSatisfied := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{self}, CodeOwnersLoaded: true,
		CodeOwnerRequirements: []CodeOwnerRequirement{{Pattern: "*", Paths: []string{"main.go"}, Owners: []string{"@ada"}}},
	})
	assert.True(t, selfSatisfied.Blocked)
	assert.False(t, selfSatisfied.CodeOwnersRequirements[0].Satisfied)

	teamApproval := reviewRow(uuid.NewString(), &reviewerID, "linus", "Linus Torvalds", "approved", "sha2", base)
	teamSatisfied := evaluatePullRequestMergeBox(mergePolicyInput{
		Policy: policy, AuthorID: &authorID, Author: "ada", HeadSHA: "sha2",
		Reviews: []PullRequestReview{teamApproval}, CodeOwnersLoaded: true,
		CodeOwnerRequirements: []CodeOwnerRequirement{{Pattern: "*", Paths: []string{"main.go"}, Owners: []string{"@org/platform"}}},
		CodeOwnerTeams:        map[string][]string{"platform": {"linus"}},
	})
	assert.False(t, teamSatisfied.Blocked, teamSatisfied.Reasons)
	assert.True(t, teamSatisfied.CodeOwnersRequirements[0].Satisfied)
}

func TestThreadAnchorStaleAndSuggestionNormalization(t *testing.T) {
	assert.True(t, threadAnchorStale("sha1", "sha2", false))
	assert.False(t, threadAnchorStale("sha1", "sha2", true))
	assert.False(t, threadAnchorStale("sha2", "sha2", false))
	assert.False(t, threadAnchorStale("", "sha2", false))
	assert.False(t, threadAnchorStale("sha1", "", false))

	suggestion, err := normalizeThreadSuggestion("   ")
	require.NoError(t, err)
	assert.Equal(t, "", suggestion)
	suggestion, err = normalizeThreadSuggestion("  return x + 1;\x00  ")
	require.NoError(t, err)
	assert.Equal(t, "return x + 1;", suggestion)
	_, err = normalizeThreadSuggestion(strings.Repeat("a", 10001))
	assert.Error(t, err)
}

func TestReviewTeamNormalizationAndMatching(t *testing.T) {
	teams := []ReviewTeam{
		{ID: uuid.New(), Name: "Platform Reviewers", Slug: "platform-reviewers"},
		{ID: uuid.New(), Name: "Docs", Slug: "docs"},
		{Name: "Uppercase Not Normalized"},
	}
	token, found := findReviewTeam(teams, "Platform Reviewers")
	require.True(t, found)
	assert.Equal(t, "platform-reviewers", token.Slug)
	_, found = findReviewTeam(teams, "@org/platform-reviewers")
	assert.True(t, found)
	_, found = findReviewTeam(teams, "@org/docs")
	assert.True(t, found)
	_, found = findReviewTeam(teams, "missing")
	assert.False(t, found)

	canonical, err := canonicalizeReviewTeamTokens(teams[:2], []string{"Platform Reviewers", "docs", "platform-reviewers"}, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"platform-reviewers", "docs"}, canonical)
	_, err = canonicalizeReviewTeamTokens(teams[:2], []string{"missing"}, true)
	assert.Error(t, err)
	legacy, err := canonicalizeReviewTeamTokens(teams[:2], []string{"@org/missing", "docs"}, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"org/missing", "docs"}, legacy)

	merged := mergeReviewTeamTokens(teams[:2], []string{"Platform Reviewers"}, []string{"platform-reviewers", "docs"})
	assert.Equal(t, []string{"Platform Reviewers", "docs"}, merged)

	tokens, err := normalizeReviewTeamTokens([]string{" team:platform-reviewers ", "@docs", "PLATFORM-REVIEWERS", ""})
	require.NoError(t, err)
	assert.Equal(t, []string{"platform-reviewers", "docs"}, tokens)
	tooMany := make([]string, maxReviewTeams+1)
	for i := range tooMany {
		tooMany[i] = uuid.NewString()
	}
	_, err = normalizeReviewTeamTokens(tooMany)
	assert.Error(t, err)

	assert.Equal(t, "platform-security", slugifyReviewTeam("  Platform & Security! "))
	assert.Equal(t, "team-2", slugifyReviewTeam("Team 2"))
	assert.Equal(t, "", slugifyReviewTeam("!!!"))
}

func TestNormalizeReviewTeamInputAndMembers(t *testing.T) {
	input, err := normalizeReviewTeamInput(reviewTeamRequest{
		Name: " Platform Reviewers ", Slug: " Platform-Reviewers ", Description: "Owners",
		Members: []string{"grace", " Grace ", "", "linus"},
	})
	require.NoError(t, err)
	assert.Equal(t, "Platform Reviewers", input.Name)
	assert.Equal(t, "platform-reviewers", input.Slug)
	assert.Equal(t, []string{"grace", "linus"}, input.Members)

	input, err = normalizeReviewTeamInput(reviewTeamRequest{Name: "Docs Team"})
	require.NoError(t, err)
	assert.Equal(t, "docs-team", input.Slug)
	_, err = normalizeReviewTeamInput(reviewTeamRequest{Name: "   "})
	assert.Error(t, err)
	_, err = normalizeReviewTeamInput(reviewTeamRequest{Name: "Team", Slug: "Bad Slug"})
	assert.Error(t, err)

	reviewers := sanitizeReviewerList([]string{" grace ", "Grace", "", "linus"})
	assert.Equal(t, []string{"grace", "linus"}, reviewers)
}
