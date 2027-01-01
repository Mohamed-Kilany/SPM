package workspace

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	CoverageCovered       = "covered"
	CoveragePartial       = "partial"
	CoverageGap           = "gap"
	CoverageNotApplicable = "not_applicable"
)

// TestCoverageException records an explicit, audited reason why a feature is
// exempt from automated test coverage.
type TestCoverageException struct {
	ID        uuid.UUID  `json:"id"`
	ProjectID uuid.UUID  `json:"project_id"`
	FeatureID uuid.UUID  `json:"feature_id"`
	Reason    string     `json:"reason"`
	CreatedBy *uuid.UUID `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// TestCoverageEvidence links one linked test case (and its latest result) to
// the exact run/result so the matrix can open the executed evidence.
type TestCoverageEvidence struct {
	TestCaseID    uuid.UUID  `json:"test_case_id"`
	TestCaseTitle string     `json:"test_case_title"`
	AutomationRef string     `json:"automation_ref"`
	TestRunID     *uuid.UUID `json:"test_run_id"`
	TestRunName   string     `json:"test_run_name"`
	TestResultID  *uuid.UUID `json:"test_result_id"`
	Status        string     `json:"status"`
	CompletedAt   *time.Time `json:"completed_at"`
	EvidenceURL   string     `json:"evidence_url"`
	InternalURL   string     `json:"internal_url"`
}

// TestCoverageFeature is one row of the feature coverage matrix.
type TestCoverageFeature struct {
	FeatureID    uuid.UUID              `json:"feature_id"`
	FeatureTitle string                 `json:"feature_title"`
	EpicID       uuid.UUID              `json:"epic_id"`
	PRDID        *uuid.UUID             `json:"prd_id"`
	Status       string                 `json:"status"`
	Reason       string                 `json:"reason"`
	TotalCases   int                    `json:"total_cases"`
	PassedCases  int                    `json:"passed_cases"`
	FailedCases  int                    `json:"failed_cases"`
	NotRunCases  int                    `json:"not_run_cases"`
	Evidence     []TestCoverageEvidence `json:"evidence"`
	Exception    *TestCoverageException `json:"exception"`
}

// TestCoverageGap is one actionable coverage gap. A feature with no linked
// cases produces one feature-level gap; each non-passing linked case produces
// one case-level gap with the exact latest evidence when it exists.
type TestCoverageGap struct {
	FeatureID     uuid.UUID  `json:"feature_id"`
	FeatureTitle  string     `json:"feature_title"`
	TestCaseID    *uuid.UUID `json:"test_case_id"`
	TestCaseTitle string     `json:"test_case_title"`
	Status        string     `json:"status"`
	Reason        string     `json:"reason"`
	TestRunID     *uuid.UUID `json:"test_run_id"`
	TestResultID  *uuid.UUID `json:"test_result_id"`
	EvidenceURL   string     `json:"evidence_url"`
	InternalURL   string     `json:"internal_url"`
}

// FlakyHistoryEntry is one pass/fail execution inside the flaky window.
type FlakyHistoryEntry struct {
	TestRunID    uuid.UUID  `json:"test_run_id"`
	TestResultID uuid.UUID  `json:"test_result_id"`
	TestRunName  string     `json:"test_run_name"`
	Status       string     `json:"status"`
	CompletedAt  *time.Time `json:"completed_at"`
	EvidenceURL  string     `json:"evidence_url"`
	InternalURL  string     `json:"internal_url"`
}

// FlakyTestDetail explains why a case is classified as flaky and shows the
// bounded pass/fail history used for the decision.
type FlakyTestDetail struct {
	TestCaseID    uuid.UUID           `json:"test_case_id"`
	TestCaseTitle string              `json:"test_case_title"`
	FeatureID     *uuid.UUID          `json:"feature_id"`
	WindowRuns    int                 `json:"window_runs"`
	SampleSize    int                 `json:"sample_size"`
	Passed        int                 `json:"passed"`
	Failed        int                 `json:"failed"`
	History       []FlakyHistoryEntry `json:"history"`
}

// TestCoverageSummary is the status tally for the coverage matrix.
type TestCoverageSummary struct {
	Total         int `json:"total"`
	Covered       int `json:"covered"`
	Partial       int `json:"partial"`
	Gap           int `json:"gap"`
	NotApplicable int `json:"not_applicable"`
}

// TestCoverageResponse is returned by GET /projects/:id/test-coverage.
type TestCoverageResponse struct {
	GeneratedAt     time.Time             `json:"generated_at"`
	FlakyWindowRuns int                   `json:"flaky_window_runs"`
	Summary         TestCoverageSummary   `json:"summary"`
	Features        []TestCoverageFeature `json:"features"`
	Gaps            []TestCoverageGap     `json:"gaps"`
	FlakyTests      []FlakyTestDetail     `json:"flaky_tests"`
}

// normalizeFlakyWindow keeps the configurable window inside the documented
// 2..100 range and falls back to the default of 10 for invalid/legacy values.
func normalizeFlakyWindow(window int) int {
	if window < 2 || window > 100 {
		return DefaultProjectSettings().FlakyWindowRuns
	}
	return window
}

// testResultTime picks the authoritative execution time used for latest
// result selection and flaky history ordering.
func testResultTime(r TestResult) time.Time {
	if r.CompletedAt != nil && !r.CompletedAt.IsZero() {
		return r.CompletedAt.UTC()
	}
	if !r.UpdatedAt.IsZero() {
		return r.UpdatedAt.UTC()
	}
	return r.CreatedAt.UTC()
}

// newerTestResult reports whether a should be preferred over b. The UUID
// tie-break makes imports sharing a database timestamp deterministic.
func newerTestResult(a, b TestResult) bool {
	at, bt := testResultTime(a), testResultTime(b)
	if !at.Equal(bt) {
		return at.After(bt)
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID.String() > b.ID.String()
}

func latestResultsByCase(results []TestResult) map[uuid.UUID]TestResult {
	latest := map[uuid.UUID]TestResult{}
	for _, result := range results {
		current, ok := latest[result.TestCaseID]
		if !ok || newerTestResult(result, current) {
			latest[result.TestCaseID] = result
		}
	}
	return latest
}

func testEvidenceInternalURL(projectID, caseID uuid.UUID, runID, resultID *uuid.UUID) string {
	query := "tab=tests"
	if runID != nil {
		query += "&run=" + runID.String()
	}
	if resultID != nil {
		query += "&result=" + resultID.String()
	}
	if caseID != uuid.Nil {
		query += "&case=" + caseID.String()
	}
	return "/projects/" + projectID.String() + "?" + query
}

func sortedFeatureCases(cases []TestCase) []TestCase {
	out := append([]TestCase(nil), cases...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Title != out[j].Title {
			return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title)
		}
		return out[i].ID.String() < out[j].ID.String()
	})
	return out
}

// buildTestCoverage computes the feature coverage matrix, gap register and
// flaky details from a loaded workspace.
//
// Formula:
//   - not_applicable: the feature has an explicit coverage exception.
//   - covered: at least one linked case and every linked case's latest result
//     is passed.
//   - partial: at least one linked case's latest result is passed, but not all.
//   - gap: no linked cases, or no linked case has a passing latest result.
func buildTestCoverage(w Workspace, window int) TestCoverageResponse {
	window = normalizeFlakyWindow(window)
	resp := TestCoverageResponse{
		GeneratedAt:     time.Now().UTC(),
		FlakyWindowRuns: window,
		Features:        []TestCoverageFeature{},
		Gaps:            []TestCoverageGap{},
		FlakyTests:      []FlakyTestDetail{},
	}
	epicByID := map[uuid.UUID]Epic{}
	for _, epic := range w.Epics {
		epicByID[epic.ID] = epic
	}
	exceptions := map[uuid.UUID]TestCoverageException{}
	for _, exception := range w.TestCoverageExceptions {
		exceptions[exception.FeatureID] = exception
	}
	casesByFeature := map[uuid.UUID][]TestCase{}
	for _, testCase := range w.TestCases {
		if testCase.FeatureID != nil {
			casesByFeature[*testCase.FeatureID] = append(casesByFeature[*testCase.FeatureID], testCase)
		}
	}
	latestByCase := latestResultsByCase(w.TestResults)
	runsByID := map[uuid.UUID]TestRun{}
	for _, run := range w.TestRuns {
		runsByID[run.ID] = run
	}

	for _, feature := range w.Features {
		row := TestCoverageFeature{
			FeatureID:    feature.ID,
			FeatureTitle: feature.Title,
			EpicID:       feature.EpicID,
			Evidence:     []TestCoverageEvidence{},
		}
		if epic, ok := epicByID[feature.EpicID]; ok {
			row.PRDID = epic.PRDID
		}
		cases := sortedFeatureCases(casesByFeature[feature.ID])
		for _, testCase := range cases {
			row.TotalCases++
			evidence := TestCoverageEvidence{
				TestCaseID:    testCase.ID,
				TestCaseTitle: testCase.Title,
				AutomationRef: testCase.AutomationRef,
				Status:        TestNotRun,
				InternalURL:   testEvidenceInternalURL(w.Project.ID, testCase.ID, nil, nil),
			}
			if result, ok := latestByCase[testCase.ID]; ok {
				runID, resultID := result.TestRunID, result.ID
				evidence.TestRunID = &runID
				evidence.TestResultID = &resultID
				evidence.TestRunName = runsByID[result.TestRunID].Name
				evidence.Status = result.Status
				evidence.CompletedAt = result.CompletedAt
				evidence.EvidenceURL = result.EvidenceURL
				evidence.InternalURL = testEvidenceInternalURL(w.Project.ID, testCase.ID, &runID, &resultID)
				switch result.Status {
				case TestPassed:
					row.PassedCases++
				case TestFailed:
					row.FailedCases++
				default:
					row.NotRunCases++
				}
			} else {
				row.NotRunCases++
			}
			row.Evidence = append(row.Evidence, evidence)
		}

		if exception, ok := exceptions[feature.ID]; ok {
			copied := exception
			row.Exception = &copied
			row.Status = CoverageNotApplicable
			row.Reason = "Not applicable: " + exception.Reason
		} else {
			switch {
			case row.TotalCases == 0:
				row.Status = CoverageGap
				row.Reason = "No test cases linked to this feature"
			case row.PassedCases == row.TotalCases:
				row.Status = CoverageCovered
				row.Reason = "All linked test cases have a passing latest result"
			case row.PassedCases > 0:
				row.Status = CoveragePartial
				row.Reason = fmt.Sprintf("%d of %d linked test cases have a passing latest result", row.PassedCases, row.TotalCases)
			default:
				row.Status = CoverageGap
				row.Reason = "No linked test case has a passing latest result"
			}
		}

		switch row.Status {
		case CoverageCovered:
			resp.Summary.Covered++
		case CoveragePartial:
			resp.Summary.Partial++
		case CoverageGap:
			resp.Summary.Gap++
		case CoverageNotApplicable:
			resp.Summary.NotApplicable++
		}
		resp.Summary.Total++

		if row.Status != CoverageNotApplicable {
			if row.TotalCases == 0 {
				resp.Gaps = append(resp.Gaps, TestCoverageGap{
					FeatureID: row.FeatureID, FeatureTitle: row.FeatureTitle,
					Status: TestNotRun, Reason: "No test cases linked to this feature",
					InternalURL: testEvidenceInternalURL(w.Project.ID, uuid.Nil, nil, nil),
				})
			}
			for _, evidence := range row.Evidence {
				if evidence.Status == TestPassed {
					continue
				}
				reason := "Latest result is " + testResultGapLabel(evidence.Status)
				if evidence.TestResultID == nil {
					reason = "Test case has no recorded result"
				}
				caseID := evidence.TestCaseID
				resp.Gaps = append(resp.Gaps, TestCoverageGap{
					FeatureID: row.FeatureID, FeatureTitle: row.FeatureTitle,
					TestCaseID: &caseID, TestCaseTitle: evidence.TestCaseTitle,
					Status: evidence.Status, Reason: reason,
					TestRunID: evidence.TestRunID, TestResultID: evidence.TestResultID,
					EvidenceURL: evidence.EvidenceURL, InternalURL: evidence.InternalURL,
				})
			}
		}
		resp.Features = append(resp.Features, row)
	}
	resp.FlakyTests = flakyTests(w, window)
	return resp
}

func testResultGapLabel(status string) string {
	switch status {
	case TestFailed:
		return "failed"
	case TestBlocked:
		return "blocked"
	case TestSkipped:
		return "skipped"
	case TestNotRun, "":
		return "not run"
	default:
		return status
	}
}

// flakyTests returns cases that contain both a passed and a failed result
// among their most recent `window` pass/fail executions. Blocked, skipped and
// not_run results neither count toward the window nor make a case flaky.
func flakyTests(w Workspace, window int) []FlakyTestDetail {
	window = normalizeFlakyWindow(window)
	casesByID := map[uuid.UUID]TestCase{}
	for _, testCase := range w.TestCases {
		casesByID[testCase.ID] = testCase
	}
	runsByID := map[uuid.UUID]TestRun{}
	for _, run := range w.TestRuns {
		runsByID[run.ID] = run
	}
	byCase := map[uuid.UUID][]TestResult{}
	for _, result := range w.TestResults {
		if result.Status != TestPassed && result.Status != TestFailed {
			continue
		}
		byCase[result.TestCaseID] = append(byCase[result.TestCaseID], result)
	}
	details := []FlakyTestDetail{}
	for caseID, results := range byCase {
		sort.SliceStable(results, func(i, j int) bool {
			return newerTestResult(results[i], results[j])
		})
		if len(results) > window {
			results = results[:window]
		}
		passed, failed := 0, 0
		for _, result := range results {
			switch result.Status {
			case TestPassed:
				passed++
			case TestFailed:
				failed++
			}
		}
		if passed == 0 || failed == 0 {
			continue
		}
		testCase := casesByID[caseID]
		detail := FlakyTestDetail{
			TestCaseID: caseID, TestCaseTitle: testCase.Title, FeatureID: testCase.FeatureID,
			WindowRuns: window, SampleSize: len(results), Passed: passed, Failed: failed,
			History: make([]FlakyHistoryEntry, 0, len(results)),
		}
		for _, result := range results {
			runID, resultID := result.TestRunID, result.ID
			detail.History = append(detail.History, FlakyHistoryEntry{
				TestRunID: runID, TestResultID: resultID, TestRunName: runsByID[runID].Name,
				Status: result.Status, CompletedAt: result.CompletedAt,
				EvidenceURL: result.EvidenceURL,
				InternalURL: testEvidenceInternalURL(w.Project.ID, caseID, &runID, &resultID),
			})
		}
		details = append(details, detail)
	}
	sort.SliceStable(details, func(i, j int) bool {
		if details[i].TestCaseTitle != details[j].TestCaseTitle {
			return strings.ToLower(details[i].TestCaseTitle) < strings.ToLower(details[j].TestCaseTitle)
		}
		return details[i].TestCaseID.String() < details[j].TestCaseID.String()
	})
	return details
}
