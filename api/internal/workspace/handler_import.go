package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"spm-platform/api/internal/audit"
)

type importStepInput struct {
	Position     int    `json:"position"`
	Status       string `json:"status"`
	ActualResult string `json:"actual_result"`
	EvidenceURL  string `json:"evidence_url"`
}

type importResultInput struct {
	TestCaseID    *uuid.UUID        `json:"test_case_id"`
	Suite         string            `json:"suite"`
	Classname     string            `json:"classname"`
	Name          string            `json:"name"`
	Title         string            `json:"title"`
	AutomationRef string            `json:"automation_ref"`
	Status        string            `json:"status"`
	DurationMS    *int              `json:"duration_ms"`
	ActualResult  string            `json:"actual_result"`
	EvidenceURL   string            `json:"evidence_url"`
	Steps         []importStepInput `json:"steps"`
}

type testImportRequest struct {
	Format        string              `json:"format"`
	RunID         string              `json:"run_id"`
	Commit        string              `json:"commit"`
	Name          string              `json:"name"`
	EnvironmentID *uuid.UUID          `json:"environment_id"`
	ReleaseID     *uuid.UUID          `json:"release_id"`
	SprintID      *uuid.UUID          `json:"sprint_id"`
	BuildID       *uuid.UUID          `json:"build_id"`
	FeatureID     *uuid.UUID          `json:"feature_id"`
	Source        string              `json:"source"`
	Ref           string              `json:"ref"`
	Results       []importResultInput `json:"results"`
}

type importUnmatchedTest struct {
	Suite         string `json:"suite"`
	Classname     string `json:"classname"`
	Name          string `json:"name"`
	AutomationRef string `json:"automation_ref"`
	Identity      string `json:"identity"`
	Status        string `json:"status"`
	Reason        string `json:"reason"`
}

type importResponse struct {
	ID             uuid.UUID             `json:"id"`
	Duplicate      bool                  `json:"duplicate"`
	Total          int                   `json:"total"`
	Matched        int                   `json:"matched"`
	Created        int                   `json:"created"`
	Unmatched      int                   `json:"unmatched"`
	RunStatus      string                `json:"run_status"`
	UnmatchedTests []importUnmatchedTest `json:"unmatched_tests"`
}

type junitTestSuites struct {
	RunID  string       `xml:"run_id,attr"`
	Commit string       `xml:"commit,attr"`
	Suites []junitSuite `xml:"testsuite"`
	Cases  []junitCase  `xml:"testcase"`
}

type junitSuite struct {
	Name   string       `xml:"name,attr"`
	RunID  string       `xml:"run_id,attr"`
	Commit string       `xml:"commit,attr"`
	Suites []junitSuite `xml:"testsuite"`
	Cases  []junitCase  `xml:"testcase"`
}

type junitCase struct {
	Name          string     `xml:"name,attr"`
	Classname     string     `xml:"classname,attr"`
	AutomationRef string     `xml:"automation_ref,attr"`
	EvidenceURL   string     `xml:"evidence_url,attr"`
	Time          float64    `xml:"time,attr"`
	Failure       *junitText `xml:"failure"`
	Error         *junitText `xml:"error"`
	Skipped       *junitText `xml:"skipped"`
}

type junitText struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

// ImportTestRun handles POST /projects/:id/test-runs/import. It accepts either
// a normalized SPM JSON payload or JUnit XML. Results are matched by explicit
// case ID, automation reference, canonical suite/classname/name identity,
// legacy classname.name identity and finally title. Unmatched results are
// persisted and reported; when a feature is supplied they are created as
// automated cases instead. Importing the same run ID or commit twice returns
// the original run without writing duplicate results.
func (h *Handler) ImportTestRun(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 8*1024*1024))
	if err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "Could not read import payload")
		return
	}
	format := strings.ToLower(strings.TrimSpace(c.DefaultQuery("format", "")))
	if format == "" {
		format = strings.ToLower(strings.TrimSpace(c.GetHeader("X-SPM-Import-Format")))
	}
	if format == "" {
		if strings.HasPrefix(strings.TrimSpace(string(body)), "<") {
			format = "junit"
		} else {
			format = "json"
		}
	}
	var req testImportRequest
	if format == "junit" || format == "xml" {
		parsed, parseErr := parseJUnit(body)
		if parseErr != nil {
			apiError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "Invalid JUnit XML: "+parseErr.Error())
			return
		}
		req = parsed
		req.Source = "junit"
	} else {
		if err := json.Unmarshal(body, &req); err != nil {
			apiError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "Invalid JSON import payload")
			return
		}
		if req.Source == "" {
			req.Source = "json"
		}
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		req.Name = "Imported run " + time.Now().UTC().Format("2006-01-02 15:04")
	}
	req.Name = truncateRunes(req.Name, 255)
	req.RunID = strings.TrimSpace(firstNonEmptyText(c.Query("run_id"), c.GetHeader("X-SPM-Run-ID"), req.RunID))
	req.Commit = strings.TrimSpace(firstNonEmptyText(c.Query("commit"), c.GetHeader("X-SPM-Commit"), req.Commit, req.Ref))
	req.Ref = strings.TrimSpace(req.Ref)
	if req.Ref == "" {
		req.Ref = req.Commit
	}
	if req.Commit == "" {
		req.Commit = req.Ref
	}
	if utf8.RuneCountInString(req.RunID) > 255 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "run_id must be at most 255 characters")
		return
	}
	if utf8.RuneCountInString(req.Commit) > 64 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "commit must be at most 64 characters")
		return
	}
	req.Source = truncateRunes(strings.TrimSpace(req.Source), 32)
	req.Ref = truncateRunes(req.Ref, 255)

	environmentRaw := strings.TrimSpace(c.Query("environment_id"))
	if environmentRaw != "" {
		if id, parseErr := uuid.Parse(environmentRaw); parseErr == nil {
			req.EnvironmentID = &id
		}
	}
	featureRaw := strings.TrimSpace(c.Query("feature_id"))
	if featureRaw != "" {
		if id, parseErr := uuid.Parse(featureRaw); parseErr == nil {
			req.FeatureID = &id
		}
	}
	if req.EnvironmentID == nil {
		apiError(c, http.StatusUnprocessableEntity, "TRACEABILITY_ERROR", "An imported test run must link to an environment")
		return
	}
	if err := h.ensureBelongs(c.Request.Context(), "environments", projectID, *req.EnvironmentID); err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Environment does not belong to this project")
		return
	}
	if len(req.Results) == 0 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "The import payload contains no test results")
		return
	}
	if req.FeatureID != nil {
		if err := h.ensureBelongs(c.Request.Context(), "features", projectID, *req.FeatureID); err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Feature does not belong to this project")
			return
		}
	}
	for index := range req.Results {
		normalized, normalizeErr := normalizeImportEvidenceURL(req.Results[index].EvidenceURL)
		if normalizeErr != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("Result %d evidence_url %s", index+1, normalizeErr.Error()))
			return
		}
		req.Results[index].EvidenceURL = normalized
		for stepIndex := range req.Results[index].Steps {
			stepURL, stepErr := normalizeImportEvidenceURL(req.Results[index].Steps[stepIndex].EvidenceURL)
			if stepErr != nil {
				apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("Result %d step %d evidence_url %s", index+1, stepIndex+1, stepErr.Error()))
				return
			}
			req.Results[index].Steps[stepIndex].EvidenceURL = stepURL
		}
	}

	importKey := importIdempotencyKey(req.RunID, req.Commit)

	tx, err := h.store.DB().Begin(c.Request.Context())
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to start import transaction")
		return
	}
	defer tx.Rollback(c.Request.Context())

	// Serialize concurrent replays for the same run ID or commit before looking
	// up the existing run. Run locks always precede commit locks so opposing
	// requests cannot deadlock.
	lockKeys := []string{}
	if req.RunID != "" {
		lockKeys = append(lockKeys, "test-import:run:"+projectID.String()+":"+req.RunID)
	}
	if req.Commit != "" {
		lockKeys = append(lockKeys, "test-import:commit:"+projectID.String()+":"+req.Commit)
	}
	for _, lockKey := range lockKeys {
		if _, lockErr := tx.Exec(c.Request.Context(),
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); lockErr != nil {
			log.Printf("workspace import: acquire idempotency lock: %v", lockErr)
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to coordinate import idempotency")
			return
		}
	}
	if importKey != "" {
		var existingID uuid.UUID
		findErr := tx.QueryRow(c.Request.Context(), `
			SELECT id FROM test_runs
			WHERE project_id=$1 AND (
				import_key=$2
				OR ($3 <> '' AND import_run_id=$3)
				OR ($3 = '' AND $4 <> '' AND import_commit=$4)
				OR ($3 <> '' AND $4 <> '' AND import_commit=$4 AND import_run_id='')
			)
			ORDER BY created_at, id LIMIT 1`,
			projectID, importKey, req.RunID, req.Commit).Scan(&existingID)
		if findErr == nil {
			h.respondDuplicateImport(c, projectID, existingID, importKey, req.RunID, req.Commit, tx)
			return
		}
		if !errors.Is(findErr, pgx.ErrNoRows) {
			log.Printf("workspace import: find existing run: %v", findErr)
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to check existing imported test run")
			return
		}
	}

	runMetadata := map[string]interface{}{
		"imported": true, "source": req.Source, "ref": req.Ref,
		"run_id": req.RunID, "commit": req.Commit, "import_key": importKey,
	}
	runMetadataJSON, _ := json.Marshal(runMetadata)
	var runID uuid.UUID
	err = tx.QueryRow(c.Request.Context(), `
		INSERT INTO test_runs (project_id, release_id, sprint_id, environment_id, build_id, name, status,
		import_source, import_ref, import_run_id, import_commit, import_key, metadata, started_at)
		VALUES ($1,$2,$3,$4,$5,$6,'in_progress',$7,$8,$9,$10,$11,$12::jsonb,NOW())
		ON CONFLICT (project_id, import_key) WHERE import_key <> '' DO NOTHING
		RETURNING id`,
		projectID, req.ReleaseID, req.SprintID, req.EnvironmentID, req.BuildID, req.Name,
		req.Source, req.Ref, req.RunID, req.Commit, importKey, runMetadataJSON).Scan(&runID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Another import already recorded this run ID/commit; return its stored
		// summary and unmatched details without inserting any rows.
		var existingID uuid.UUID
		selectErr := tx.QueryRow(c.Request.Context(),
			`SELECT id FROM test_runs WHERE project_id=$1 AND import_key=$2`, projectID, importKey).Scan(&existingID)
		if selectErr != nil {
			log.Printf("workspace import: load duplicate run: %v", selectErr)
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load existing imported test run")
			return
		}
		h.respondDuplicateImport(c, projectID, existingID, importKey, req.RunID, req.Commit, tx)
		return
	}
	if err != nil {
		log.Printf("workspace import: create run: %v", err)
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create imported test run")
		return
	}

	seenCases := map[uuid.UUID]bool{}
	response := importResponse{ID: runID, UnmatchedTests: []importUnmatchedTest{}}
	for _, input := range req.Results {
		status := normalizeImportStatus(input.Status)
		if status == "" {
			status = TestNotRun
		}
		resolved, resolveErr := resolveImportCase(c.Request.Context(), tx, projectID, req.FeatureID, input, actorID(c))
		if resolveErr != nil {
			log.Printf("workspace import: resolve case %q: %v", input.Title, resolveErr)
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve imported test case")
			return
		}
		response.Total++
		if resolved.Unmatched != nil {
			unmatched := *resolved.Unmatched
			unmatched.Status = status
			identity := deriveImportIdentity(input)
			if err := persistImportUnmatched(c.Request.Context(), tx, projectID, runID, input, identity, unmatched); err != nil {
				log.Printf("workspace import: persist unmatched %q: %v", identity.display(), err)
				apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to record unmatched imported test")
				return
			}
			response.Unmatched++
			response.UnmatchedTests = append(response.UnmatchedTests, unmatched)
			continue
		}
		caseID := resolved.CaseID
		if seenCases[caseID] {
			continue
		}
		seenCases[caseID] = true
		if resolved.Created {
			response.Created++
		} else {
			response.Matched++
		}
		var completed interface{}
		if status != TestNotRun {
			completed = time.Now().UTC()
		}
		identity := deriveImportIdentity(input)
		importMetadata := map[string]interface{}{
			"source": req.Source, "run_id": req.RunID, "commit": req.Commit,
			"suite": identity.suite, "classname": identity.classname, "name": identity.name,
			"identity": identity.display(), "matched_by": resolved.MatchedBy,
		}
		if input.AutomationRef != "" {
			importMetadata["automation_ref"] = strings.TrimSpace(input.AutomationRef)
		}
		if resolved.MatchRef != "" {
			importMetadata["matched_ref"] = resolved.MatchRef
		}
		metadataJSON, _ := json.Marshal(importMetadata)
		var resultID uuid.UUID
		if err := tx.QueryRow(c.Request.Context(), `
			INSERT INTO test_results (test_run_id, test_case_id, case_revision, status, duration_ms, actual_result, evidence_url, import_metadata, completed_at)
			VALUES ($1,$2,(SELECT revision FROM test_cases WHERE id=$2),$3,$4,$5,$6,$7::jsonb,$8) RETURNING id`,
			runID, caseID, status, input.DurationMS, input.ActualResult, input.EvidenceURL, metadataJSON, completed).Scan(&resultID); err != nil {
			log.Printf("workspace import: create result for case %s: %v", caseID, err)
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to import test result")
			return
		}
		for _, step := range input.Steps {
			stepStatus := normalizeImportStatus(step.Status)
			if stepStatus == "" {
				stepStatus = TestNotRun
			}
			_, _ = tx.Exec(c.Request.Context(), `
				INSERT INTO test_step_results (test_result_id, test_step_id, case_revision, position, action, expected_result, test_data, status, actual_result, evidence_url)
				SELECT $1, id, (SELECT revision FROM test_cases WHERE id=$5), position, action, expected_result,
				       COALESCE(test_data, ''), $2, $3, $4
				FROM test_steps
				WHERE test_case_id=$5 AND position=$6
				ON CONFLICT (test_result_id, test_step_id) DO UPDATE
				SET status=EXCLUDED.status, actual_result=EXCLUDED.actual_result,
				    evidence_url=EXCLUDED.evidence_url, updated_at=NOW()`,
				resultID, stepStatus, step.ActualResult, step.EvidenceURL, caseID, step.Position)
		}
	}
	runStatus := "completed"
	var notRun int
	_ = tx.QueryRow(c.Request.Context(), `SELECT COUNT(*) FROM test_results WHERE test_run_id=$1 AND status='not_run'`, runID).Scan(&notRun)
	if notRun > 0 {
		runStatus = "in_progress"
	}
	runMetadata["import_summary"] = map[string]int{
		"total": response.Total, "matched": response.Matched,
		"created": response.Created, "unmatched": response.Unmatched,
	}
	runMetadataJSON, _ = json.Marshal(runMetadata)
	if _, err := tx.Exec(c.Request.Context(), `
		UPDATE test_runs SET status=$2::varchar, metadata=$3::jsonb,
		completed_at=CASE WHEN $2::varchar='completed' THEN NOW() ELSE NULL END,
		updated_at=NOW() WHERE id=$1`, runID, runStatus, runMetadataJSON); err != nil {
		log.Printf("workspace import: finalize run %s: %v", runID, err)
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to finalize imported test run")
		return
	}
	if err := tx.Commit(c.Request.Context()); err != nil {
		log.Printf("workspace import: commit run %s: %v", runID, err)
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to commit imported test run")
		return
	}
	response.RunStatus = runStatus
	h.recordActivity(c.Request.Context(), projectID, actorID(c), "test_run", &runID, "imported",
		fmt.Sprintf("Imported %d test result(s) from %s", response.Total, req.Source),
		map[string]interface{}{
			"matched": response.Matched, "created": response.Created, "unmatched": response.Unmatched,
			"duplicate": false, "run_id": req.RunID, "commit": req.Commit, "import_key": importKey,
		})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "test.import.completed", TargetType: "test_run", TargetID: runID.String(),
		Result: "success",
		After: map[string]any{
			"duplicate": false, "import_key": importKey, "run_id": req.RunID, "commit": req.Commit,
			"total": response.Total, "matched": response.Matched, "created": response.Created,
			"unmatched": response.Unmatched, "run_status": response.RunStatus,
		},
	})
	c.JSON(http.StatusCreated, response)
}

// importIdempotencyKey builds the unique replay key for an import. Run ID is
// authoritative when present; commit is the fallback for CI jobs that only
// publish a commit SHA.
func importIdempotencyKey(runID, commit string) string {
	runID = strings.TrimSpace(runID)
	commit = strings.TrimSpace(commit)
	switch {
	case runID != "":
		return "run:" + runID
	case commit != "":
		return "commit:" + commit
	default:
		return ""
	}
}

func (h *Handler) respondDuplicateImport(c *gin.Context, projectID, existingID uuid.UUID, importKey, runID, commit string, tx pgx.Tx) {
	response, loadErr := loadImportResponse(c.Request.Context(), tx, projectID, existingID)
	if loadErr != nil {
		log.Printf("workspace import: load duplicate summary: %v", loadErr)
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load existing import summary")
		return
	}
	_ = tx.Rollback(c.Request.Context())
	h.recordAudit(c, projectID, audit.Entry{
		Action: "test.import.completed", TargetType: "test_run", TargetID: existingID.String(),
		Result: "success", Reason: "duplicate import replay",
		After: map[string]any{
			"duplicate": true, "import_key": importKey, "run_id": runID, "commit": commit,
			"total": response.Total, "matched": response.Matched, "created": response.Created,
			"unmatched": response.Unmatched, "run_status": response.RunStatus,
		},
	})
	c.JSON(http.StatusCreated, response)
}

// importIdentityInfo holds every normalized identifier candidate for a result.
type importIdentityInfo struct {
	suite     string
	classname string
	name      string
	title     string
	ref       string
	canonical string
	legacy    string
}

func deriveImportIdentity(input importResultInput) importIdentityInfo {
	name := firstNonEmptyText(input.Name, input.Title)
	title := firstNonEmptyText(input.Title, input.Name)
	suite := strings.TrimSpace(input.Suite)
	classname := strings.TrimSpace(input.Classname)
	ref := strings.TrimSpace(input.AutomationRef)
	canonicalParts := make([]string, 0, 3)
	for _, part := range []string{suite, classname, name} {
		if part != "" {
			canonicalParts = append(canonicalParts, part)
		}
	}
	legacyParts := make([]string, 0, 2)
	for _, part := range []string{classname, name} {
		if part != "" {
			legacyParts = append(legacyParts, part)
		}
	}
	return importIdentityInfo{
		suite: suite, classname: classname, name: name, title: title, ref: ref,
		canonical: strings.Join(canonicalParts, "/"),
		legacy:    strings.Join(legacyParts, "."),
	}
}

func (i importIdentityInfo) display() string {
	return firstNonEmptyText(i.canonical, i.legacy, i.ref, i.title)
}

func parseJUnit(body []byte) (testImportRequest, error) {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	var start *xml.StartElement
	for {
		token, err := decoder.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return testImportRequest{}, fmt.Errorf("missing root element")
			}
			return testImportRequest{}, err
		}
		if element, ok := token.(xml.StartElement); ok {
			copied := element
			start = &copied
			break
		}
	}
	req := testImportRequest{Format: "junit", Name: "JUnit import " + time.Now().UTC().Format("2006-01-02 15:04")}
	add := func(testCase junitCase, suitePath []string) {
		status := TestPassed
		actual := ""
		if testCase.Failure != nil {
			status = TestFailed
			actual = strings.TrimSpace(testCase.Failure.Message + " " + testCase.Failure.Body)
		} else if testCase.Error != nil {
			status = TestFailed
			actual = strings.TrimSpace(testCase.Error.Message + " " + testCase.Error.Body)
		} else if testCase.Skipped != nil {
			status = TestSkipped
			actual = strings.TrimSpace(testCase.Skipped.Message)
		}
		duration := int(testCase.Time * 1000)
		req.Results = append(req.Results, importResultInput{
			Suite:         strings.Join(suitePath, "/"),
			Classname:     strings.TrimSpace(testCase.Classname),
			Name:          strings.TrimSpace(testCase.Name),
			AutomationRef: strings.TrimSpace(testCase.AutomationRef),
			EvidenceURL:   strings.TrimSpace(testCase.EvidenceURL),
			Status:        status,
			DurationMS:    &duration,
			ActualResult:  actual,
		})
	}
	var walkSuite func(suite junitSuite, parent []string)
	walkSuite = func(suite junitSuite, parent []string) {
		path := append([]string(nil), parent...)
		if name := strings.TrimSpace(suite.Name); name != "" {
			path = append(path, name)
		}
		for _, testCase := range suite.Cases {
			add(testCase, path)
		}
		for _, child := range suite.Suites {
			walkSuite(child, path)
		}
	}
	switch start.Name.Local {
	case "testsuites":
		var doc junitTestSuites
		if err := decoder.DecodeElement(&doc, start); err != nil {
			return testImportRequest{}, err
		}
		req.RunID = strings.TrimSpace(doc.RunID)
		req.Commit = strings.TrimSpace(doc.Commit)
		for _, suite := range doc.Suites {
			walkSuite(suite, nil)
		}
		for _, testCase := range doc.Cases {
			add(testCase, nil)
		}
	case "testsuite":
		var suite junitSuite
		if err := decoder.DecodeElement(&suite, start); err != nil {
			return testImportRequest{}, err
		}
		req.RunID = strings.TrimSpace(suite.RunID)
		req.Commit = strings.TrimSpace(suite.Commit)
		walkSuite(suite, nil)
	default:
		return testImportRequest{}, fmt.Errorf("unsupported root element <%s>", start.Name.Local)
	}
	return req, nil
}

func normalizeImportStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "passed", "pass", "success", "succeeded", "ok":
		return TestPassed
	case "failed", "fail", "failure", "error", "errored":
		return TestFailed
	case "blocked":
		return TestBlocked
	case "skipped", "skip", "pending":
		return TestSkipped
	case "not_run", "not-run", "not run":
		return TestNotRun
	default:
		return ""
	}
}

func normalizeImportEvidenceURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if utf8.RuneCountInString(raw) > 2048 {
		return "", fmt.Errorf("must be at most 2048 characters")
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return raw, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("must be an http(s) URL or an absolute application path")
	}
	return raw, nil
}

type importResolution struct {
	CaseID    uuid.UUID
	Created   bool
	MatchedBy string
	MatchRef  string
	Unmatched *importUnmatchedTest
}

func findImportCase(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, column, value string) (uuid.UUID, bool, error) {
	if value == "" {
		return uuid.Nil, false, nil
	}
	var id uuid.UUID
	var err error
	switch column {
	case "automation_ref":
		err = tx.QueryRow(ctx, `SELECT id FROM test_cases WHERE project_id=$1 AND automation_ref=$2 ORDER BY updated_at DESC, id DESC LIMIT 1`, projectID, value).Scan(&id)
	case "title":
		err = tx.QueryRow(ctx, `SELECT id FROM test_cases WHERE project_id=$1 AND title=$2 ORDER BY updated_at DESC, id DESC LIMIT 1`, projectID, value).Scan(&id)
	default:
		return uuid.Nil, false, fmt.Errorf("unsupported import match column %q", column)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return id, true, nil
}

func resolveImportCase(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, featureID *uuid.UUID, input importResultInput, actor *uuid.UUID) (importResolution, error) {
	identity := deriveImportIdentity(input)
	if input.TestCaseID != nil {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM test_cases WHERE id=$1 AND project_id=$2)`, *input.TestCaseID, projectID).Scan(&exists); err != nil {
			return importResolution{}, err
		}
		if exists {
			return importResolution{CaseID: *input.TestCaseID, MatchedBy: "test_case_id"}, nil
		}
	}
	attempted := map[string]bool{}
	candidates := []struct {
		kind  string
		value string
	}{
		{"automation_ref", identity.ref},
		{"canonical_identity", identity.canonical},
		{"legacy_identity", identity.legacy},
	}
	for _, candidate := range candidates {
		if candidate.value == "" || attempted[candidate.value] {
			continue
		}
		attempted[candidate.value] = true
		id, found, err := findImportCase(ctx, tx, projectID, "automation_ref", candidate.value)
		if err != nil {
			return importResolution{}, err
		}
		if found {
			return importResolution{CaseID: id, MatchedBy: candidate.kind, MatchRef: candidate.value}, nil
		}
	}
	for _, title := range []string{identity.title, identity.name} {
		if title == "" || attempted["title:"+title] {
			continue
		}
		attempted["title:"+title] = true
		id, found, err := findImportCase(ctx, tx, projectID, "title", title)
		if err != nil {
			return importResolution{}, err
		}
		if found {
			return importResolution{CaseID: id, MatchedBy: "title", MatchRef: title}, nil
		}
	}

	if featureID == nil {
		entry := importUnmatchedTest{
			Suite: identity.suite, Classname: identity.classname, Name: identity.name,
			AutomationRef: identity.ref, Identity: identity.display(),
			Reason: "No matching test case and no feature selected for auto-creation",
		}
		if entry.Identity == "" {
			entry.Identity = "(no identity)"
			entry.Reason = "No identifying suite/classname/name or automation reference and no feature selected"
		}
		return importResolution{Unmatched: &entry}, nil
	}
	title := firstNonEmptyText(identity.title, identity.name, identity.ref, identity.canonical, identity.legacy, "Imported automated check")
	title = truncateRunes(title, 255)
	storedRef := truncateRunes(firstNonEmptyText(identity.ref, identity.canonical, identity.legacy), 1024)
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `
		INSERT INTO test_cases (project_id, feature_id, title, type, priority, status, automation_ref)
		VALUES ($1,$2,$3,'automated','medium','ready',$4) RETURNING id`,
		projectID, *featureID, title, storedRef).Scan(&id); err != nil {
		return importResolution{}, err
	}
	if err := snapshotTestCaseVersion(ctx, tx, projectID, id, actor); err != nil {
		return importResolution{}, err
	}
	return importResolution{CaseID: id, Created: true, MatchedBy: "created", MatchRef: storedRef}, nil
}

func persistImportUnmatched(ctx context.Context, tx pgx.Tx, projectID, runID uuid.UUID, input importResultInput, identity importIdentityInfo, entry importUnmatchedTest) error {
	metadata, _ := json.Marshal(map[string]any{
		"title": strings.TrimSpace(input.Title), "matched_by": "none",
	})
	_, err := tx.Exec(ctx, `
		INSERT INTO test_import_unmatched
			(project_id, test_run_id, suite, classname, name, automation_ref, identity, status, reason, metadata)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb)`,
		projectID, runID,
		truncateRunes(identity.suite, 1024), truncateRunes(identity.classname, 1024),
		truncateRunes(identity.name, 1024), truncateRunes(identity.ref, 1024),
		truncateRunes(entry.Identity, 2048), entry.Status,
		truncateRunes(entry.Reason, 255), metadata)
	return err
}

type importRowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func loadImportResponse(ctx context.Context, q importRowQuerier, projectID, runID uuid.UUID) (importResponse, error) {
	response := importResponse{ID: runID, Duplicate: true, UnmatchedTests: []importUnmatchedTest{}}
	var status string
	var metadataBytes []byte
	if err := q.QueryRow(ctx, `SELECT status, COALESCE(metadata, '{}'::jsonb) FROM test_runs WHERE id=$1 AND project_id=$2`,
		runID, projectID).Scan(&status, &metadataBytes); err != nil {
		return importResponse{}, err
	}
	response.RunStatus = status
	metadata := map[string]any{}
	if len(metadataBytes) > 0 {
		_ = json.Unmarshal(metadataBytes, &metadata)
	}
	if rawSummary, ok := metadata["import_summary"].(map[string]any); ok {
		response.Total = intFromAny(rawSummary["total"])
		response.Matched = intFromAny(rawSummary["matched"])
		response.Created = intFromAny(rawSummary["created"])
		response.Unmatched = intFromAny(rawSummary["unmatched"])
	}
	rows, err := q.Query(ctx, `
		SELECT suite, classname, name, automation_ref, identity, status, reason
		FROM test_import_unmatched WHERE test_run_id=$1 ORDER BY created_at, id`, runID)
	if err != nil {
		return importResponse{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var item importUnmatchedTest
		if err := rows.Scan(&item.Suite, &item.Classname, &item.Name, &item.AutomationRef,
			&item.Identity, &item.Status, &item.Reason); err != nil {
			return importResponse{}, err
		}
		response.UnmatchedTests = append(response.UnmatchedTests, item)
	}
	if err := rows.Err(); err != nil {
		return importResponse{}, err
	}
	if _, ok := metadata["import_summary"]; !ok {
		var total, matched, created int
		if err := q.QueryRow(ctx, `
			SELECT COUNT(*),
			       COUNT(*) FILTER (WHERE COALESCE(import_metadata->>'matched_by','') <> 'created'),
			       COUNT(*) FILTER (WHERE import_metadata->>'matched_by' = 'created')
			FROM test_results WHERE test_run_id=$1`, runID).Scan(&total, &matched, &created); err != nil {
			return importResponse{}, err
		}
		response.Total = total + len(response.UnmatchedTests)
		response.Matched = matched
		response.Created = created
		response.Unmatched = len(response.UnmatchedTests)
	}
	return response, nil
}

func intFromAny(value any) int {
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	case int64:
		return int(typed)
	case json.Number:
		if parsed, err := typed.Int64(); err == nil {
			return int(parsed)
		}
	}
	return 0
}

func truncateRunes(value string, max int) string {
	if max <= 0 || utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	return string(runes[:max])
}
