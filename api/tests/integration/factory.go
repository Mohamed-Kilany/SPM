//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// QAT-08 test data factory.
//
// The factory creates isolated projects, users for every documented role and a
// complete planning/test/code/build/deployment graph in one call. All content
// is synthetic and derives from a numeric seed; identifiers carry a per-run
// namespace so parallel tests and repeated runs never collide.
//
// Environment:
//
//	SPM_TEST_SEED     integer seed for generated content (default 20261207)
//	SPM_TEST_RUN_ID   identifier namespace for this run (default process start)
//	SPM_TEST_KEEP_DATA=1  keep factory rows for debugging instead of cleanup
//
// Cleanup is scoped to the IDs this factory created and re-checks the QAT-08
// name prefixes before deleting. Never point DATABASE_URL at production.

const (
	defaultFactorySeed = int64(20261207)
	factoryNamePrefix  = "QAT-08"
	factoryUserPrefix  = "qat08"
	factoryEmailDomain = "example.com"
)

var (
	factoryInstanceSeq atomic.Int64
	nonSlugCharacters  = regexp.MustCompile(`[^a-z0-9-]+`)
)

// Factory creates deterministic, isolated test data through the public API.
type Factory struct {
	t          *testing.T
	seed       int64
	runID      string
	namespace  string
	adminToken string
	content    seedContent

	mu               sync.Mutex
	projectIDs       []string
	userIDs          []string
	lastMemberChange time.Time
	nameSeq          int
	userSeq          int
	cleaned          bool
}

// FactoryUser is one synthetic account and its project membership.
type FactoryUser struct {
	ID          string
	Username    string
	Email       string
	Password    string
	GlobalRole  string
	ProjectRole string

	scenario *Scenario
	mu       sync.Mutex
	token    string
}

// Scenario is a complete, isolated project graph created with one call.
type Scenario struct {
	Factory     *Factory
	AdminToken  string
	ProjectID   string
	ProjectName string

	Users map[string]*FactoryUser

	// GlobalViewerProjectID is a second project owned by the global-viewer
	// fixture. The platform allows one owner per project, so a global viewer
	// cannot own the main scenario project alongside the owner fixture.
	GlobalViewerProjectID string

	PRDID     string
	EpicID    string
	FeatureID string
	StoryID   string
	BugID     string

	SprintID  string
	ReleaseID string

	EnvironmentID string
	TestPlanID    string
	TestSuiteID   string
	TestCaseID    string
	TestRunID     string

	RepositoryID   string
	RepositoryName string
	WebhookToken   string
	BranchID       string
	PullRequestID  string

	BuildID      string
	DeploymentID string
}

// NewFactory returns a factory seeded from SPM_TEST_SEED. One factory belongs
// to one test (or subtest); it registers automatic cleanup with t.Cleanup.
func NewFactory(t *testing.T) *Factory {
	t.Helper()
	seed := defaultFactorySeed
	if raw := strings.TrimSpace(os.Getenv("SPM_TEST_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		require.NoErrorf(t, err, "SPM_TEST_SEED must be an integer, got %q", raw)
		seed = parsed
	}
	return newFactory(t, seed)
}

func newFactory(t *testing.T, seed int64) *Factory {
	t.Helper()
	skipIfNoStack(t)

	runID := strings.TrimSpace(os.Getenv("SPM_TEST_RUN_ID"))
	if runID == "" {
		runID = strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	instance := factoryInstanceSeq.Add(1)
	namespace := shortDigest(fmt.Sprintf("%s|%s|%d|%d", runID, t.Name(), seed, instance), 12)

	f := &Factory{
		t:          t,
		seed:       seed,
		runID:      runID,
		namespace:  namespace,
		adminToken: sharedAdminToken(t),
		content:    contentForSeed(seed),
	}
	t.Cleanup(f.cleanup)
	return f
}

// Seed returns the numeric seed used for generated content.
func (f *Factory) Seed() int64 { return f.seed }

// RunID returns the identifier namespace for this run.
func (f *Factory) RunID() string { return f.runID }

// Content returns the deterministic content generated from the seed.
func (f *Factory) Content() seedContent { return f.content }

// NewProject creates one isolated project and returns its ID and name.
func (f *Factory) NewProject(t *testing.T, label string) (string, string) {
	t.Helper()
	return f.createProjectAs(t, f.adminToken, label)
}

// createProjectAs creates a project with the supplied token. The creator
// becomes the project owner, so scenarios use the owner fixture's token to
// avoid demoting the shared admin and invalidating its break-glass session.
func (f *Factory) createProjectAs(t *testing.T, token, label string) (string, string) {
	t.Helper()
	f.mu.Lock()
	f.nameSeq++
	seq := f.nameSeq
	f.mu.Unlock()

	name := fmt.Sprintf("%s %s %s %s %02d", factoryNamePrefix, sanitizeLabel(label),
		f.content.Codename, f.namespace, seq)
	projectID := createProject(t, token, name)
	f.trackProject(projectID, name)
	return projectID, name
}

// NewUser creates one synthetic account. It does not add project membership.
func (f *Factory) NewUser(t *testing.T, label, globalRole string) *FactoryUser {
	t.Helper()
	f.mu.Lock()
	f.userSeq++
	seq := f.userSeq
	f.mu.Unlock()

	username := fmt.Sprintf("%s-%s-%02d-%s", factoryUserPrefix, f.namespace, seq, sanitizeLabel(label))
	userID := createTestUserWithRole(t, f.adminToken, username, testUserPassword, globalRole)
	f.trackUser(userID)
	return &FactoryUser{
		ID:         userID,
		Username:   username,
		Email:      username + "@" + factoryEmailDomain,
		Password:   testUserPassword,
		GlobalRole: globalRole,
	}
}

// AddMember adds a user to a project and records the invalidation boundary.
// ProjectRole tracks the primary scenario project; a user can belong to more
// than one project, so a later membership does not overwrite it.
func (f *Factory) AddMember(t *testing.T, projectID string, user *FactoryUser, role string) {
	t.Helper()
	addProjectMember(t, f.adminToken, projectID, user.ID, role)
	if user.ProjectRole == "" {
		user.ProjectRole = role
	}
	f.mu.Lock()
	f.lastMemberChange = time.Now()
	f.mu.Unlock()
}

// NewScenario creates a project, every role fixture and one artifact of each
// supported type. The whole graph is created through the real HTTP API; builds
// and deployments arrive through signed repository webhooks.
func (f *Factory) NewScenario(t *testing.T) *Scenario {
	t.Helper()

	s := &Scenario{Factory: f, AdminToken: f.adminToken, Users: map[string]*FactoryUser{}}

	// The owner fixture creates the project so the shared admin stays outside
	// the membership table. Adding an owner demotes the previous owner and
	// invalidates their tokens, which must not happen to the shared admin.
	owner := f.NewUser(t, "owner", "member")
	owner.scenario = s
	owner.ProjectRole = "owner"
	s.Users["owner"] = owner
	ownerToken := loginSession(t, owner.Username, owner.Password).Token
	s.ProjectID, s.ProjectName = f.createProjectAs(t, ownerToken, "scenario")

	specs := []struct {
		key         string
		projectRole string
		globalRole  string
	}{
		{"maintainer", "maintainer", "member"},
		{"developer", "developer", "member"},
		{"tester", "tester", "member"},
		{"viewer", "viewer", "member"},
		{"global-viewer", "viewer", "viewer"},
	}
	for _, spec := range specs {
		user := f.NewUser(t, spec.key, spec.globalRole)
		user.scenario = s
		f.AddMember(t, s.ProjectID, user, spec.projectRole)
		s.Users[spec.key] = user
	}

	// Planning graph.
	s.PRDID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/prds", f.adminToken, map[string]any{
		"title":   f.content.PRDTitle,
		"summary": f.content.PRDSummary,
		"content": f.content.PRDContent,
		"status":  "draft",
	})
	s.EpicID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/epics", f.adminToken, map[string]any{
		"prd_id":      s.PRDID,
		"title":       f.content.EpicTitle,
		"description": f.content.EpicDescription,
		"priority":    "high",
	})
	s.FeatureID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/features", f.adminToken, map[string]any{
		"epic_id":             s.EpicID,
		"title":               f.content.FeatureTitle,
		"acceptance_criteria": f.content.FeatureCriteria,
		"priority":            "high",
	})
	s.SprintID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/sprints", f.adminToken, map[string]any{
		"name":       f.content.SprintName,
		"goal":       f.content.SprintGoal,
		"start_date": "2026-01-05",
		"end_date":   "2026-01-16",
		"capacity":   40,
	})
	s.ReleaseID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/releases", f.adminToken, map[string]any{
		"name":       f.content.ReleaseName,
		"version":    f.content.ReleaseVersion,
		"status":     "planned",
		"planned_at": "2026-02-01",
		"notes":      "Synthetic QAT-08 release",
	})
	s.StoryID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/work-items", f.adminToken, map[string]any{
		"type":            "story",
		"title":           f.content.StoryTitle,
		"feature_id":      s.FeatureID,
		"sprint_id":       s.SprintID,
		"release_id":      s.ReleaseID,
		"assignee_id":     s.Users["developer"].ID,
		"estimate_points": 3,
	})
	s.BugID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/work-items", f.adminToken, map[string]any{
		"type":        "bug",
		"title":       f.content.BugTitle,
		"feature_id":  s.FeatureID,
		"severity":    "major",
		"reporter_id": s.Users["tester"].ID,
	})

	// Delivery target and code graph. A generic provider keeps branch and pull
	// request creation independent of the optional Gitea container while still
	// exercising the real traceability validation.
	s.EnvironmentID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/environments", f.adminToken, map[string]any{
		"name": "qat08-" + f.namespace,
		"type": "custom",
		"url":  "https://staging.example.com",
	})
	s.RepositoryName = fmt.Sprintf("%s-%s", factoryUserPrefix, f.namespace)
	repoPayload := f.createdPayload(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/repositories", f.adminToken, map[string]any{
		"provider":       "generic",
		"name":           s.RepositoryName,
		"url":            "https://git.example.com/qat08/" + s.RepositoryName,
		"default_branch": "main",
	})
	s.RepositoryID = payloadID(t, repoPayload)
	s.WebhookToken = payloadString(t, repoPayload, "webhook_token")
	require.NotEmpty(t, s.WebhookToken)

	s.BranchID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/branches", f.adminToken, map[string]any{
		"repository_id":   s.RepositoryID,
		"work_item_id":    s.StoryID,
		"name":            "feature/" + s.StoryID,
		"head_commit_sha": f.content.CommitSHA,
	})
	s.PullRequestID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/pull-requests", f.adminToken, map[string]any{
		"repository_id":    s.RepositoryID,
		"work_item_id":     s.StoryID,
		"number":           1,
		"title":            f.content.PullRequestTitle,
		"description":      "Synthetic QAT-08 pull request",
		"source_branch_id": s.BranchID,
		"target_branch":    "main",
		"author":           "qat08",
		"status":           "open",
		"review_status":    "pending",
	})

	// Test graph.
	s.TestPlanID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/test-plans", f.adminToken, map[string]any{
		"name":       f.content.PlanName,
		"status":     "active",
		"owner_id":   s.Users["tester"].ID,
		"start_date": "2026-01-05",
		"end_date":   "2026-01-16",
	})
	suitePayload := f.createdPayload(t, http.MethodPost,
		"/api/v1/projects/"+s.ProjectID+"/test-plans/"+s.TestPlanID+"/suites", f.adminToken, map[string]any{
			"name":        f.content.SuiteName,
			"assignee_id": s.Users["tester"].ID,
		})
	s.TestSuiteID = payloadID(t, suitePayload)
	suiteRevision := payloadInt(t, suitePayload, "revision")
	s.TestCaseID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/test-cases", f.adminToken, map[string]any{
		"feature_id":  s.FeatureID,
		"title":       f.content.CaseTitle,
		"description": "Synthetic QAT-08 case",
		"type":        "manual",
		"priority":    "high",
		"status":      "ready",
		"owner_id":    s.Users["tester"].ID,
		"tags":        []string{"qat08", f.content.Codename},
		"steps":       f.content.CaseSteps,
	})
	f.call(t, http.MethodPost,
		"/api/v1/projects/"+s.ProjectID+"/test-plans/"+s.TestPlanID+"/suites/"+s.TestSuiteID+"/cases",
		f.adminToken, map[string]any{
			"test_case_ids":    []string{s.TestCaseID},
			"expected_version": suiteRevision,
		}, http.StatusOK)

	// Build through the real CI webhook. The repository token is the authority
	// and the payload is deliberately synthetic.
	buildResponse := f.webhook(t, "/api/v1/webhooks/ci/generic", s.WebhookToken, map[string]any{
		"repository": map[string]string{"name": s.RepositoryName},
		"build": map[string]any{
			"id":         f.content.BuildExternalID,
			"status":     "success",
			"commit_sha": f.content.CommitSHA,
			"branch":     "main",
			"number":     f.content.BuildNumber,
			"html_url":   "https://ci.example.com/builds/" + f.content.BuildNumber,
		},
	})
	s.BuildID = payloadString(t, buildResponse, "build_id")
	require.NotEmpty(t, s.BuildID)

	s.TestRunID = f.createdID(t, http.MethodPost, "/api/v1/projects/"+s.ProjectID+"/test-runs", f.adminToken, map[string]any{
		"name":           f.content.TestRunName,
		"status":         "in_progress",
		"environment_id": s.EnvironmentID,
		"release_id":     s.ReleaseID,
		"sprint_id":      s.SprintID,
		"build_id":       s.BuildID,
		"plan_id":        s.TestPlanID,
		"suite_id":       s.TestSuiteID,
		"test_case_ids":  []string{s.TestCaseID},
	})

	// Deployment through the real CD webhook.
	deploymentResponse := f.webhook(t, "/api/v1/webhooks/cd/generic", s.WebhookToken, map[string]any{
		"repository":    map[string]string{"name": s.RepositoryName},
		"environment":   "qat08-" + f.namespace,
		"sync_status":   "Synced",
		"health_status": "Healthy",
		"revision":      f.content.DeploymentRevision,
		"commit_sha":    f.content.CommitSHA,
	})
	s.DeploymentID = payloadString(t, deploymentResponse, "deployment_id")
	require.NotEmpty(t, s.DeploymentID)

	// A global viewer must stay read-only even when the project role is owner.
	// The platform permits one owner per project, so this fixture owns a second
	// project instead of displacing the main scenario owner.
	s.GlobalViewerProjectID, _ = f.createProjectAs(t, ownerToken, "global-viewer")
	f.AddMember(t, s.GlobalViewerProjectID, s.Users["global-viewer"], "owner")

	return s
}

// Login signs in as one scenario role and caches the token. Membership changes
// invalidate tokens until the next whole second, so the first login waits out
// the recorded invalidation boundary.
func (s *Scenario) Login(t *testing.T, role string) string {
	t.Helper()
	user, ok := s.Users[role]
	require.Truef(t, ok, "scenario has no role %q", role)

	user.mu.Lock()
	defer user.mu.Unlock()
	if user.token != "" {
		return user.token
	}
	s.Factory.awaitMembershipSettled()
	user.token = loginSession(t, user.Username, user.Password).Token
	return user.token
}

// Login signs in one factory user and caches the token.
func (u *FactoryUser) Login(t *testing.T) string {
	t.Helper()
	require.NotNil(t, u.scenario, "user is not attached to a scenario")
	return u.scenario.Login(t, scenarioRoleKey(u))
}

func scenarioRoleKey(u *FactoryUser) string {
	for key, candidate := range u.scenario.Users {
		if candidate == u {
			return key
		}
	}
	return ""
}

func (f *Factory) awaitMembershipSettled() {
	f.mu.Lock()
	changed := f.lastMemberChange
	f.mu.Unlock()
	if changed.IsZero() {
		return
	}
	if wait := invalidationWait - time.Since(changed); wait > 0 {
		time.Sleep(wait)
	}
}

func (f *Factory) trackProject(id, name string) {
	f.mu.Lock()
	f.projectIDs = append(f.projectIDs, id)
	f.mu.Unlock()
	_ = name
}

func (f *Factory) trackUser(id string) {
	f.mu.Lock()
	f.userIDs = append(f.userIDs, id)
	f.mu.Unlock()
}

// CleanupNow runs the registered cleanup immediately. It is safe to call more
// than once; the test cleanup becomes a no-op afterwards.
func (f *Factory) CleanupNow() { f.cleanup() }

func (f *Factory) cleanup() {
	f.mu.Lock()
	if f.cleaned {
		f.mu.Unlock()
		return
	}
	f.cleaned = true
	projects := append([]string(nil), f.projectIDs...)
	users := append([]string(nil), f.userIDs...)
	f.mu.Unlock()

	if len(projects) == 0 && len(users) == 0 {
		return
	}
	if os.Getenv("SPM_TEST_KEEP_DATA") == "1" {
		f.t.Logf("QAT-08 factory: SPM_TEST_KEEP_DATA=1, keeping %d projects and %d users", len(projects), len(users))
		return
	}
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		f.t.Logf("QAT-08 factory: DATABASE_URL is empty, skipping cleanup")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		f.t.Logf("QAT-08 factory: cleanup skipped, cannot open the database: %v", err)
		return
	}
	defer pool.Close()

	// Delete projects first (their child rows cascade) and then the synthetic
	// users. Every delete is limited to recorded IDs and re-checked prefixes.
	if len(projects) > 0 {
		allowed := f.allowedProjectIDs(ctx, pool, projects)
		if len(allowed) > 0 {
			if _, err := pool.Exec(ctx, `DELETE FROM projects WHERE id::text = ANY($1::text[])`, allowed); err != nil {
				f.t.Logf("QAT-08 factory: project cleanup failed: %v", err)
			}
		}
	}
	if len(users) > 0 {
		allowed := f.allowedUserIDs(ctx, pool, users)
		if len(allowed) > 0 {
			if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id::text = ANY($1::text[])`, allowed); err != nil {
				f.t.Logf("QAT-08 factory: user cleanup failed: %v", err)
			}
		}
	}
}

func (f *Factory) allowedProjectIDs(ctx context.Context, pool *pgxpool.Pool, ids []string) []string {
	rows, err := pool.Query(ctx, `SELECT id::text, name FROM projects WHERE id::text = ANY($1::text[])`, ids)
	if err != nil {
		f.t.Logf("QAT-08 factory: project safety check failed: %v", err)
		return nil
	}
	defer rows.Close()

	allowed := make([]string, 0, len(ids))
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			f.t.Logf("QAT-08 factory: project safety scan failed: %v", err)
			return nil
		}
		if strings.HasPrefix(name, factoryNamePrefix+" ") && strings.Contains(name, f.namespace) {
			allowed = append(allowed, id)
			continue
		}
		f.t.Logf("QAT-08 factory: refusing to delete project %s (%q) outside this factory namespace", id, name)
	}
	if err := rows.Err(); err != nil {
		f.t.Logf("QAT-08 factory: project safety iteration failed: %v", err)
		return nil
	}
	return allowed
}

func (f *Factory) allowedUserIDs(ctx context.Context, pool *pgxpool.Pool, ids []string) []string {
	rows, err := pool.Query(ctx, `SELECT id::text, username FROM users WHERE id::text = ANY($1::text[])`, ids)
	if err != nil {
		f.t.Logf("QAT-08 factory: user safety check failed: %v", err)
		return nil
	}
	defer rows.Close()

	prefix := factoryUserPrefix + "-" + f.namespace + "-"
	allowed := make([]string, 0, len(ids))
	for rows.Next() {
		var id, username string
		if err := rows.Scan(&id, &username); err != nil {
			f.t.Logf("QAT-08 factory: user safety scan failed: %v", err)
			return nil
		}
		if strings.HasPrefix(username, prefix) {
			allowed = append(allowed, id)
			continue
		}
		f.t.Logf("QAT-08 factory: refusing to delete user %s (%q) outside this factory namespace", id, username)
	}
	if err := rows.Err(); err != nil {
		f.t.Logf("QAT-08 factory: user safety iteration failed: %v", err)
		return nil
	}
	return allowed
}

// ProjectExists reports whether a project row still exists. Tests use it to
// prove cleanup without another login.
func (f *Factory) ProjectExists(t *testing.T, id string) bool {
	t.Helper()
	return f.rowExists(t, `SELECT EXISTS (SELECT 1 FROM projects WHERE id::text=$1)`, id)
}

// UserExists reports whether a user row still exists.
func (f *Factory) UserExists(t *testing.T, id string) bool {
	t.Helper()
	return f.rowExists(t, `SELECT EXISTS (SELECT 1 FROM users WHERE id::text=$1)`, id)
}

func (f *Factory) rowExists(t *testing.T, query, id string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	defer pool.Close()

	var exists bool
	require.NoError(t, pool.QueryRow(ctx, query, id).Scan(&exists))
	return exists
}

func (f *Factory) call(t *testing.T, method, path, token string, body any, want int) []byte {
	t.Helper()
	resp := do(t, method, path, token, body)
	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equalf(t, want, resp.StatusCode, "%s %s returned %d: %s", method, path, resp.StatusCode, payload)
	return payload
}

func (f *Factory) createdPayload(t *testing.T, method, path, token string, body any) []byte {
	t.Helper()
	return f.call(t, method, path, token, body, http.StatusCreated)
}

func (f *Factory) createdID(t *testing.T, method, path, token string, body any) string {
	t.Helper()
	return payloadID(t, f.createdPayload(t, method, path, token, body))
}

func (f *Factory) webhook(t *testing.T, path, token string, payload map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	resp := postRaw(t, path, body, map[string]string{"X-SPM-Webhook-Token": token})
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "POST %s returned %d: %s", path, resp.StatusCode, out)
	return out
}

func payloadID(t *testing.T, payload []byte) string {
	t.Helper()
	var result struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(payload, &result))
	require.NotEmpty(t, result.ID)
	return result.ID
}

func payloadString(t *testing.T, payload []byte, key string) string {
	t.Helper()
	var result map[string]any
	require.NoError(t, json.Unmarshal(payload, &result))
	value, _ := result[key].(string)
	return value
}

func payloadInt(t *testing.T, payload []byte, key string) int64 {
	t.Helper()
	var result map[string]any
	require.NoError(t, json.Unmarshal(payload, &result))
	value, ok := result[key].(float64)
	require.Truef(t, ok, "payload is missing numeric %q: %s", key, payload)
	return int64(value)
}

// createTestUserWithRole is the role-aware variant of createTestUser.
func createTestUserWithRole(t *testing.T, adminToken, username, password, role string) string {
	t.Helper()
	resp := do(t, http.MethodPost, "/api/v1/admin/users", adminToken, map[string]string{
		"username":     username,
		"email":        username + "@" + factoryEmailDomain,
		"display_name": username,
		"role":         role,
		"password":     password,
	})
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	require.NotEmpty(t, created.ID)
	return created.ID
}

func sanitizeLabel(label string) string {
	slug := strings.ToLower(strings.TrimSpace(label))
	slug = strings.ReplaceAll(slug, "_", "-")
	slug = strings.ReplaceAll(slug, " ", "-")
	slug = nonSlugCharacters.ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		return "data"
	}
	return slug
}

func shortDigest(value string, length int) string {
	sum := sha256.Sum256([]byte(value))
	encoded := hex.EncodeToString(sum[:])
	if length > len(encoded) {
		length = len(encoded)
	}
	return encoded[:length]
}

// seedContent is the deterministic content generated from a numeric seed.
type seedContent struct {
	Codename string

	PRDTitle         string
	PRDSummary       string
	PRDContent       string
	EpicTitle        string
	EpicDescription  string
	FeatureTitle     string
	FeatureCriteria  string
	StoryTitle       string
	BugTitle         string
	SprintName       string
	SprintGoal       string
	ReleaseName      string
	ReleaseVersion   string
	PullRequestTitle string
	PlanName         string
	SuiteName        string
	CaseTitle        string
	CaseSteps        []map[string]string
	TestRunName      string

	CommitSHA          string
	BuildExternalID    string
	BuildNumber        string
	DeploymentRevision string
}

type seedGen struct {
	seed int64
}

func (g seedGen) digest(label string) []byte {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s", g.seed, label)))
	return sum[:]
}

func (g seedGen) pick(label string, options []string) string {
	return options[int(g.digest(label)[0])%len(options)]
}

func (g seedGen) hex(label string, length int) string {
	return hex.EncodeToString(g.digest(label))[:length]
}

func contentForSeed(seed int64) seedContent {
	g := seedGen{seed: seed}
	codenames := []string{
		"aurora", "meridian", "harbor", "lantern", "summit", "willow",
		"quartz", "ember", "cobalt", "meadow", "orbit", "cedar",
	}
	verbs := []string{"verify", "capture", "publish", "reconcile", "prepare", "deliver"}
	objects := []string{"workspace", "release board", "traceability view", "test run", "deployment panel", "audit trail"}
	priorities := []string{"low", "medium", "high"}

	codename := g.pick("codename", codenames)
	verb := g.pick("verb", verbs)
	object := g.pick("object", objects)
	priority := g.pick("priority", priorities)

	steps := []map[string]string{
		{
			"action":          "Open the " + object,
			"expected_result": "The " + object + " renders without errors",
		},
		{
			"action":          "Run the seeded " + verb + " flow",
			"expected_result": "The flow completes with a deterministic result",
		},
	}

	return seedContent{
		Codename: codename,

		PRDTitle:         fmt.Sprintf("PRD %s: %s the %s", codename, strings.Title(verb), object), //nolint:staticcheck
		PRDSummary:       fmt.Sprintf("Synthetic requirements for the %s %s workflow", codename, object),
		PRDContent:       fmt.Sprintf("Seed %d drives the %s scenario; no customer data is present.", seed, codename),
		EpicTitle:        fmt.Sprintf("Epic %s: %s the %s", codename, strings.Title(verb), object), //nolint:staticcheck
		EpicDescription:  fmt.Sprintf("Synthetic epic for the %s %s workflow", codename, object),
		FeatureTitle:     fmt.Sprintf("Feature %s: %s the %s", codename, strings.Title(verb), object), //nolint:staticcheck
		FeatureCriteria:  fmt.Sprintf("Given the seeded %s data, the %s completes", codename, object),
		StoryTitle:       fmt.Sprintf("Story %s: %s the %s", codename, strings.Title(verb), object), //nolint:staticcheck
		BugTitle:         fmt.Sprintf("Bug %s: the %s rejects seeded %s data", codename, object, priority),
		SprintName:       fmt.Sprintf("Sprint %s %s", codename, g.hex("sprint", 4)),
		SprintGoal:       fmt.Sprintf("Deliver the seeded %s %s", codename, object),
		ReleaseName:      fmt.Sprintf("Release %s %s", codename, g.hex("release", 4)),
		ReleaseVersion:   fmt.Sprintf("1.%d.%d", int(g.digest("major")[0])%10, int(g.digest("minor")[0])%10),
		PullRequestTitle: fmt.Sprintf("PR %s: %s the %s", codename, verb, object),
		PlanName:         fmt.Sprintf("Plan %s %s", codename, g.hex("plan", 4)),
		SuiteName:        fmt.Sprintf("Suite %s %s", codename, g.hex("suite", 4)),
		CaseTitle:        fmt.Sprintf("Case %s: %s the %s", codename, verb, object),
		CaseSteps:        steps,
		TestRunName:      fmt.Sprintf("Run %s %s", codename, g.hex("run", 4)),

		CommitSHA:          g.hex("commit", 40),
		BuildExternalID:    "qat08-build-" + g.hex("build", 8),
		BuildNumber:        strconv.Itoa(int(g.digest("build-number")[0])%90 + 10),
		DeploymentRevision: g.hex("deploy", 40),
	}
}
