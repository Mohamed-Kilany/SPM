//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// QAT-08: deterministic test data factories
// ---------------------------------------------------------------------------

// factoryArtifact is the common ID projection shared by workspace artifacts.
type factoryArtifact struct {
	ID string `json:"id"`
}

// factoryWorkspace is the subset of GET /projects/:id/workspace the factory
// tests assert. It intentionally mirrors the public JSON contract instead of
// importing workspace models, so a contract regression fails the test.
type factoryWorkspace struct {
	Project struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"project"`
	Members      []projectMemberRow `json:"members"`
	PRDs         []factoryArtifact  `json:"prds"`
	Epics        []factoryArtifact  `json:"epics"`
	Features     []factoryArtifact  `json:"features"`
	WorkItems    []factoryArtifact  `json:"work_items"`
	Sprints      []factoryArtifact  `json:"sprints"`
	Releases     []factoryArtifact  `json:"releases"`
	Environments []factoryArtifact  `json:"environments"`
	TestCases    []factoryArtifact  `json:"test_cases"`
	TestPlans    []factoryArtifact  `json:"test_plans"`
	TestSuites   []factoryArtifact  `json:"test_suites"`
	SuiteCases   []struct {
		SuiteID    string `json:"suite_id"`
		TestCaseID string `json:"test_case_id"`
	} `json:"test_suite_cases"`
	TestRuns []factoryArtifact `json:"test_runs"`
	Results  []struct {
		ID         string `json:"id"`
		TestRunID  string `json:"test_run_id"`
		TestCaseID string `json:"test_case_id"`
	} `json:"test_results"`
	Repositories []factoryRepository  `json:"repositories"`
	Branches     []factoryBranch      `json:"branches"`
	PullRequests []factoryPullRequest `json:"pull_requests"`
	Builds       []factoryBuild       `json:"builds"`
	Deployments  []factoryDeployment  `json:"deployments"`
}

type factoryRepository struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
}

type factoryBranch struct {
	ID           string  `json:"id"`
	RepositoryID string  `json:"repository_id"`
	WorkItemID   *string `json:"work_item_id"`
}

type factoryPullRequest struct {
	ID             string  `json:"id"`
	RepositoryID   string  `json:"repository_id"`
	WorkItemID     *string `json:"work_item_id"`
	SourceBranchID *string `json:"source_branch_id"`
}

type factoryBuild struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
	Status     string `json:"status"`
	CommitSHA  string `json:"commit_sha"`
}

type factoryDeployment struct {
	ID            string  `json:"id"`
	EnvironmentID string  `json:"environment_id"`
	BuildID       *string `json:"build_id"`
}

type factoryProjectAccess struct {
	ProjectID    string   `json:"project_id"`
	Role         string   `json:"role"`
	Capabilities []string `json:"capabilities"`
}

type factoryMe struct {
	Role     string                 `json:"role"`
	Projects []factoryProjectAccess `json:"projects"`
}

func fetchFactoryWorkspace(t *testing.T, token, projectID string) factoryWorkspace {
	t.Helper()
	resp := do(t, http.MethodGet, "/api/v1/projects/"+projectID+"/workspace", token, nil)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var workspace factoryWorkspace
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&workspace))
	return workspace
}

func fetchFactoryMe(t *testing.T, token string) factoryMe {
	t.Helper()
	resp := do(t, http.MethodGet, "/api/v1/auth/me", token, nil)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var me factoryMe
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&me))
	return me
}

func factoryArtifactIDs(items []factoryArtifact) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func factoryIDs[T any](items []T, id func(T) string) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, id(item))
	}
	return ids
}

func requireFactoryStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equalf(t, want, resp.StatusCode, "unexpected response body: %s", body)
}

func requireFactoryArtifact(t *testing.T, label string, ids []string, want string) {
	t.Helper()
	require.Containsf(t, ids, want, "%s %s is missing from the workspace", label, want)
}

func factoryProjectAccessFor(t *testing.T, me factoryMe, projectID string) factoryProjectAccess {
	t.Helper()
	for _, access := range me.Projects {
		if access.ProjectID == projectID {
			return access
		}
	}
	require.Failf(t, "project membership missing", "/auth/me did not include project %s", projectID)
	return factoryProjectAccess{}
}

// TestFactoryScenario_ArtifactCompleteness proves one factory call produces
// every artifact family the platform exposes: planning, work items, test
// management, code, builds and deployments.
func TestFactoryScenario_ArtifactCompleteness(t *testing.T) {
	factory := NewFactory(t)
	scenario := factory.NewScenario(t)

	workspace := fetchFactoryWorkspace(t, scenario.AdminToken, scenario.ProjectID)
	require.Equal(t, scenario.ProjectID, workspace.Project.ID)
	require.Equal(t, scenario.ProjectName, workspace.Project.Name)

	requireFactoryArtifact(t, "PRD", factoryArtifactIDs(workspace.PRDs), scenario.PRDID)
	requireFactoryArtifact(t, "epic", factoryArtifactIDs(workspace.Epics), scenario.EpicID)
	requireFactoryArtifact(t, "feature", factoryArtifactIDs(workspace.Features), scenario.FeatureID)
	requireFactoryArtifact(t, "story", factoryArtifactIDs(workspace.WorkItems), scenario.StoryID)
	requireFactoryArtifact(t, "bug", factoryArtifactIDs(workspace.WorkItems), scenario.BugID)
	requireFactoryArtifact(t, "sprint", factoryArtifactIDs(workspace.Sprints), scenario.SprintID)
	requireFactoryArtifact(t, "release", factoryArtifactIDs(workspace.Releases), scenario.ReleaseID)
	requireFactoryArtifact(t, "environment", factoryArtifactIDs(workspace.Environments), scenario.EnvironmentID)
	requireFactoryArtifact(t, "test plan", factoryArtifactIDs(workspace.TestPlans), scenario.TestPlanID)
	requireFactoryArtifact(t, "test suite", factoryArtifactIDs(workspace.TestSuites), scenario.TestSuiteID)
	requireFactoryArtifact(t, "test case", factoryArtifactIDs(workspace.TestCases), scenario.TestCaseID)
	requireFactoryArtifact(t, "test run", factoryArtifactIDs(workspace.TestRuns), scenario.TestRunID)
	requireFactoryArtifact(t, "repository", factoryIDs(workspace.Repositories, func(r factoryRepository) string { return r.ID }), scenario.RepositoryID)
	requireFactoryArtifact(t, "branch", factoryIDs(workspace.Branches, func(b factoryBranch) string { return b.ID }), scenario.BranchID)
	requireFactoryArtifact(t, "pull request", factoryIDs(workspace.PullRequests, func(p factoryPullRequest) string { return p.ID }), scenario.PullRequestID)
	requireFactoryArtifact(t, "build", factoryIDs(workspace.Builds, func(b factoryBuild) string { return b.ID }), scenario.BuildID)
	requireFactoryArtifact(t, "deployment", factoryIDs(workspace.Deployments, func(d factoryDeployment) string { return d.ID }), scenario.DeploymentID)

	// The test suite and run must actually reference the seeded case, not just
	// exist as empty containers.
	var suiteCaseFound bool
	for _, suiteCase := range workspace.SuiteCases {
		if suiteCase.SuiteID == scenario.TestSuiteID && suiteCase.TestCaseID == scenario.TestCaseID {
			suiteCaseFound = true
		}
	}
	require.True(t, suiteCaseFound, "test suite does not contain the seeded case")

	var resultFound bool
	for _, result := range workspace.Results {
		if result.TestRunID == scenario.TestRunID && result.TestCaseID == scenario.TestCaseID {
			resultFound = true
		}
	}
	require.True(t, resultFound, "test run does not contain the seeded case result")

	content := factory.Content()
	var buildFound bool
	for _, build := range workspace.Builds {
		if build.ID != scenario.BuildID {
			continue
		}
		buildFound = true
		require.Equal(t, "success", build.Status)
		require.Equal(t, content.BuildExternalID, build.ExternalID)
		require.Equal(t, content.CommitSHA, build.CommitSHA)
	}
	require.True(t, buildFound, "seeded build is missing")

	var deploymentFound bool
	for _, deployment := range workspace.Deployments {
		if deployment.ID != scenario.DeploymentID {
			continue
		}
		deploymentFound = true
		require.Equal(t, scenario.EnvironmentID, deployment.EnvironmentID)
		require.NotNil(t, deployment.BuildID)
		require.Equal(t, scenario.BuildID, *deployment.BuildID)
	}
	require.True(t, deploymentFound, "seeded deployment is missing")

	// Branch and pull request traceability survives the round trip.
	for _, branch := range workspace.Branches {
		if branch.ID != scenario.BranchID {
			continue
		}
		require.Equal(t, scenario.RepositoryID, branch.RepositoryID)
		require.NotNil(t, branch.WorkItemID)
		require.Equal(t, scenario.StoryID, *branch.WorkItemID)
	}
	for _, pr := range workspace.PullRequests {
		if pr.ID != scenario.PullRequestID {
			continue
		}
		require.Equal(t, scenario.RepositoryID, pr.RepositoryID)
		require.NotNil(t, pr.WorkItemID)
		require.Equal(t, scenario.StoryID, *pr.WorkItemID)
		require.NotNil(t, pr.SourceBranchID)
		require.Equal(t, scenario.BranchID, *pr.SourceBranchID)
	}

	expectedRoles := map[string]string{
		"owner":         "owner",
		"maintainer":    "maintainer",
		"developer":     "developer",
		"tester":        "tester",
		"viewer":        "viewer",
		"global-viewer": "viewer",
	}
	for key, user := range scenario.Users {
		require.Equalf(t, expectedRoles[key], memberRole(workspace.Members, user.ID),
			"role fixture %s has the wrong project role", key)
	}
}

// TestFactoryRoleFixtures_MatchAuthorizationMatrix proves the factory role
// fixtures reproduce docs/AUTHZ.md exactly, including the global viewer
// read-only override and representative handler-level restrictions.
func TestFactoryRoleFixtures_MatchAuthorizationMatrix(t *testing.T) {
	factory := NewFactory(t)
	scenario := factory.NewScenario(t)

	allCapabilities := []string{
		"project.read", "planning.write", "work_item.write", "test.write",
		"code.read", "code.write", "pr.review", "pr.merge",
		"delivery.read", "delivery.deploy", "delivery.rollback",
		"settings.write", "member.write", "audit.read",
	}
	readOnly := []string{"project.read", "code.read", "delivery.read"}
	developerCapabilities := []string{
		"project.read", "planning.write", "work_item.write", "test.write",
		"code.read", "code.write", "pr.review", "delivery.read", "delivery.deploy",
	}
	testerCapabilities := []string{
		"project.read", "work_item.write", "test.write", "code.read", "delivery.read",
	}

	cases := []struct {
		key          string
		globalRole   string
		projectRole  string
		projectID    string
		capabilities []string
	}{
		{"owner", "member", "owner", scenario.ProjectID, allCapabilities},
		{"maintainer", "member", "maintainer", scenario.ProjectID, allCapabilities},
		{"developer", "member", "developer", scenario.ProjectID, developerCapabilities},
		{"tester", "member", "tester", scenario.ProjectID, testerCapabilities},
		{"viewer", "member", "viewer", scenario.ProjectID, readOnly},
		{"global-viewer", "viewer", "owner", scenario.GlobalViewerProjectID, readOnly},
	}
	require.NotEmpty(t, scenario.GlobalViewerProjectID)

	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.key, func(t *testing.T) {
			token := scenario.Login(t, testCase.key)
			me := fetchFactoryMe(t, token)
			require.Equal(t, testCase.globalRole, me.Role)
			access := factoryProjectAccessFor(t, me, testCase.projectID)
			require.Equal(t, testCase.projectRole, access.Role)
			require.ElementsMatch(t, testCase.capabilities, access.Capabilities)
		})
	}

	// The capability grant is necessary but not sufficient: handlers enforce
	// narrower rules for testers, developers and ownership grants.
	viewer := scenario.Login(t, "viewer")
	requireFactoryStatus(t, do(t, http.MethodPost,
		"/api/v1/projects/"+scenario.ProjectID+"/sprints", viewer,
		map[string]string{"name": "viewer denied"}), http.StatusForbidden)

	tester := scenario.Login(t, "tester")
	requireFactoryStatus(t, do(t, http.MethodPost,
		"/api/v1/projects/"+scenario.ProjectID+"/work-items", tester,
		map[string]any{"type": "story", "title": "tester denied"}), http.StatusForbidden)

	developer := scenario.Login(t, "developer")
	requireFactoryStatus(t, do(t, http.MethodPost,
		"/api/v1/projects/"+scenario.ProjectID+"/environments", developer,
		map[string]any{"name": "production", "type": "production"}), http.StatusForbidden)

	outsider := factory.NewUser(t, "outsider", "member")
	maintainer := scenario.Login(t, "maintainer")
	requireFactoryStatus(t, do(t, http.MethodPost,
		"/api/v1/projects/"+scenario.ProjectID+"/members", maintainer,
		map[string]string{"user_id": outsider.ID, "role": "owner"}), http.StatusForbidden)

	// A global admin has break-glass access without a project membership.
	admin := scenario.AdminToken
	adminMe := fetchFactoryMe(t, admin)
	require.Equal(t, "admin", adminMe.Role)
	requireFactoryStatus(t, do(t, http.MethodGet,
		"/api/v1/projects/"+scenario.ProjectID+"/workspace", admin, nil), http.StatusOK)
}

// TestFactorySeed_IsDeterministic proves generated content depends only on the
// numeric seed, so a failed run can be replayed with SPM_TEST_SEED.
func TestFactorySeed_IsDeterministic(t *testing.T) {
	first := newFactory(t, 424242)
	second := newFactory(t, 424242)
	different := newFactory(t, 424243)

	require.Equal(t, first.Content(), second.Content())
	require.NotEqual(t, first.Content(), different.Content())
	require.Equal(t, int64(424242), first.Seed())
	require.NotEmpty(t, first.Content().Codename)
	require.Len(t, first.Content().CommitSHA, 40)
	require.NotEmpty(t, first.Content().CaseSteps)
}

// TestFactoryCleanup_IsScoped proves cleanup deletes only rows created by this
// factory and leaves another factory's rows untouched.
func TestFactoryCleanup_IsScoped(t *testing.T) {
	primary := NewFactory(t)
	scenario := primary.NewScenario(t)

	sentinel := NewFactory(t)
	sentinelProject, _ := sentinel.NewProject(t, "sentinel")

	primary.CleanupNow()
	require.False(t, primary.ProjectExists(t, scenario.ProjectID))
	require.False(t, primary.UserExists(t, scenario.Users["owner"].ID))
	require.True(t, sentinel.ProjectExists(t, sentinelProject))

	sentinel.CleanupNow()
	require.False(t, sentinel.ProjectExists(t, sentinelProject))
}

// TestFactoryData_IsSynthetic proves fixtures use reserved example domains,
// factory prefixes and seed-derived content instead of production data.
func TestFactoryData_IsSynthetic(t *testing.T) {
	factory := NewFactory(t)
	scenario := factory.NewScenario(t)
	content := factory.Content()

	require.Equal(t, contentForSeed(factory.Seed()), content)
	require.Contains(t, scenario.ProjectName, factoryNamePrefix+" ")
	require.Contains(t, scenario.ProjectName, content.Codename)
	require.Contains(t, content.PRDContent, "Seed")
	require.Contains(t, strings.ToLower(content.PRDContent), "no customer data")

	for key, user := range scenario.Users {
		require.Truef(t, strings.HasPrefix(user.Username, factoryUserPrefix+"-"),
			"%s username %q is not factory-prefixed", key, user.Username)
		require.Truef(t, strings.HasSuffix(user.Email, "@"+factoryEmailDomain),
			"%s email %q is not on the reserved example domain", key, user.Email)
		require.NotContains(t, user.Email, "+")
		parts := strings.SplitN(user.Email, "@", 2)
		require.Len(t, parts, 2)
		require.Equal(t, factoryEmailDomain, parts[1])
		require.NotEmpty(t, user.Password)
	}
}

// TestFactoryParallel_Isolation creates two scenarios in parallel and proves
// each owner can read its own project but not the other. Cleanup also runs in
// parallel, exercising namespace-scoped deletes.
func TestFactoryParallel_Isolation(t *testing.T) {
	skipIfNoStack(t)

	type scenarioEntry struct {
		projectID string
		token     string
	}
	var mu sync.Mutex
	entries := make([]scenarioEntry, 0, 2)
	var ready sync.WaitGroup
	ready.Add(2)

	for i := 0; i < 2; i++ {
		i := i
		t.Run(fmt.Sprintf("worker-%d", i), func(t *testing.T) {
			t.Parallel()

			registered := false
			defer func() {
				if !registered {
					ready.Done()
				}
			}()

			factory := NewFactory(t)
			scenario := factory.NewScenario(t)
			token := scenario.Login(t, "owner")

			mu.Lock()
			entries = append(entries, scenarioEntry{projectID: scenario.ProjectID, token: token})
			mu.Unlock()
			registered = true
			ready.Done()
			ready.Wait()

			mu.Lock()
			snapshot := append([]scenarioEntry(nil), entries...)
			mu.Unlock()
			require.Len(t, snapshot, 2)

			other := snapshot[0]
			if other.projectID == scenario.ProjectID {
				other = snapshot[1]
			}
			require.NotEqual(t, scenario.ProjectID, other.projectID,
				"parallel factories must not share a project")

			requireFactoryStatus(t, do(t, http.MethodGet,
				"/api/v1/projects/"+other.projectID+"/workspace", token, nil),
				http.StatusForbidden)
			requireFactoryStatus(t, do(t, http.MethodGet,
				"/api/v1/projects/"+scenario.ProjectID+"/workspace", token, nil),
				http.StatusOK)
		})
	}
}
