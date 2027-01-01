//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/models"
	"spm-platform/api/internal/workspace"
)

func testAutomationRouter(t *testing.T, pool *pgxpool.Pool) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	handler := workspace.NewHandler(pool, nil)
	auditLogger := audit.NewLogger(pool)
	require.NoError(t, auditLogger.EnsurePartitions(context.Background(), 3))
	handler.SetAuditLogger(auditLogger)
	resolver := auth.PoolMembershipResolver{Pool: pool}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if raw := strings.TrimSpace(c.GetHeader("X-Test-User")); raw != "" {
			if id, parseErr := uuid.Parse(raw); parseErr == nil {
				c.Set(auth.ClaimsKey, &models.AuthClaims{UserID: id.String(), Role: "member"})
			}
		}
		c.Next()
	})
	router.POST("/api/v1/projects/:id/test-runs/import",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapTestWrite), handler.ImportTestRun)
	router.GET("/api/v1/projects/:id/test-coverage",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapProjectRead), handler.GetTestCoverage)
	router.PUT("/api/v1/projects/:id/features/:featureId/test-coverage-exception",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapTestWrite), handler.PutTestCoverageException)
	router.DELETE("/api/v1/projects/:id/features/:featureId/test-coverage-exception",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapTestWrite), handler.DeleteTestCoverageException)
	return router
}

func testAutomationRequest(t *testing.T, router http.Handler, method, path string, user uuid.UUID, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	request.Header.Set("X-Test-User", user.String())
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

type testImportResponse struct {
	ID             uuid.UUID `json:"id"`
	Duplicate      bool      `json:"duplicate"`
	Total          int       `json:"total"`
	Matched        int       `json:"matched"`
	Created        int       `json:"created"`
	Unmatched      int       `json:"unmatched"`
	RunStatus      string    `json:"run_status"`
	UnmatchedTests []struct {
		Suite         string `json:"suite"`
		Classname     string `json:"classname"`
		Name          string `json:"name"`
		AutomationRef string `json:"automation_ref"`
		Identity      string `json:"identity"`
		Status        string `json:"status"`
		Reason        string `json:"reason"`
	} `json:"unmatched_tests"`
}

func insertTestAutomationCase(t *testing.T, pool *pgxpool.Pool, projectID, featureID uuid.UUID, title, automationRef string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(), `
		INSERT INTO test_cases (project_id, feature_id, title, type, status, automation_ref)
		VALUES ($1,$2,$3,'automated','ready',$4) RETURNING id`,
		projectID, featureID, title, automationRef).Scan(&id))
	return id
}

func TestTestAutomationIngest_IdempotencyMatchingAndCoverage(t *testing.T) {
	skipIfNoStack(t)
	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("tst05-ingest-%d", time.Now().UnixNano())
	projectID, _ := deliveryProjectAndRepo(t, pool, repoName)
	envID := insertDeliveryEnvironment(t, pool, projectID, "Staging", "staging")
	testerID, _ := insertReviewUser(t, pool, "tester", "Tina Tester")
	governanceAddMember(t, pool, projectID, testerID, "tester")

	var epicID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO epics (project_id, title, status) VALUES ($1,'Checkout epic','in_progress') RETURNING id`,
		projectID).Scan(&epicID))
	var featureID, emptyFeatureID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO features (project_id, epic_id, title, status) VALUES ($1,$2,'Checkout coverage','in_progress')
		RETURNING id`, projectID, epicID).Scan(&featureID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO features (project_id, epic_id, title, status) VALUES ($1,$2,'Docs-only feature','in_progress')
		RETURNING id`, projectID, epicID).Scan(&emptyFeatureID))

	canonicalCase := insertTestAutomationCase(t, pool, projectID, featureID, "Canonical login", "api/auth/TestLogin/TestLogin")
	titleCase := insertTestAutomationCase(t, pool, projectID, featureID, "Title fallback case", "")
	legacyCase := insertTestAutomationCase(t, pool, projectID, featureID, "Legacy logout", "TestLegacy.TestLegacy")

	router := testAutomationRouter(t, pool)
	base := "/api/v1/projects/" + projectID.String()

	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites run_id="ci-run-1" commit="commit-c1">
  <testsuite name="api">
    <testsuite name="auth">
      <testcase classname="TestLogin" name="TestLogin" time="0.25" evidence_url="https://ci.example.test/ci-run-1/login.png" />
      <testcase classname="TestMissing" name="TestUnknown" time="0.1">
        <failure message="boom">trace</failure>
      </testcase>
    </testsuite>
    <testsuite name="fallback">
      <testcase classname="anything" name="Title fallback case" time="0.05" />
      <testcase classname="TestLegacy" name="TestLegacy" time="0.03" />
    </testsuite>
  </testsuite>
</testsuites>`

	importPath := base + "/test-runs/import?format=junit&environment_id=" + envID.String()
	resp := testAutomationRequest(t, router, http.MethodPost, importPath, testerID, "application/xml", junit)
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var first testImportResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &first))
	assert.False(t, first.Duplicate)
	assert.Equal(t, 4, first.Total)
	assert.Equal(t, 3, first.Matched)
	assert.Equal(t, 0, first.Created)
	assert.Equal(t, 1, first.Unmatched)
	assert.Equal(t, "completed", first.RunStatus)
	require.Len(t, first.UnmatchedTests, 1)
	assert.Equal(t, "api/auth", first.UnmatchedTests[0].Suite)
	assert.Equal(t, "TestMissing", first.UnmatchedTests[0].Classname)
	assert.Equal(t, "TestUnknown", first.UnmatchedTests[0].Name)
	assert.Equal(t, "api/auth/TestMissing/TestUnknown", first.UnmatchedTests[0].Identity)
	assert.Equal(t, "failed", first.UnmatchedTests[0].Status)

	var unmatchedRows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM test_import_unmatched WHERE test_run_id=$1`, first.ID).Scan(&unmatchedRows))
	assert.Equal(t, 1, unmatchedRows)

	// Replaying the same run ID returns the stored run and summary without
	// writing duplicate result or unmatched rows.
	resp = testAutomationRequest(t, router, http.MethodPost, importPath, testerID, "application/xml", junit)
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var replay testImportResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &replay))
	assert.True(t, replay.Duplicate)
	assert.Equal(t, first.ID, replay.ID)
	assert.Equal(t, 4, replay.Total)
	assert.Equal(t, 3, replay.Matched)
	assert.Equal(t, 1, replay.Unmatched)
	require.Len(t, replay.UnmatchedTests, 1)

	// Commit-only replay (no run ID) still finds the run imported with a run ID.
	commitOnlyJUnit := strings.Replace(junit, ` run_id="ci-run-1"`, "", 1)
	resp = testAutomationRequest(t, router, http.MethodPost, importPath, testerID, "application/xml", commitOnlyJUnit)
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var commitReplay testImportResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &commitReplay))
	assert.True(t, commitReplay.Duplicate)
	assert.Equal(t, first.ID, commitReplay.ID)

	// Commit-only import under a feature auto-creates the unmatched case.
	jsonPayload := map[string]any{
		"commit": "commit-c2",
		"results": []map[string]any{{
			"suite": "ci", "classname": "AutoTest", "name": "AutoTest",
			"status": "passed", "duration_ms": 12, "evidence_url": "/artifacts/auto.png",
		}},
	}
	rawPayload, err := json.Marshal(jsonPayload)
	require.NoError(t, err)
	jsonPath := base + "/test-runs/import?format=json&environment_id=" + envID.String() + "&feature_id=" + featureID.String()
	resp = testAutomationRequest(t, router, http.MethodPost, jsonPath, testerID, "application/json", string(rawPayload))
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var autoImport testImportResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &autoImport))
	assert.False(t, autoImport.Duplicate)
	assert.Equal(t, 1, autoImport.Total)
	assert.Equal(t, 0, autoImport.Matched)
	assert.Equal(t, 1, autoImport.Created)
	assert.Equal(t, 0, autoImport.Unmatched)

	// Replaying with a run ID and the same commit resolves the commit-only run
	// instead of importing the payload twice.
	replayWithRunID := base + "/test-runs/import?format=json&environment_id=" + envID.String() +
		"&feature_id=" + featureID.String() + "&run_id=ci-run-2&commit=commit-c2"
	resp = testAutomationRequest(t, router, http.MethodPost, replayWithRunID, testerID, "application/json", string(rawPayload))
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var autoReplay testImportResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &autoReplay))
	assert.True(t, autoReplay.Duplicate)
	assert.Equal(t, autoImport.ID, autoReplay.ID)

	var runCount, resultCount, caseCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM test_runs WHERE project_id=$1`, projectID).Scan(&runCount))
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM test_results r JOIN test_runs tr ON tr.id=r.test_run_id WHERE tr.project_id=$1`, projectID).Scan(&resultCount))
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM test_cases WHERE project_id=$1`, projectID).Scan(&caseCount))
	assert.Equal(t, 2, runCount)
	assert.Equal(t, 4, resultCount)
	assert.Equal(t, 4, caseCount)

	// All four cases under the main feature have passing latest results, with
	// exact run/result links in the coverage evidence.
	coveragePath := base + "/test-coverage?flaky_window_runs=5"
	resp = testAutomationRequest(t, router, http.MethodGet, coveragePath, testerID, "", "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var coverage workspace.TestCoverageResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &coverage))
	assert.Equal(t, 5, coverage.FlakyWindowRuns)
	assert.Equal(t, 2, coverage.Summary.Total)
	assert.Equal(t, 1, coverage.Summary.Covered)
	assert.Equal(t, 1, coverage.Summary.Gap)
	require.Len(t, coverage.Gaps, 1)
	assert.Equal(t, emptyFeatureID, coverage.Gaps[0].FeatureID)
	assert.Nil(t, coverage.Gaps[0].TestCaseID)

	rows := map[uuid.UUID]workspace.TestCoverageFeature{}
	for _, row := range coverage.Features {
		rows[row.FeatureID] = row
	}
	mainRow := rows[featureID]
	assert.Equal(t, workspace.CoverageCovered, mainRow.Status)
	assert.Equal(t, 4, mainRow.TotalCases)
	assert.Equal(t, 4, mainRow.PassedCases)
	require.Len(t, mainRow.Evidence, 4)
	evidenceCases := map[uuid.UUID]bool{}
	for _, evidence := range mainRow.Evidence {
		evidenceCases[evidence.TestCaseID] = true
		assert.Equal(t, workspace.TestPassed, evidence.Status)
		require.NotNil(t, evidence.TestRunID)
		require.NotNil(t, evidence.TestResultID)
		assert.Contains(t, evidence.InternalURL, "tab=tests")
		assert.Contains(t, evidence.InternalURL, "run="+evidence.TestRunID.String())
		assert.Contains(t, evidence.InternalURL, "result="+evidence.TestResultID.String())
		assert.Contains(t, evidence.InternalURL, "case="+evidence.TestCaseID.String())
	}
	assert.Len(t, evidenceCases, 4)
	assert.True(t, evidenceCases[canonicalCase])
	assert.True(t, evidenceCases[titleCase])
	assert.True(t, evidenceCases[legacyCase])

	// Coverage exceptions mark a feature not_applicable and suppress its gap.
	exceptionPath := base + "/features/" + emptyFeatureID.String() + "/test-coverage-exception"
	resp = testAutomationRequest(t, router, http.MethodPut, exceptionPath, testerID, "application/json", `{"reason":"Documentation-only feature"}`)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var exception workspace.TestCoverageException
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &exception))
	assert.Equal(t, emptyFeatureID, exception.FeatureID)
	assert.Equal(t, "Documentation-only feature", exception.Reason)

	resp = testAutomationRequest(t, router, http.MethodGet, base+"/test-coverage", testerID, "", "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &coverage))
	assert.Equal(t, workspace.CoverageNotApplicable, func() string {
		for _, row := range coverage.Features {
			if row.FeatureID == emptyFeatureID {
				return row.Status
			}
		}
		return ""
	}())
	assert.Equal(t, 1, coverage.Summary.NotApplicable)
	assert.Equal(t, 0, coverage.Summary.Gap)
	assert.Empty(t, coverage.Gaps)

	assert.Equal(t, 1, governanceAuditCount(t, pool, projectID, "test.coverage_exception.set", "success"))

	resp = testAutomationRequest(t, router, http.MethodDelete, exceptionPath, testerID, "", "")
	require.Equal(t, http.StatusNoContent, resp.Code, resp.Body.String())
	resp = testAutomationRequest(t, router, http.MethodGet, base+"/test-coverage", testerID, "", "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &coverage))
	assert.Equal(t, 1, coverage.Summary.Gap)
	assert.Len(t, coverage.Gaps, 1)

	// Invalid window overrides are rejected before computing coverage.
	resp = testAutomationRequest(t, router, http.MethodGet, base+"/test-coverage?flaky_window_runs=1", testerID, "", "")
	assert.Equal(t, http.StatusBadRequest, resp.Code)
}

func TestTestAutomationIngest_FlakyHistoryOverWindow(t *testing.T) {
	skipIfNoStack(t)
	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("tst05-flaky-%d", time.Now().UnixNano())
	projectID, _ := deliveryProjectAndRepo(t, pool, repoName)
	envID := insertDeliveryEnvironment(t, pool, projectID, "CI", "staging")
	testerID, _ := insertReviewUser(t, pool, "flaky", "Fay Flaky")
	governanceAddMember(t, pool, projectID, testerID, "tester")

	var epicID, featureID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO epics (project_id, title) VALUES ($1,'Epic') RETURNING id`, projectID).Scan(&epicID))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO features (project_id, epic_id, title) VALUES ($1,$2,'Flaky feature') RETURNING id`, projectID, epicID).Scan(&featureID))
	caseID := insertTestAutomationCase(t, pool, projectID, featureID, "Flaky checkout", "suite/flaky")

	router := testAutomationRouter(t, pool)
	base := "/api/v1/projects/" + projectID.String()

	importStatus := func(runID, commit, status string) testImportResponse {
		payload := map[string]any{
			"run_id": runID, "commit": commit,
			"results": []map[string]any{{
				"test_case_id": caseID.String(), "status": status, "evidence_url": "/artifacts/" + runID + ".log",
			}},
		}
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		path := base + "/test-runs/import?format=json&environment_id=" + envID.String()
		resp := testAutomationRequest(t, router, http.MethodPost, path, testerID, "application/json", string(raw))
		require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
		var result testImportResponse
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
		return result
	}

	importStatus("flaky-1", "flaky-c1", "failed")
	importStatus("flaky-2", "flaky-c2", "failed")
	importStatus("flaky-3", "flaky-c3", "passed")
	importStatus("flaky-4", "flaky-c4", "passed")

	resp := testAutomationRequest(t, router, http.MethodGet, base+"/test-coverage?flaky_window_runs=4", testerID, "", "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var narrow workspace.TestCoverageResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &narrow))
	// The latest four pass/fail executions are passed, passed, failed, failed.
	require.Len(t, narrow.FlakyTests, 1)
	detail := narrow.FlakyTests[0]
	assert.Equal(t, caseID, detail.TestCaseID)
	assert.Equal(t, 4, detail.WindowRuns)
	assert.Equal(t, 4, detail.SampleSize)
	assert.Equal(t, 2, detail.Passed)
	assert.Equal(t, 2, detail.Failed)
	assert.Len(t, detail.History, 4)

	resp = testAutomationRequest(t, router, http.MethodGet, base+"/test-coverage?flaky_window_runs=2", testerID, "", "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var narrowPass workspace.TestCoverageResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &narrowPass))
	// The latest two executions both passed, so a 2-run window is not flaky.
	assert.Empty(t, narrowPass.FlakyTests)

	// Without an override the project default window (10) is used and still
	// includes the two older failures.
	resp = testAutomationRequest(t, router, http.MethodGet, base+"/test-coverage", testerID, "", "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var defaultWindow workspace.TestCoverageResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &defaultWindow))
	assert.Equal(t, 10, defaultWindow.FlakyWindowRuns)
	require.Len(t, defaultWindow.FlakyTests, 1)
	assert.Equal(t, 10, defaultWindow.FlakyTests[0].WindowRuns)
	assert.Equal(t, 4, defaultWindow.FlakyTests[0].SampleSize)
}
