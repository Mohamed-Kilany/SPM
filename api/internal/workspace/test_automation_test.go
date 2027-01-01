package workspace

import (
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseJUnitFixtureMapsStatusesAndIdentity(t *testing.T) {
	body, err := os.ReadFile("testdata/junit-ci.xml")
	require.NoError(t, err)

	req, err := parseJUnit(body)
	require.NoError(t, err)

	assert.Equal(t, "ci-1001", req.RunID)
	assert.Equal(t, "abc123def456", req.Commit)
	require.Len(t, req.Results, 4)

	login := req.Results[0]
	assert.Equal(t, "api/auth", login.Suite)
	assert.Equal(t, "TestLogin", login.Classname)
	assert.Equal(t, "TestLogin", login.Name)
	assert.Equal(t, TestPassed, login.Status)
	assert.Equal(t, "https://ci.example.test/runs/ci-1001/TestLogin.png", login.EvidenceURL)
	require.NotNil(t, login.DurationMS)
	assert.Equal(t, 250, *login.DurationMS)

	logout := req.Results[1]
	assert.Equal(t, "api/auth", logout.Suite)
	assert.Equal(t, TestFailed, logout.Status)
	assert.Contains(t, logout.ActualResult, "logout timed out")
	assert.Contains(t, logout.ActualResult, "expected 204, got 500")

	profile := req.Results[2]
	assert.Equal(t, TestFailed, profile.Status)
	assert.Contains(t, profile.ActualResult, "connection reset")
	assert.Contains(t, profile.ActualResult, "database unavailable")

	health := req.Results[3]
	assert.Equal(t, "api/health", health.Suite)
	assert.Equal(t, TestSkipped, health.Status)
	assert.Equal(t, "no staging deployment", health.ActualResult)

	identity := deriveImportIdentity(login)
	assert.Equal(t, "api/auth/TestLogin/TestLogin", identity.canonical)
	assert.Equal(t, "TestLogin.TestLogin", identity.legacy)
}

func TestParseJUnitRejectsUnsupportedOrMalformedXML(t *testing.T) {
	if _, err := parseJUnit([]byte(`<report><testcase name="x" /></report>`)); err == nil {
		t.Fatal("unsupported root should fail")
	}
	if _, err := parseJUnit([]byte(`<testsuites><testsuite></testsuites>`)); err == nil {
		t.Fatal("malformed XML should fail")
	}
	if _, err := parseJUnit([]byte(`not xml`)); err == nil {
		t.Fatal("non-XML payload should fail")
	}
}

func TestParseJUnitSingleSuiteRoot(t *testing.T) {
	req, err := parseJUnit([]byte(`<testsuite name="unit" run_id="r1" commit="c1">
		<testcase classname="Suite" name="Case" time="1.234"><failure message="broken" /></testcase>
	</testsuite>`))
	require.NoError(t, err)
	assert.Equal(t, "r1", req.RunID)
	assert.Equal(t, "c1", req.Commit)
	require.Len(t, req.Results, 1)
	assert.Equal(t, "unit", req.Results[0].Suite)
	assert.Equal(t, TestFailed, req.Results[0].Status)
	require.NotNil(t, req.Results[0].DurationMS)
	assert.Equal(t, 1234, *req.Results[0].DurationMS)
}

func TestDeriveImportIdentityAndNormalization(t *testing.T) {
	identity := deriveImportIdentity(importResultInput{
		Suite: " checkout ", Classname: " tests.Payment ", Name: " pays ", AutomationRef: " ci/payment ",
	})
	assert.Equal(t, "checkout", identity.suite)
	assert.Equal(t, "tests.Payment", identity.classname)
	assert.Equal(t, "pays", identity.name)
	assert.Equal(t, "ci/payment", identity.ref)
	assert.Equal(t, "checkout/tests.Payment/pays", identity.canonical)
	assert.Equal(t, "tests.Payment.pays", identity.legacy)
	assert.Equal(t, "checkout/tests.Payment/pays", identity.display())

	empty := deriveImportIdentity(importResultInput{Title: "Only a title"})
	assert.Equal(t, "Only a title", empty.title)
	assert.Equal(t, "Only a title", empty.display())

	tests := map[string]string{
		"PASS": TestPassed, "succeeded": TestPassed, "failure": TestFailed,
		"error": TestFailed, "Blocked": TestBlocked, "pending": TestSkipped,
		"not run": TestNotRun, "unknown": "",
	}
	for raw, want := range tests {
		if got := normalizeImportStatus(raw); got != want {
			t.Errorf("normalizeImportStatus(%q) = %q, want %q", raw, got, want)
		}
	}

	for _, valid := range []string{"", "https://ci.example.test/log", "http://localhost:3000/x", "/artifacts/log.txt"} {
		if _, err := normalizeImportEvidenceURL(valid); err != nil {
			t.Errorf("valid evidence URL %q rejected: %v", valid, err)
		}
	}
	for _, invalid := range []string{"javascript:alert(1)", "//evil.example/x", "ftp://ci.example/x", "not a url"} {
		if _, err := normalizeImportEvidenceURL(invalid); err == nil {
			t.Errorf("invalid evidence URL %q accepted", invalid)
		}
	}
}

func TestImportIdempotencyKeyPrefersRunIDAndFallsBackToCommit(t *testing.T) {
	assert.Equal(t, "run:run-1", importIdempotencyKey(" run-1 ", "abc123"))
	assert.Equal(t, "run:run-1", importIdempotencyKey("run-1", ""))
	assert.Equal(t, "commit:abc123", importIdempotencyKey("", " abc123 "))
	assert.Equal(t, "", importIdempotencyKey("", "   "))
}

func TestBuildTestCoverageStatusesFormulaGapsAndExactEvidence(t *testing.T) {
	projectID := uuid.New()
	epicID := uuid.New()
	prdID := uuid.New()
	coveredID := uuid.New()
	partialID := uuid.New()
	emptyID := uuid.New()
	failedID := uuid.New()
	naID := uuid.New()

	coveredCase := uuid.New()
	partialPass := uuid.New()
	partialFail := uuid.New()
	failedCase := uuid.New()
	run1, run2, run3 := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	older := now.Add(-2 * time.Hour)

	w := Workspace{
		Project: Project{ID: projectID},
		PRDs:    []PRD{{ID: prdID, ProjectID: projectID, Title: "Checkout"}},
		Epics:   []Epic{{ID: epicID, ProjectID: projectID, PRDID: &prdID, Title: "Epic"}},
		Features: []Feature{
			{ID: coveredID, ProjectID: projectID, EpicID: epicID, Title: "Covered feature"},
			{ID: partialID, ProjectID: projectID, EpicID: epicID, Title: "Partial feature"},
			{ID: emptyID, ProjectID: projectID, EpicID: epicID, Title: "Empty feature"},
			{ID: failedID, ProjectID: projectID, EpicID: epicID, Title: "Failed feature"},
			{ID: naID, ProjectID: projectID, EpicID: epicID, Title: "Not applicable feature"},
		},
		TestCases: []TestCase{
			{ID: coveredCase, ProjectID: projectID, FeatureID: &coveredID, Title: "Covered case", AutomationRef: "suite/covered"},
			{ID: partialPass, ProjectID: projectID, FeatureID: &partialID, Title: "Passing case"},
			{ID: partialFail, ProjectID: projectID, FeatureID: &partialID, Title: "Failing case"},
			{ID: failedCase, ProjectID: projectID, FeatureID: &failedID, Title: "Broken case"},
		},
		TestRuns: []TestRun{
			{ID: run1, ProjectID: projectID, Name: "CI run 1"},
			{ID: run2, ProjectID: projectID, Name: "CI run 2"},
			{ID: run3, ProjectID: projectID, Name: "CI run 3"},
		},
		TestResults: []TestResult{
			// Covered case: older failure is superseded by latest pass.
			{ID: uuid.New(), TestRunID: run1, TestCaseID: coveredCase, Status: TestFailed, CompletedAt: &older, CreatedAt: older, UpdatedAt: older},
			{ID: uuid.New(), TestRunID: run2, TestCaseID: coveredCase, Status: TestPassed, CompletedAt: &now, CreatedAt: now, UpdatedAt: now, EvidenceURL: "https://ci.example/covered"},
			// Partial feature: one passing, one failing.
			{ID: uuid.New(), TestRunID: run2, TestCaseID: partialPass, Status: TestPassed, CompletedAt: &now, CreatedAt: now, UpdatedAt: now},
			{ID: uuid.New(), TestRunID: run2, TestCaseID: partialFail, Status: TestFailed, CompletedAt: &now, CreatedAt: now, UpdatedAt: now, EvidenceURL: "https://ci.example/partial-fail"},
			// Gap feature: linked case's latest result is blocked.
			{ID: uuid.New(), TestRunID: run3, TestCaseID: failedCase, Status: TestBlocked, CompletedAt: &now, CreatedAt: now, UpdatedAt: now},
		},
		TestCoverageExceptions: []TestCoverageException{
			{ID: uuid.New(), ProjectID: projectID, FeatureID: naID, Reason: "Documentation-only feature"},
		},
	}

	resp := buildTestCoverage(w, 10)
	assert.Equal(t, 5, resp.Summary.Total)
	assert.Equal(t, 1, resp.Summary.Covered)
	assert.Equal(t, 1, resp.Summary.Partial)
	assert.Equal(t, 2, resp.Summary.Gap)
	assert.Equal(t, 1, resp.Summary.NotApplicable)
	assert.Equal(t, 10, resp.FlakyWindowRuns)

	rows := map[uuid.UUID]TestCoverageFeature{}
	for _, row := range resp.Features {
		rows[row.FeatureID] = row
	}
	assert.Equal(t, CoverageCovered, rows[coveredID].Status)
	assert.Equal(t, CoveragePartial, rows[partialID].Status)
	assert.Equal(t, CoverageGap, rows[emptyID].Status)
	assert.Equal(t, CoverageGap, rows[failedID].Status)
	assert.Equal(t, CoverageNotApplicable, rows[naID].Status)
	require.NotNil(t, rows[naID].Exception)
	assert.Equal(t, "Documentation-only feature", rows[naID].Exception.Reason)
	assert.Equal(t, prdID, *rows[coveredID].PRDID)

	// Every linked case links to the exact latest run/result/case.
	require.Len(t, rows[coveredID].Evidence, 1)
	coveredEvidence := rows[coveredID].Evidence[0]
	require.NotNil(t, coveredEvidence.TestRunID)
	require.NotNil(t, coveredEvidence.TestResultID)
	assert.Equal(t, run2, *coveredEvidence.TestRunID)
	assert.Equal(t, "CI run 2", coveredEvidence.TestRunName)
	assert.Equal(t, TestPassed, coveredEvidence.Status)
	assert.Equal(t, "https://ci.example/covered", coveredEvidence.EvidenceURL)
	assert.Equal(t, "/projects/"+projectID.String()+"?tab=tests&run="+run2.String()+"&result="+coveredEvidence.TestResultID.String()+"&case="+coveredCase.String(), coveredEvidence.InternalURL)

	// The gap register excludes not-applicable features and emits a
	// feature-level gap when no cases exist plus case-level gaps with evidence.
	gapKeys := map[string]TestCoverageGap{}
	for _, gap := range resp.Gaps {
		key := gap.FeatureID.String()
		if gap.TestCaseID != nil {
			key = gap.TestCaseID.String()
		}
		gapKeys[key] = gap
	}
	assert.NotContains(t, gapKeys, naID.String())
	emptyGap := gapKeys[emptyID.String()]
	assert.Nil(t, emptyGap.TestCaseID)
	assert.Equal(t, TestNotRun, emptyGap.Status)
	assert.Equal(t, "No test cases linked to this feature", emptyGap.Reason)
	partialGap := gapKeys[partialFail.String()]
	require.NotNil(t, partialGap.TestCaseID)
	assert.Equal(t, TestFailed, partialGap.Status)
	assert.Equal(t, "https://ci.example/partial-fail", partialGap.EvidenceURL)
	assert.Contains(t, partialGap.InternalURL, "result=")
	blockedGap := gapKeys[failedCase.String()]
	assert.Equal(t, "Latest result is blocked", blockedGap.Reason)
}

func TestFlakyDetectionUsesWindowedPassFailHistory(t *testing.T) {
	projectID := uuid.New()
	caseID := uuid.New()
	featureID := uuid.New()
	runIDs := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	makeResult := func(runID uuid.UUID, status string, minutesAgo int) TestResult {
		at := base.Add(-time.Duration(minutesAgo) * time.Minute)
		return TestResult{
			ID: uuid.New(), TestRunID: runID, TestCaseID: caseID, Status: status,
			CompletedAt: &at, CreatedAt: at, UpdatedAt: at,
		}
	}

	w := Workspace{
		Project:   Project{ID: projectID},
		Features:  []Feature{{ID: featureID, ProjectID: projectID, Title: "Feature"}},
		TestCases: []TestCase{{ID: caseID, ProjectID: projectID, FeatureID: &featureID, Title: "Checkout retry"}},
		TestRuns: []TestRun{
			{ID: runIDs[0], ProjectID: projectID, Name: "Run 0"},
			{ID: runIDs[1], ProjectID: projectID, Name: "Run 1"},
			{ID: runIDs[2], ProjectID: projectID, Name: "Run 2"},
			{ID: runIDs[3], ProjectID: projectID, Name: "Run 3"},
		},
		TestResults: []TestResult{
			// Newest first: passed, passed, failed, skipped (ignored), failed.
			makeResult(runIDs[0], TestPassed, 1),
			makeResult(runIDs[1], TestPassed, 2),
			makeResult(runIDs[2], TestFailed, 3),
			makeResult(runIDs[3], TestSkipped, 4),
			makeResult(runIDs[0], TestFailed, 5),
		},
	}

	// Window of 2 only sees two passing executions, so the case is not flaky.
	assert.Empty(t, flakyTests(w, 2))

	// Window of 3 includes one failure and therefore classifies the case.
	flaky := flakyTests(w, 3)
	require.Len(t, flaky, 1)
	detail := flaky[0]
	assert.Equal(t, caseID, detail.TestCaseID)
	assert.Equal(t, "Checkout retry", detail.TestCaseTitle)
	assert.Equal(t, featureID, *detail.FeatureID)
	assert.Equal(t, 3, detail.WindowRuns)
	assert.Equal(t, 3, detail.SampleSize)
	assert.Equal(t, 2, detail.Passed)
	assert.Equal(t, 1, detail.Failed)
	require.Len(t, detail.History, 3)
	assert.Equal(t, TestPassed, detail.History[0].Status)
	assert.Equal(t, "Run 0", detail.History[0].TestRunName)
	assert.Contains(t, detail.History[0].InternalURL, "run="+runIDs[0].String())
	assert.Equal(t, TestFailed, detail.History[2].Status)
}

func TestFlakyWindowNormalizationAndMetrics(t *testing.T) {
	assert.Equal(t, 10, normalizeFlakyWindow(0))
	assert.Equal(t, 10, normalizeFlakyWindow(1))
	assert.Equal(t, 10, normalizeFlakyWindow(101))
	assert.Equal(t, 2, normalizeFlakyWindow(2))
	assert.Equal(t, 100, normalizeFlakyWindow(100))
	assert.Equal(t, 10, ProjectSettings{}.FlakyWindowRunsFor())
	assert.Equal(t, 25, ProjectSettings{FlakyWindowRuns: 25}.FlakyWindowRunsFor())

	w := completeWorkspace()
	w.Project.Settings.FlakyWindowRuns = 2
	caseID := w.TestCases[0].ID
	now := time.Now().UTC()
	w.TestResults = []TestResult{
		{ID: uuid.New(), TestRunID: uuid.New(), TestCaseID: caseID, Status: TestPassed, CompletedAt: &now, CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), TestRunID: uuid.New(), TestCaseID: caseID, Status: TestFailed, CompletedAt: timePtr(now.Add(-time.Minute)), CreatedAt: now, UpdatedAt: now},
	}
	assert.Equal(t, 1, computeMetrics(w).FlakyTestCount)
	w.Project.Settings.FlakyWindowRuns = 2
	w.TestResults = []TestResult{
		{ID: uuid.New(), TestRunID: uuid.New(), TestCaseID: caseID, Status: TestPassed, CompletedAt: &now, CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), TestRunID: uuid.New(), TestCaseID: caseID, Status: TestPassed, CompletedAt: timePtr(now.Add(-time.Minute)), CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), TestRunID: uuid.New(), TestCaseID: caseID, Status: TestFailed, CompletedAt: timePtr(now.Add(-2 * time.Minute)), CreatedAt: now, UpdatedAt: now},
	}
	assert.Equal(t, 0, computeMetrics(w).FlakyTestCount)
	w.Project.Settings.FlakyWindowRuns = 3
	assert.Equal(t, 1, computeMetrics(w).FlakyTestCount)
}

func timePtr(value time.Time) *time.Time { return &value }
