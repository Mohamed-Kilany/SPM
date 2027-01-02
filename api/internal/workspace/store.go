package workspace

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store owns the normalized SDLC/STLC read and write queries.
type Store struct {
	db *pgxpool.Pool
}

// NewStore creates a workspace store.
func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// DB exposes the pool for handlers that need a transaction.
func (s *Store) DB() *pgxpool.Pool { return s.db }

// Load aggregates the full workspace for a project.
func (s *Store) Load(ctx context.Context, projectID uuid.UUID) (Workspace, error) {
	var w Workspace
	if err := s.loadProject(ctx, projectID, &w); err != nil {
		return Workspace{}, err
	}
	if err := s.loadMembers(ctx, projectID, &w); err != nil {
		return Workspace{}, err
	}
	if err := s.loadPlanning(ctx, projectID, &w); err != nil {
		return Workspace{}, err
	}
	if err := s.loadWorkItems(ctx, projectID, &w); err != nil {
		return Workspace{}, err
	}
	if err := s.loadPlanningMetadata(ctx, projectID, &w); err != nil {
		return Workspace{}, err
	}
	if err := s.loadTests(ctx, projectID, &w); err != nil {
		return Workspace{}, err
	}
	if err := s.loadGit(ctx, projectID, &w); err != nil {
		return Workspace{}, err
	}
	if err := s.loadDelivery(ctx, projectID, &w); err != nil {
		return Workspace{}, err
	}
	if err := s.loadLinksAndActivity(ctx, projectID, &w); err != nil {
		return Workspace{}, err
	}
	w.Metrics = computeMetrics(w)
	w.Revision = time.Now().UnixMilli()
	return w, nil
}

func (s *Store) loadProject(ctx context.Context, projectID uuid.UUID, w *Workspace) error {
	const q = `
		SELECT id, name, COALESCE(description, ''), COALESCE(key_prefix, ''), COALESCE(status, 'active'),
		       owner_id, repo_name, default_branch, app_name, COALESCE(settings, '{}'::jsonb), created_at, updated_at
		FROM projects WHERE id = $1`
	var rawSettings []byte
	err := s.db.QueryRow(ctx, q, projectID).Scan(
		&w.Project.ID, &w.Project.Name, &w.Project.Description, &w.Project.KeyPrefix,
		&w.Project.Status, &w.Project.OwnerID, &w.Project.RepoName, &w.Project.DefaultBranch,
		&w.Project.AppName, &rawSettings, &w.Project.CreatedAt, &w.Project.UpdatedAt,
	)
	if err == pgx.ErrNoRows {
		return pgx.ErrNoRows
	}
	if err != nil {
		return err
	}
	w.Project.Settings = decodeSettings(rawSettings)
	return nil
}

func (s *Store) loadMembers(ctx context.Context, projectID uuid.UUID, w *Workspace) error {
	const q = `
		SELECT pm.user_id, COALESCE(u.username, ''), COALESCE(u.email, ''), pm.role
		FROM project_members pm
		LEFT JOIN users u ON u.id = pm.user_id
		WHERE pm.project_id = $1
		ORDER BY u.username NULLS LAST`
	rows, err := s.db.Query(ctx, q, projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	w.Members = []Member{}
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Username, &m.Email, &m.Role); err != nil {
			return err
		}
		w.Members = append(w.Members, m)
	}
	return rows.Err()
}

func (s *Store) loadPlanning(ctx context.Context, projectID uuid.UUID, w *Workspace) error {
	// PRDs
	prdRows, err := s.db.Query(ctx, `
		SELECT id, project_id, title, version, status, COALESCE(summary, ''), COALESCE(content, ''),
		       COALESCE(owner_id::text, ''), COALESCE(approved_by::text, ''), approved_at, created_at, updated_at, revision
		FROM prds WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer prdRows.Close()
	w.PRDs = []PRD{}
	for prdRows.Next() {
		var p PRD
		var owner, approved string
		if err := prdRows.Scan(&p.ID, &p.ProjectID, &p.Title, &p.Version, &p.Status, &p.Summary,
			&p.Content, &owner, &approved, &p.ApprovedAt, &p.CreatedAt, &p.UpdatedAt, &p.Revision); err != nil {
			return err
		}
		p.OwnerID = parseUUIDPtr(owner)
		p.ApprovedBy = parseUUIDPtr(approved)
		w.PRDs = append(w.PRDs, p)
	}
	if err := prdRows.Err(); err != nil {
		return err
	}

	// Releases
	relRows, err := s.db.Query(ctx, `
		SELECT id, project_id, name, version, status, planned_at, released_at, milestone_at,
		       frozen_at, COALESCE(frozen_by::text, ''), COALESCE(freeze_reason, ''),
		       COALESCE(sign_off_evidence, ''), signed_off_at, COALESCE(signed_off_by::text, ''),
		       COALESCE(notes, ''), created_at, updated_at, revision
		FROM releases WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer relRows.Close()
	w.Releases = []Release{}
	for relRows.Next() {
		var r Release
		var frozenBy, signedOffBy string
		if err := relRows.Scan(&r.ID, &r.ProjectID, &r.Name, &r.Version, &r.Status, &r.PlannedAt,
			&r.ReleasedAt, &r.MilestoneAt, &r.FrozenAt, &frozenBy, &r.FreezeReason,
			&r.SignOffEvidence, &r.SignedOffAt, &signedOffBy, &r.Notes, &r.CreatedAt, &r.UpdatedAt,
			&r.Revision); err != nil {
			return err
		}
		r.FrozenBy = parseUUIDPtr(frozenBy)
		r.SignedOffBy = parseUUIDPtr(signedOffBy)
		w.Releases = append(w.Releases, r)
	}
	if err := relRows.Err(); err != nil {
		return err
	}

	// Sprints
	sprintRows, err := s.db.Query(ctx, `
		SELECT id, project_id, name, COALESCE(goal, ''), status, start_date, end_date, capacity,
		       activated_at, completed_at, COALESCE(completed_by::text, ''),
		       COALESCE(close_policy, ''), carry_over_count, created_at, updated_at, revision
		FROM sprints WHERE project_id = $1 ORDER BY start_date DESC NULLS LAST, created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer sprintRows.Close()
	w.Sprints = []Sprint{}
	for sprintRows.Next() {
		var sp Sprint
		var completedBy string
		if err := sprintRows.Scan(&sp.ID, &sp.ProjectID, &sp.Name, &sp.Goal, &sp.Status, &sp.StartDate,
			&sp.EndDate, &sp.Capacity, &sp.ActivatedAt, &sp.CompletedAt, &completedBy,
			&sp.ClosePolicy, &sp.CarryOverCount, &sp.CreatedAt, &sp.UpdatedAt, &sp.Revision); err != nil {
			return err
		}
		sp.CompletedBy = parseUUIDPtr(completedBy)
		w.Sprints = append(w.Sprints, sp)
	}
	if err := sprintRows.Err(); err != nil {
		return err
	}

	// Epics
	epicRows, err := s.db.Query(ctx, `
		SELECT id, project_id, COALESCE(prd_id::text, ''), title, COALESCE(description, ''), status, priority,
		       COALESCE(owner_id::text, ''), COALESCE(target_release_id::text, ''), start_date, due_date, created_at, updated_at, revision
		FROM epics WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer epicRows.Close()
	w.Epics = []Epic{}
	for epicRows.Next() {
		var e Epic
		var prd, owner, release string
		if err := epicRows.Scan(&e.ID, &e.ProjectID, &prd, &e.Title, &e.Description, &e.Status, &e.Priority,
			&owner, &release, &e.StartDate, &e.DueDate, &e.CreatedAt, &e.UpdatedAt, &e.Revision); err != nil {
			return err
		}
		e.PRDID = parseUUIDPtr(prd)
		e.OwnerID = parseUUIDPtr(owner)
		e.TargetReleaseID = parseUUIDPtr(release)
		w.Epics = append(w.Epics, e)
	}
	if err := epicRows.Err(); err != nil {
		return err
	}

	// Features
	featureRows, err := s.db.Query(ctx, `
		SELECT id, project_id, epic_id, title, COALESCE(description, ''), COALESCE(acceptance_criteria, ''),
		       status, priority, COALESCE(owner_id::text, ''), estimate_points,
		       COALESCE(target_release_id::text, ''), created_at, updated_at, revision
		FROM features WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer featureRows.Close()
	w.Features = []Feature{}
	for featureRows.Next() {
		var f Feature
		var owner, release string
		if err := featureRows.Scan(&f.ID, &f.ProjectID, &f.EpicID, &f.Title, &f.Description,
			&f.AcceptanceCriteria, &f.Status, &f.Priority, &owner, &f.EstimatePoints, &release,
			&f.CreatedAt, &f.UpdatedAt, &f.Revision); err != nil {
			return err
		}
		f.OwnerID = parseUUIDPtr(owner)
		f.TargetReleaseID = parseUUIDPtr(release)
		w.Features = append(w.Features, f)
	}
	return featureRows.Err()
}

const workItemColumns = `id, project_id, item_number, COALESCE(feature_id::text, ''), COALESCE(parent_id::text, ''),
	       type, title, COALESCE(description, ''), COALESCE(acceptance_criteria, ''), status, priority,
	       severity, COALESCE(assignee_id::text, ''), COALESCE(reporter_id::text, ''), estimate_points,
	       COALESCE(sprint_id::text, ''), COALESCE(release_id::text, ''), COALESCE(environment_id::text, ''),
	       due_date, COALESCE(reproduction_steps, ''), COALESCE(expected_result, ''), COALESCE(actual_result, ''),
	       labels, created_at, updated_at, closed_at, revision`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanWorkItem(row rowScanner) (WorkItem, error) {
	var it WorkItem
	var feature, parent, assignee, reporter, sprint, release, env string
	if err := row.Scan(&it.ID, &it.ProjectID, &it.ItemNumber, &feature, &parent, &it.Type,
		&it.Title, &it.Description, &it.AcceptanceCriteria, &it.Status, &it.Priority, &it.Severity,
		&assignee, &reporter, &it.EstimatePoints, &sprint, &release, &env, &it.DueDate,
		&it.ReproductionSteps, &it.ExpectedResult, &it.ActualResult, &it.Labels, &it.CreatedAt, &it.UpdatedAt,
		&it.ClosedAt, &it.Revision); err != nil {
		return WorkItem{}, err
	}
	it.FeatureID = parseUUIDPtr(feature)
	it.ParentID = parseUUIDPtr(parent)
	it.AssigneeID = parseUUIDPtr(assignee)
	it.ReporterID = parseUUIDPtr(reporter)
	it.SprintID = parseUUIDPtr(sprint)
	it.ReleaseID = parseUUIDPtr(release)
	it.EnvironmentID = parseUUIDPtr(env)
	return it, nil
}

func (s *Store) loadWorkItems(ctx context.Context, projectID uuid.UUID, w *Workspace) error {
	rows, err := s.db.Query(ctx, `SELECT `+workItemColumns+`
		FROM work_items WHERE project_id = $1 ORDER BY item_number DESC`, projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	w.WorkItems = []WorkItem{}
	for rows.Next() {
		it, err := scanWorkItem(rows)
		if err != nil {
			return err
		}
		it.Key = w.Project.KeyPrefix + "-" + strconv.FormatInt(it.ItemNumber, 10)
		w.WorkItems = append(w.WorkItems, it)
	}
	return rows.Err()
}

func (s *Store) loadTests(ctx context.Context, projectID uuid.UUID, w *Workspace) error {
	// Test cases
	caseRows, err := s.db.Query(ctx, `
		SELECT id, project_id, COALESCE(feature_id::text, ''), title, COALESCE(description, ''),
		       COALESCE(preconditions, ''), type, priority, status, COALESCE(automation_ref, ''),
		       COALESCE(owner_id::text, ''), tags, created_at, updated_at, revision
		FROM test_cases WHERE project_id = $1 ORDER BY updated_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer caseRows.Close()
	w.TestCases = []TestCase{}
	byCase := map[uuid.UUID]int{}
	for caseRows.Next() {
		var tc TestCase
		var feature, owner string
		if err := caseRows.Scan(&tc.ID, &tc.ProjectID, &feature, &tc.Title, &tc.Description,
			&tc.Preconditions, &tc.Type, &tc.Priority, &tc.Status, &tc.AutomationRef, &owner,
			&tc.Tags, &tc.CreatedAt, &tc.UpdatedAt, &tc.Revision); err != nil {
			return err
		}
		tc.FeatureID = parseUUIDPtr(feature)
		tc.OwnerID = parseUUIDPtr(owner)
		tc.Steps = []TestStep{}
		w.TestCases = append(w.TestCases, tc)
		byCase[tc.ID] = len(w.TestCases) - 1
	}
	if err := caseRows.Err(); err != nil {
		return err
	}

	// Steps for every case in the project
	stepRows, err := s.db.Query(ctx, `
		SELECT s.id, s.test_case_id, COALESCE(s.shared_step_id::text, ''), s.position, s.action,
		       s.expected_result, COALESCE(s.test_data, ''), s.created_at, s.updated_at
		FROM test_steps s
		JOIN test_cases c ON c.id = s.test_case_id
		WHERE c.project_id = $1
		ORDER BY s.test_case_id, s.position`, projectID)
	if err != nil {
		return err
	}
	defer stepRows.Close()
	for stepRows.Next() {
		var st TestStep
		var shared string
		if err := stepRows.Scan(&st.ID, &st.TestCaseID, &shared, &st.Position, &st.Action, &st.ExpectedResult,
			&st.TestData, &st.CreatedAt, &st.UpdatedAt); err != nil {
			return err
		}
		st.SharedStepID = parseUUIDPtr(shared)
		if index, ok := byCase[st.TestCaseID]; ok {
			w.TestCases[index].Steps = append(w.TestCases[index].Steps, st)
		}
	}
	if err := stepRows.Err(); err != nil {
		return err
	}

	// Test plans and suites
	planRows, err := s.db.Query(ctx, `
		SELECT id, project_id, name, COALESCE(description, ''), status,
		       COALESCE(owner_id::text, ''), start_date, end_date,
		       COALESCE(created_by::text, ''), created_at, updated_at, revision
		FROM test_plans WHERE project_id = $1
		ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'draft' THEN 1 ELSE 2 END, updated_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer planRows.Close()
	w.TestPlans = []TestPlan{}
	for planRows.Next() {
		var plan TestPlan
		var owner, creator string
		if err := planRows.Scan(&plan.ID, &plan.ProjectID, &plan.Name, &plan.Description,
			&plan.Status, &owner, &plan.StartDate, &plan.EndDate, &creator,
			&plan.CreatedAt, &plan.UpdatedAt, &plan.Revision); err != nil {
			return err
		}
		plan.OwnerID = parseUUIDPtr(owner)
		plan.CreatedBy = parseUUIDPtr(creator)
		w.TestPlans = append(w.TestPlans, plan)
	}
	if err := planRows.Err(); err != nil {
		return err
	}

	suiteRows, err := s.db.Query(ctx, `
		SELECT s.id, s.plan_id, s.name, COALESCE(s.description, ''),
		       COALESCE(s.assignee_id::text, ''), s.position, s.archived_at,
		       s.created_at, s.updated_at, s.revision
		FROM test_suites s
		JOIN test_plans p ON p.id = s.plan_id
		WHERE p.project_id = $1
		ORDER BY s.position, s.created_at`, projectID)
	if err != nil {
		return err
	}
	defer suiteRows.Close()
	w.TestSuites = []TestSuite{}
	for suiteRows.Next() {
		var suite TestSuite
		var assignee string
		if err := suiteRows.Scan(&suite.ID, &suite.PlanID, &suite.Name, &suite.Description,
			&assignee, &suite.Position, &suite.ArchivedAt, &suite.CreatedAt, &suite.UpdatedAt,
			&suite.Revision); err != nil {
			return err
		}
		suite.AssigneeID = parseUUIDPtr(assignee)
		w.TestSuites = append(w.TestSuites, suite)
	}
	if err := suiteRows.Err(); err != nil {
		return err
	}

	suiteCaseRows, err := s.db.Query(ctx, `
		SELECT sc.suite_id, sc.test_case_id, sc.position, COALESCE(sc.added_by::text, ''), sc.created_at
		FROM test_suite_cases sc
		JOIN test_suites s ON s.id = sc.suite_id
		JOIN test_plans p ON p.id = s.plan_id
		WHERE p.project_id = $1
		ORDER BY sc.suite_id, sc.position, sc.created_at`, projectID)
	if err != nil {
		return err
	}
	defer suiteCaseRows.Close()
	w.SuiteCases = []TestSuiteCase{}
	for suiteCaseRows.Next() {
		var member TestSuiteCase
		var addedBy string
		if err := suiteCaseRows.Scan(&member.SuiteID, &member.TestCaseID, &member.Position,
			&addedBy, &member.CreatedAt); err != nil {
			return err
		}
		member.AddedBy = parseUUIDPtr(addedBy)
		w.SuiteCases = append(w.SuiteCases, member)
	}
	if err := suiteCaseRows.Err(); err != nil {
		return err
	}

	// Reusable step templates
	sharedRows, err := s.db.Query(ctx, `
		SELECT id, project_id, name, action, expected_result, COALESCE(test_data, ''),
		       COALESCE(created_by::text, ''), created_at, updated_at, revision
		FROM test_shared_steps
		WHERE project_id = $1
		ORDER BY lower(name)`, projectID)
	if err != nil {
		return err
	}
	defer sharedRows.Close()
	w.SharedSteps = []TestSharedStep{}
	for sharedRows.Next() {
		var step TestSharedStep
		var creator string
		if err := sharedRows.Scan(&step.ID, &step.ProjectID, &step.Name, &step.Action,
			&step.ExpectedResult, &step.TestData, &creator, &step.CreatedAt, &step.UpdatedAt,
			&step.Revision); err != nil {
			return err
		}
		step.CreatedBy = parseUUIDPtr(creator)
		w.SharedSteps = append(w.SharedSteps, step)
	}
	if err := sharedRows.Err(); err != nil {
		return err
	}

	// Test runs
	runRows, err := s.db.Query(ctx, `
		SELECT id, project_id, COALESCE(release_id::text, ''), COALESCE(sprint_id::text, ''),
		       COALESCE(environment_id::text, ''), COALESCE(build_id::text, ''),
		       COALESCE(plan_id::text, ''), COALESCE(suite_id::text, ''),
		       plan_name, suite_name, name, status,
		       COALESCE(executed_by::text, ''), started_at, completed_at, COALESCE(import_source, ''),
		       COALESCE(import_ref, ''), COALESCE(import_run_id, ''), COALESCE(import_commit, ''),
		       COALESCE(metadata, '{}'::jsonb), created_at, updated_at, revision
		FROM test_runs WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer runRows.Close()
	w.TestRuns = []TestRun{}
	byRun := map[uuid.UUID]int{}
	for runRows.Next() {
		var tr TestRun
		var release, sprint, env, build, plan, suite, executed string
		var metadata []byte
		if err := runRows.Scan(&tr.ID, &tr.ProjectID, &release, &sprint, &env, &build,
			&plan, &suite, &tr.PlanName, &tr.SuiteName, &tr.Name,
			&tr.Status, &executed, &tr.StartedAt, &tr.CompletedAt, &tr.ImportSource, &tr.ImportRef,
			&tr.ImportRunID, &tr.ImportCommit, &metadata, &tr.CreatedAt, &tr.UpdatedAt, &tr.Revision); err != nil {
			return err
		}
		tr.ReleaseID = parseUUIDPtr(release)
		tr.SprintID = parseUUIDPtr(sprint)
		tr.EnvironmentID = parseUUIDPtr(env)
		tr.BuildID = parseUUIDPtr(build)
		tr.PlanID = parseUUIDPtr(plan)
		tr.SuiteID = parseUUIDPtr(suite)
		tr.ExecutedBy = parseUUIDPtr(executed)
		tr.Metadata = map[string]interface{}{}
		if len(metadata) > 0 {
			_ = json.Unmarshal(metadata, &tr.Metadata)
		}
		tr.Results = []TestResult{}
		w.TestRuns = append(w.TestRuns, tr)
		byRun[tr.ID] = len(w.TestRuns) - 1
	}
	if err := runRows.Err(); err != nil {
		return err
	}

	// Test results
	resultRows, err := s.db.Query(ctx, `
		SELECT r.id, r.test_run_id, r.test_case_id, r.case_revision, r.status, COALESCE(r.executed_by::text, ''),
		       r.duration_ms, COALESCE(r.actual_result, ''), COALESCE(r.evidence_url, ''),
		       COALESCE(r.import_metadata, '{}'::jsonb), COALESCE(r.bug_work_item_id::text, ''),
		       r.started_at, r.completed_at, r.created_at, r.updated_at
		FROM test_results r
		JOIN test_runs tr ON tr.id = r.test_run_id
		WHERE tr.project_id = $1
		ORDER BY r.created_at`, projectID)
	if err != nil {
		return err
	}
	defer resultRows.Close()
	w.TestResults = []TestResult{}
	byResult := map[uuid.UUID]int{}
	runResults := map[uuid.UUID][]int{}
	for resultRows.Next() {
		var tr TestResult
		var executed, bug string
		var importMetadata []byte
		if err := resultRows.Scan(&tr.ID, &tr.TestRunID, &tr.TestCaseID, &tr.CaseRevision, &tr.Status,
			&executed, &tr.DurationMS, &tr.ActualResult, &tr.EvidenceURL, &importMetadata, &bug,
			&tr.StartedAt, &tr.CompletedAt, &tr.CreatedAt, &tr.UpdatedAt); err != nil {
			return err
		}
		tr.ExecutedBy = parseUUIDPtr(executed)
		tr.BugWorkItemID = parseUUIDPtr(bug)
		tr.ImportMetadata = map[string]interface{}{}
		if len(importMetadata) > 0 {
			_ = json.Unmarshal(importMetadata, &tr.ImportMetadata)
		}
		tr.StepResults = []TestStepResult{}
		w.TestResults = append(w.TestResults, tr)
		byResult[tr.ID] = len(w.TestResults) - 1
		if _, ok := byRun[tr.TestRunID]; ok {
			runResults[tr.TestRunID] = append(runResults[tr.TestRunID], len(w.TestResults)-1)
		}
	}
	if err := resultRows.Err(); err != nil {
		return err
	}

	// Step results
	stepResultRows, err := s.db.Query(ctx, `
		SELECT sr.id, sr.test_result_id, COALESCE(sr.test_step_id::text, ''), sr.case_revision,
		       sr.position, sr.action, sr.expected_result, COALESCE(sr.test_data, ''), sr.status,
		       COALESCE(sr.actual_result, ''), COALESCE(sr.evidence_url, ''),
		       COALESCE(sr.bug_work_item_id::text, ''), sr.created_at, sr.updated_at
		FROM test_step_results sr
		JOIN test_results r ON r.id = sr.test_result_id
		JOIN test_runs tr ON tr.id = r.test_run_id
		WHERE tr.project_id = $1
		ORDER BY sr.test_result_id, sr.position, sr.created_at`, projectID)
	if err != nil {
		return err
	}
	defer stepResultRows.Close()
	w.StepResults = []TestStepResult{}
	for stepResultRows.Next() {
		var sr TestStepResult
		var step, bug string
		if err := stepResultRows.Scan(&sr.ID, &sr.TestResultID, &step, &sr.CaseRevision,
			&sr.Position, &sr.Action, &sr.ExpectedResult, &sr.TestData, &sr.Status,
			&sr.ActualResult, &sr.EvidenceURL, &bug, &sr.CreatedAt, &sr.UpdatedAt); err != nil {
			return err
		}
		sr.TestStepID = parseUUIDPtr(step)
		sr.BugWorkItemID = parseUUIDPtr(bug)
		w.StepResults = append(w.StepResults, sr)
		if index, ok := byResult[sr.TestResultID]; ok {
			w.TestResults[index].StepResults = append(w.TestResults[index].StepResults, sr)
		}
	}
	if err := stepResultRows.Err(); err != nil {
		return err
	}

	// Nest the fully-populated results under their runs. Indexes are used above
	// because appending to a slice can reallocate and invalidate pointers.
	for runID, indexes := range runResults {
		runIndex, ok := byRun[runID]
		if !ok {
			continue
		}
		w.TestRuns[runIndex].Results = make([]TestResult, 0, len(indexes))
		for _, index := range indexes {
			w.TestRuns[runIndex].Results = append(w.TestRuns[runIndex].Results, w.TestResults[index])
		}
	}

	// Feature coverage exceptions.
	exceptionRows, err := s.db.Query(ctx, `
		SELECT id, project_id, feature_id, reason, COALESCE(created_by::text, ''), created_at, updated_at
		FROM test_coverage_exceptions
		WHERE project_id = $1
		ORDER BY created_at`, projectID)
	if err != nil {
		return err
	}
	defer exceptionRows.Close()
	w.TestCoverageExceptions = []TestCoverageException{}
	for exceptionRows.Next() {
		var exception TestCoverageException
		var creator string
		if err := exceptionRows.Scan(&exception.ID, &exception.ProjectID, &exception.FeatureID,
			&exception.Reason, &creator, &exception.CreatedAt, &exception.UpdatedAt); err != nil {
			return err
		}
		exception.CreatedBy = parseUUIDPtr(creator)
		w.TestCoverageExceptions = append(w.TestCoverageExceptions, exception)
	}
	if err := exceptionRows.Err(); err != nil {
		return err
	}
	return nil
}

// Workspace snapshots are a bounded cache view. Full history, branch lists
// and tags are served by paginated repository endpoints; keeping these limits
// prevents a large repository from turning every workspace load into an
// unbounded query.
const (
	workspaceBranchesPerRepo = 200
	workspaceCommitsPerRepo  = 100
	workspaceTagsPerRepo     = 100
)

func (s *Store) loadGit(ctx context.Context, projectID uuid.UUID, w *Workspace) error {
	repoRows, err := s.db.Query(ctx, `
		SELECT id, project_id, provider, name, COALESCE(url, ''), default_branch,
		       COALESCE(default_branch_sha, ''), default_branch_protected, COALESCE(external_id, ''),
		       provider_repo_id, COALESCE(provider_full_name, ''), sync_status,
		       last_sync_attempt_at, last_synced_at, COALESCE(last_sync_error, ''), provider_updated_at,
		       COALESCE(webhook_token, ''), COALESCE(webhook_url, ''), created_at, updated_at
		FROM git_repositories WHERE project_id = $1 ORDER BY name`, projectID)
	if err != nil {
		return err
	}
	defer repoRows.Close()
	w.Repositories = []GitRepository{}
	for repoRows.Next() {
		var r GitRepository
		if err := repoRows.Scan(&r.ID, &r.ProjectID, &r.Provider, &r.Name, &r.URL,
			&r.DefaultBranch, &r.DefaultBranchSHA, &r.DefaultBranchProtected, &r.ExternalID,
			&r.ProviderRepoID, &r.ProviderFullName, &r.SyncStatus, &r.LastSyncAttemptAt,
			&r.LastSyncedAt, &r.LastSyncError, &r.ProviderUpdatedAt, &r.WebhookToken,
			&r.WebhookURL, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return err
		}
		w.Repositories = append(w.Repositories, r)
	}
	if err := repoRows.Err(); err != nil {
		return err
	}

	branchRows, err := s.db.Query(ctx, `
		SELECT id, repository_id, work_item_id, name, head_commit_sha, commit_message, protected,
		       status, created_by, created_at, updated_at, merged_at
		FROM (
			SELECT b.id, b.repository_id, COALESCE(b.work_item_id::text, '') AS work_item_id, b.name,
			       COALESCE(b.head_commit_sha, '') AS head_commit_sha,
			       COALESCE(b.commit_message, '') AS commit_message, b.protected, b.status,
			       COALESCE(b.created_by::text, '') AS created_by, b.created_at, b.updated_at, b.merged_at,
			       ROW_NUMBER() OVER (PARTITION BY b.repository_id ORDER BY b.updated_at DESC, b.name) AS rn
			FROM git_branches b
			JOIN git_repositories r ON r.id = b.repository_id
			WHERE r.project_id = $1 AND b.status <> 'deleted'
		) ranked WHERE rn <= $2 ORDER BY updated_at DESC, name`, projectID, workspaceBranchesPerRepo)
	if err != nil {
		return err
	}
	defer branchRows.Close()
	w.Branches = []GitBranch{}
	for branchRows.Next() {
		var b GitBranch
		var item, creator string
		if err := branchRows.Scan(&b.ID, &b.RepositoryID, &item, &b.Name, &b.HeadCommitSHA,
			&b.CommitMessage, &b.Protected, &b.Status, &creator, &b.CreatedAt, &b.UpdatedAt,
			&b.MergedAt); err != nil {
			return err
		}
		b.WorkItemID = parseUUIDPtr(item)
		b.CreatedBy = parseUUIDPtr(creator)
		w.Branches = append(w.Branches, b)
	}
	if err := branchRows.Err(); err != nil {
		return err
	}

	commitRows, err := s.db.Query(ctx, `
		SELECT id, repository_id, sha, branch_name, message, author_name, author_email,
		       committed_at, created_at
		FROM (
			SELECT c.id, c.repository_id, c.sha, COALESCE(c.branch_name, '') AS branch_name,
			       COALESCE(c.message, '') AS message, COALESCE(c.author_name, '') AS author_name,
			       COALESCE(c.author_email, '') AS author_email, c.committed_at, c.created_at,
			       ROW_NUMBER() OVER (PARTITION BY c.repository_id ORDER BY c.committed_at DESC, c.sha) AS rn
			FROM git_commits c
			JOIN git_repositories r ON r.id = c.repository_id
			WHERE r.project_id = $1
		) ranked WHERE rn <= $2 ORDER BY committed_at DESC, sha`, projectID, workspaceCommitsPerRepo)
	if err != nil {
		return err
	}
	defer commitRows.Close()
	w.Commits = []GitCommit{}
	for commitRows.Next() {
		var c GitCommit
		if err := commitRows.Scan(&c.ID, &c.RepositoryID, &c.SHA, &c.BranchName, &c.Message,
			&c.AuthorName, &c.AuthorEmail, &c.CommittedAt, &c.CreatedAt); err != nil {
			return err
		}
		w.Commits = append(w.Commits, c)
	}
	if err := commitRows.Err(); err != nil {
		return err
	}

	tagRows, err := s.db.Query(ctx, `
		SELECT id, repository_id, name, commit_sha, message, tagger_name, tagger_email,
		       tagged_at, created_at, updated_at
		FROM (
			SELECT t.id, t.repository_id, t.name, COALESCE(t.commit_sha, '') AS commit_sha,
			       COALESCE(t.message, '') AS message, COALESCE(t.tagger_name, '') AS tagger_name,
			       COALESCE(t.tagger_email, '') AS tagger_email, t.tagged_at, t.created_at, t.updated_at,
			       ROW_NUMBER() OVER (PARTITION BY t.repository_id ORDER BY t.name) AS rn
			FROM git_tags t
			JOIN git_repositories r ON r.id = t.repository_id
			WHERE r.project_id = $1
		) ranked WHERE rn <= $2 ORDER BY name`, projectID, workspaceTagsPerRepo)
	if err != nil {
		return err
	}
	defer tagRows.Close()
	w.Tags = []GitTag{}
	for tagRows.Next() {
		var tag GitTag
		if err := tagRows.Scan(&tag.ID, &tag.RepositoryID, &tag.Name, &tag.CommitSHA, &tag.Message,
			&tag.TaggerName, &tag.TaggerEmail, &tag.TaggedAt, &tag.CreatedAt, &tag.UpdatedAt); err != nil {
			return err
		}
		w.Tags = append(w.Tags, tag)
	}
	if err := tagRows.Err(); err != nil {
		return err
	}

	prRows, err := s.db.Query(ctx, `
		SELECT p.id, p.repository_id, COALESCE(p.work_item_id::text, ''), p.number, p.title,
		       COALESCE(p.description, ''), COALESCE(p.source_branch_id::text, ''), p.target_branch,
		       COALESCE(p.author, ''), p.status, p.review_status, COALESCE(p.merge_commit_sha, ''),
		       COALESCE(p.labels, '[]'::jsonb), COALESCE(p.requested_reviewers, '[]'::jsonb),
		       COALESCE(p.requested_reviewer_teams, '[]'::jsonb),
		       COALESCE(p.head_sha, ''), COALESCE(p.base_sha, ''), COALESCE(p.source_branch, ''),
		       COALESCE(p.html_url, ''), p.additions, p.deletions, p.changed_files, p.comments_count,
		       p.draft, p.mergeable, p.closed_at, COALESCE(p.merged_by, ''),
		       p.created_at, p.updated_at, p.merged_at
		FROM pull_requests p
		JOIN git_repositories r ON r.id = p.repository_id
		WHERE r.project_id = $1 ORDER BY p.updated_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer prRows.Close()
	w.PullRequests = []PullRequest{}
	for prRows.Next() {
		var pr PullRequest
		var item, source string
		var labels, reviewers, reviewerTeams []byte
		if err := prRows.Scan(&pr.ID, &pr.RepositoryID, &item, &pr.Number, &pr.Title, &pr.Description,
			&source, &pr.TargetBranch, &pr.Author, &pr.Status, &pr.ReviewStatus, &pr.MergeCommitSHA,
			&labels, &reviewers, &reviewerTeams, &pr.HeadSHA, &pr.BaseSHA, &pr.SourceBranch, &pr.HTMLURL,
			&pr.Additions, &pr.Deletions, &pr.ChangedFiles, &pr.CommentsCount, &pr.Draft,
			&pr.Mergeable, &pr.ClosedAt, &pr.MergedBy,
			&pr.CreatedAt, &pr.UpdatedAt, &pr.MergedAt); err != nil {
			return err
		}
		pr.WorkItemID = parseUUIDPtr(item)
		pr.SourceBranchID = parseUUIDPtr(source)
		pr.Labels = []PullRequestLabel{}
		_ = json.Unmarshal(labels, &pr.Labels)
		if pr.Labels == nil {
			pr.Labels = []PullRequestLabel{}
		}
		pr.RequestedReviewers = []string{}
		_ = json.Unmarshal(reviewers, &pr.RequestedReviewers)
		if pr.RequestedReviewers == nil {
			pr.RequestedReviewers = []string{}
		}
		pr.RequestedReviewerTeams = []string{}
		_ = json.Unmarshal(reviewerTeams, &pr.RequestedReviewerTeams)
		if pr.RequestedReviewerTeams == nil {
			pr.RequestedReviewerTeams = []string{}
		}
		w.PullRequests = append(w.PullRequests, pr)
	}
	return prRows.Err()
}

func (s *Store) loadDelivery(ctx context.Context, projectID uuid.UUID, w *Workspace) error {
	envRows, err := s.db.Query(ctx, `
		SELECT id, project_id, name, type, COALESCE(url, ''), COALESCE(health_check_url, ''),
		       deploy_strategy, requires_approval, required_approvals, approver_roles, allow_self_approval,
		       position, created_at, updated_at
		FROM environments WHERE project_id = $1 ORDER BY position, name`, projectID)
	if err != nil {
		return err
	}
	defer envRows.Close()
	w.Environments = []Environment{}
	for envRows.Next() {
		var e Environment
		var roles []byte
		if err := envRows.Scan(&e.ID, &e.ProjectID, &e.Name, &e.Type, &e.URL, &e.HealthCheckURL,
			&e.DeployStrategy, &e.RequiresApproval, &e.RequiredApprovals, &roles, &e.AllowSelfApproval,
			&e.Position, &e.CreatedAt, &e.UpdatedAt); err != nil {
			return err
		}
		e.ApproverRoles = []string{}
		if len(roles) > 0 {
			_ = json.Unmarshal(roles, &e.ApproverRoles)
		}
		if len(e.ApproverRoles) == 0 {
			e.ApproverRoles = []string{"owner", "maintainer"}
		}
		w.Environments = append(w.Environments, e)
	}
	if err := envRows.Err(); err != nil {
		return err
	}

	buildRows, err := s.db.Query(ctx, `
		SELECT id, project_id, COALESCE(repository_id::text, ''), commit_sha, branch, provider,
		       COALESCE(external_id, ''), COALESCE(number, ''), status, COALESCE(logs_url, ''),
		       COALESCE(triggered_by::text, ''), COALESCE(metadata, '{}'::jsonb), started_at,
		       completed_at, created_at, updated_at, COALESCE(pull_request_id::text, ''),
		       COALESCE(work_item_id::text, ''), attempt, trigger_event, trigger_actor,
		       COALESCE(duration_ms, 0), last_seen_at, evidence_synced_at
		FROM builds WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer buildRows.Close()
	w.Builds = []Build{}
	buildIndex := map[uuid.UUID]int{}
	for buildRows.Next() {
		var b Build
		var repo, triggered, pullRequest, workItem string
		var metadata []byte
		if err := buildRows.Scan(&b.ID, &b.ProjectID, &repo, &b.CommitSHA, &b.Branch, &b.Provider,
			&b.ExternalID, &b.Number, &b.Status, &b.LogsURL, &triggered, &metadata, &b.StartedAt,
			&b.CompletedAt, &b.CreatedAt, &b.UpdatedAt, &pullRequest, &workItem, &b.Attempt,
			&b.TriggerEvent, &b.TriggerActor, &b.DurationMS, &b.LastSeenAt, &b.EvidenceSyncedAt); err != nil {
			return err
		}
		b.RepositoryID = parseUUIDPtr(repo)
		b.TriggeredBy = parseUUIDPtr(triggered)
		b.PullRequestID = parseUUIDPtr(pullRequest)
		b.WorkItemID = parseUUIDPtr(workItem)
		b.Metadata = map[string]interface{}{}
		if len(metadata) > 0 {
			_ = json.Unmarshal(metadata, &b.Metadata)
		}
		b.Jobs = []BuildJob{}
		b.Artifacts = []BuildArtifact{}
		buildIndex[b.ID] = len(w.Builds)
		w.Builds = append(w.Builds, b)
	}
	if err := buildRows.Err(); err != nil {
		return err
	}
	if err := s.loadBuildEvidence(ctx, w, buildIndex); err != nil {
		return err
	}

	deployRows, err := s.db.Query(ctx, `
		SELECT id, project_id, environment_id, COALESCE(build_id::text, ''), COALESCE(release_id::text, ''),
		       status, health_status, sync_status, COALESCE(version, ''), COALESCE(argo_app, ''),
		       COALESCE(argo_revision, ''), COALESCE(target_revision, ''), COALESCE(source_repo_url, ''),
		       COALESCE(source_path, ''), COALESCE(images, '[]'::jsonb), COALESCE(metadata, '{}'::jsonb),
		       COALESCE(deployed_by::text, ''), COALESCE(previous_deployment_id::text, ''),
		       COALESCE(rollback_of_id::text, ''), last_observed_at, COALESCE(observed_via, ''),
		       started_at, completed_at, created_at, updated_at
		FROM deployments WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer deployRows.Close()
	w.Deployments = []Deployment{}
	deployIndex := map[uuid.UUID]int{}
	for deployRows.Next() {
		var d Deployment
		var build, release, deployedBy, previous, rollback string
		var metadata, images []byte
		if err := deployRows.Scan(&d.ID, &d.ProjectID, &d.EnvironmentID, &build, &release, &d.Status,
			&d.HealthStatus, &d.SyncStatus, &d.Version, &d.ArgoApp, &d.ArgoRevision, &d.TargetRevision,
			&d.SourceRepoURL, &d.SourcePath, &images, &metadata, &deployedBy, &previous, &rollback,
			&d.LastObservedAt, &d.ObservedVia, &d.StartedAt, &d.CompletedAt, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return err
		}
		d.BuildID = parseUUIDPtr(build)
		d.ReleaseID = parseUUIDPtr(release)
		d.DeployedBy = parseUUIDPtr(deployedBy)
		d.PreviousDeploymentID = parseUUIDPtr(previous)
		d.RollbackOfID = parseUUIDPtr(rollback)
		d.Images = []string{}
		if len(images) > 0 {
			_ = json.Unmarshal(images, &d.Images)
		}
		if d.Images == nil {
			d.Images = []string{}
		}
		d.Metadata = map[string]interface{}{}
		if len(metadata) > 0 {
			_ = json.Unmarshal(metadata, &d.Metadata)
		}
		d.Syncs = []DeploymentSync{}
		deployIndex[d.ID] = len(w.Deployments)
		w.Deployments = append(w.Deployments, d)
	}
	if err := deployRows.Err(); err != nil {
		return err
	}
	if err := s.loadDeploymentSyncs(ctx, projectID, w, deployIndex); err != nil {
		return err
	}

	healthRows, err := s.db.Query(ctx, `
		SELECT h.id, h.deployment_id, COALESCE(h.url, ''), h.status, h.http_status, h.latency_ms,
		       COALESCE(h.details, '{}'::jsonb), h.checked_at, h.created_at
		FROM health_checks h
		JOIN deployments d ON d.id = h.deployment_id
		WHERE d.project_id = $1 ORDER BY h.checked_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer healthRows.Close()
	w.HealthChecks = []HealthCheck{}
	for healthRows.Next() {
		var hc HealthCheck
		var details []byte
		if err := healthRows.Scan(&hc.ID, &hc.DeploymentID, &hc.URL, &hc.Status, &hc.HTTPStatus,
			&hc.LatencyMS, &details, &hc.CheckedAt, &hc.CreatedAt); err != nil {
			return err
		}
		if len(details) > 0 {
			_ = json.Unmarshal(details, &hc.Details)
		}
		if hc.Details == nil {
			hc.Details = map[string]interface{}{}
		}
		w.HealthChecks = append(w.HealthChecks, hc)
	}
	if err := healthRows.Err(); err != nil {
		return err
	}
	return s.loadDeliveryGovernance(ctx, projectID, w)
}

// loadDeliveryGovernance loads freeze windows, promotions with their approvals
// and audited freeze exception, and rollback operations for the delivery room.
func (s *Store) loadDeliveryGovernance(ctx context.Context, projectID uuid.UUID, w *Workspace) error {
	freezeRows, err := s.db.Query(ctx, `
		SELECT id, project_id, COALESCE(environment_id::text, ''), name, reason,
		       starts_at, ends_at, COALESCE(created_by::text, ''), created_at, updated_at
		FROM deployment_freeze_windows WHERE project_id = $1 ORDER BY starts_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer freezeRows.Close()
	w.FreezeWindows = []FreezeWindow{}
	for freezeRows.Next() {
		var f FreezeWindow
		var environment, creator string
		if err := freezeRows.Scan(&f.ID, &f.ProjectID, &environment, &f.Name, &f.Reason,
			&f.StartsAt, &f.EndsAt, &creator, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return err
		}
		f.EnvironmentID = parseUUIDPtr(environment)
		f.CreatedBy = parseUUIDPtr(creator)
		w.FreezeWindows = append(w.FreezeWindows, f)
	}
	if err := freezeRows.Err(); err != nil {
		return err
	}

	promotionRows, err := s.db.Query(ctx, `
		SELECT id, project_id, target_environment_id, COALESCE(source_environment_id::text, ''),
		       COALESCE(source_deployment_id::text, ''), COALESCE(current_deployment_id::text, ''),
		       COALESCE(release_id::text, ''), COALESCE(build_id::text, ''),
		       COALESCE(requested_by::text, ''), requested_by_name, requested_by_role, reason,
		       candidate_version, candidate_revision, current_version, current_revision,
		       version_diff, policy_checks, status, required_approvals, approver_roles,
		       allow_self_approval, freeze_blocked, freeze_window_ids, outcome,
		       COALESCE(observed_deployment_id::text, ''), COALESCE(executed_by::text, ''),
		       executed_at, completed_at, created_at, updated_at
		FROM delivery_promotions WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer promotionRows.Close()
	w.Promotions = []Promotion{}
	promotionIndex := map[uuid.UUID]int{}
	for promotionRows.Next() {
		var p Promotion
		var sourceEnv, sourceDeploy, currentDeploy, release, build, requester, observed, executor string
		var diffJSON, checksJSON, rolesJSON, windowIDsJSON []byte
		if err := promotionRows.Scan(&p.ID, &p.ProjectID, &p.TargetEnvironmentID, &sourceEnv,
			&sourceDeploy, &currentDeploy, &release, &build, &requester, &p.RequestedByName,
			&p.RequestedByRole, &p.Reason, &p.CandidateVersion, &p.CandidateRevision,
			&p.CurrentVersion, &p.CurrentRevision, &diffJSON, &checksJSON, &p.Status,
			&p.RequiredApprovals, &rolesJSON, &p.AllowSelfApproval, &p.FreezeBlocked,
			&windowIDsJSON, &p.Outcome, &observed, &executor, &p.ExecutedAt, &p.CompletedAt,
			&p.CreatedAt, &p.UpdatedAt); err != nil {
			return err
		}
		p.SourceEnvironmentID = parseUUIDPtr(sourceEnv)
		p.SourceDeploymentID = parseUUIDPtr(sourceDeploy)
		p.CurrentDeploymentID = parseUUIDPtr(currentDeploy)
		p.ReleaseID = parseUUIDPtr(release)
		p.BuildID = parseUUIDPtr(build)
		p.RequestedBy = parseUUIDPtr(requester)
		p.ObservedDeploymentID = parseUUIDPtr(observed)
		p.ExecutedBy = parseUUIDPtr(executor)
		p.VersionDiff = PromotionVersionDiff{ImagesAdded: []string{}, ImagesRemoved: []string{}}
		if len(diffJSON) > 0 {
			_ = json.Unmarshal(diffJSON, &p.VersionDiff)
		}
		if p.VersionDiff.ImagesAdded == nil {
			p.VersionDiff.ImagesAdded = []string{}
		}
		if p.VersionDiff.ImagesRemoved == nil {
			p.VersionDiff.ImagesRemoved = []string{}
		}
		p.PolicyChecks = []PromotionPolicyCheck{}
		if len(checksJSON) > 0 {
			_ = json.Unmarshal(checksJSON, &p.PolicyChecks)
		}
		p.ApproverRoles = []string{}
		if len(rolesJSON) > 0 {
			_ = json.Unmarshal(rolesJSON, &p.ApproverRoles)
		}
		p.FreezeWindowIDs = []string{}
		if len(windowIDsJSON) > 0 {
			_ = json.Unmarshal(windowIDsJSON, &p.FreezeWindowIDs)
		}
		p.Approvals = []PromotionApproval{}
		promotionIndex[p.ID] = len(w.Promotions)
		w.Promotions = append(w.Promotions, p)
	}
	if err := promotionRows.Err(); err != nil {
		return err
	}

	approvalRows, err := s.db.Query(ctx, `
		SELECT id, project_id, promotion_id, COALESCE(approver_id::text, ''), approver_name,
		       approver_role, decision, comment, created_at
		FROM delivery_promotion_approvals WHERE project_id = $1 ORDER BY created_at ASC`, projectID)
	if err != nil {
		return err
	}
	defer approvalRows.Close()
	for approvalRows.Next() {
		var a PromotionApproval
		var approver string
		if err := approvalRows.Scan(&a.ID, &a.ProjectID, &a.PromotionID, &approver,
			&a.ApproverName, &a.ApproverRole, &a.Decision, &a.Comment, &a.CreatedAt); err != nil {
			return err
		}
		a.ApproverID = parseUUIDPtr(approver)
		if slot, ok := promotionIndex[a.PromotionID]; ok {
			w.Promotions[slot].Approvals = append(w.Promotions[slot].Approvals, a)
		}
	}
	if err := approvalRows.Err(); err != nil {
		return err
	}

	exceptionRows, err := s.db.Query(ctx, `
		SELECT id, project_id, promotion_id, window_ids, reason, COALESCE(granted_by::text, ''),
		       granted_by_name, created_at
		FROM delivery_promotion_freeze_exceptions
		WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer exceptionRows.Close()
	for exceptionRows.Next() {
		var e PromotionFreezeException
		var windowIDs []byte
		var grantedBy string
		if err := exceptionRows.Scan(&e.ID, &e.ProjectID, &e.PromotionID, &windowIDs,
			&e.Reason, &grantedBy, &e.GrantedByName, &e.CreatedAt); err != nil {
			return err
		}
		e.GrantedBy = parseUUIDPtr(grantedBy)
		e.WindowIDs = []string{}
		if len(windowIDs) > 0 {
			_ = json.Unmarshal(windowIDs, &e.WindowIDs)
		}
		if slot, ok := promotionIndex[e.PromotionID]; ok && w.Promotions[slot].FreezeException == nil {
			copy := e
			w.Promotions[slot].FreezeException = &copy
		}
	}
	if err := exceptionRows.Err(); err != nil {
		return err
	}

	rollbackRows, err := s.db.Query(ctx, `
		SELECT id, project_id, environment_id, deployment_id, target_deployment_id,
		       COALESCE(requested_by::text, ''), requested_by_name, reason, impact, status,
		       outcome, COALESCE(observed_deployment_id::text, ''), COALESCE(executed_by::text, ''),
		       executed_at, completed_at, created_at, updated_at
		FROM deployment_rollbacks WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer rollbackRows.Close()
	w.DeploymentRollbacks = []DeploymentRollback{}
	for rollbackRows.Next() {
		var r DeploymentRollback
		var requester, observed, executor string
		var impactJSON []byte
		if err := rollbackRows.Scan(&r.ID, &r.ProjectID, &r.EnvironmentID, &r.DeploymentID,
			&r.TargetDeploymentID, &requester, &r.RequestedByName, &r.Reason, &impactJSON,
			&r.Status, &r.Outcome, &observed, &executor, &r.ExecutedAt, &r.CompletedAt,
			&r.CreatedAt, &r.UpdatedAt); err != nil {
			return err
		}
		r.RequestedBy = parseUUIDPtr(requester)
		r.ObservedDeploymentID = parseUUIDPtr(observed)
		r.ExecutedBy = parseUUIDPtr(executor)
		r.Impact = RollbackImpact{ImagesAdded: []string{}, ImagesRemoved: []string{}}
		if len(impactJSON) > 0 {
			_ = json.Unmarshal(impactJSON, &r.Impact)
		}
		if r.Impact.ImagesAdded == nil {
			r.Impact.ImagesAdded = []string{}
		}
		if r.Impact.ImagesRemoved == nil {
			r.Impact.ImagesRemoved = []string{}
		}
		w.DeploymentRollbacks = append(w.DeploymentRollbacks, r)
	}
	return rollbackRows.Err()
}

func (s *Store) loadLinksAndActivity(ctx context.Context, projectID uuid.UUID, w *Workspace) error {
	linkRows, err := s.db.Query(ctx, `
		SELECT id, project_id, source_type, source_id, target_type, target_id, link_type,
		       COALESCE(created_by::text, ''), created_at
		FROM artifact_links WHERE project_id = $1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer linkRows.Close()
	w.Links = []ArtifactLink{}
	for linkRows.Next() {
		var l ArtifactLink
		var creator string
		if err := linkRows.Scan(&l.ID, &l.ProjectID, &l.SourceType, &l.SourceID, &l.TargetType,
			&l.TargetID, &l.LinkType, &creator, &l.CreatedAt); err != nil {
			return err
		}
		l.CreatedBy = parseUUIDPtr(creator)
		w.Links = append(w.Links, l)
	}
	if err := linkRows.Err(); err != nil {
		return err
	}

	activityRows, err := s.db.Query(ctx, `
		SELECT id, project_id, COALESCE(actor_id::text, ''), entity_type, COALESCE(entity_id::text, ''), action,
		       COALESCE(summary, ''), COALESCE(metadata, '{}'::jsonb), created_at
		FROM activity_events WHERE project_id = $1 ORDER BY created_at DESC LIMIT 200`, projectID)
	if err != nil {
		return err
	}
	defer activityRows.Close()
	w.Activity = []ActivityEvent{}
	for activityRows.Next() {
		var a ActivityEvent
		var actor, entity string
		var metadata []byte
		if err := activityRows.Scan(&a.ID, &a.ProjectID, &actor, &a.EntityType, &entity,
			&a.Action, &a.Summary, &metadata, &a.CreatedAt); err != nil {
			return err
		}
		a.ActorID = parseUUIDPtr(actor)
		a.EntityID = parseUUIDPtr(entity)
		if len(metadata) > 0 {
			_ = json.Unmarshal(metadata, &a.Metadata)
		}
		if a.Metadata == nil {
			a.Metadata = map[string]interface{}{}
		}
		w.Activity = append(w.Activity, a)
	}
	return activityRows.Err()
}

// loadBuildEvidence attaches provider jobs, steps and artifacts with one query
// per table rather than a per-build fan-out.
func (s *Store) loadBuildEvidence(ctx context.Context, w *Workspace, buildIndex map[uuid.UUID]int) error {
	if len(w.Builds) == 0 {
		return nil
	}
	buildIDs := make([]string, 0, len(w.Builds))
	for _, build := range w.Builds {
		buildIDs = append(buildIDs, build.ID.String())
	}

	jobRows, err := s.db.Query(ctx, `
		SELECT id, build_id, external_id, name, status, conclusion, runner_name, head_sha, logs_url,
		       started_at, completed_at, COALESCE(duration_ms, 0)
		FROM build_jobs WHERE build_id = ANY($1::uuid[]) ORDER BY created_at, external_id`, buildIDs)
	if err != nil {
		return err
	}
	defer jobRows.Close()
	jobs := []BuildJob{}
	for jobRows.Next() {
		var job BuildJob
		job.Steps = []BuildStep{}
		if err := jobRows.Scan(&job.ID, &job.BuildID, &job.ExternalID, &job.Name, &job.Status,
			&job.Conclusion, &job.RunnerName, &job.HeadSHA, &job.LogsURL, &job.StartedAt,
			&job.CompletedAt, &job.DurationMS); err != nil {
			return err
		}
		jobs = append(jobs, job)
	}
	if err := jobRows.Err(); err != nil {
		return err
	}

	if len(jobs) > 0 {
		jobIDs := make([]string, 0, len(jobs))
		jobSlots := map[uuid.UUID]int{}
		for index, job := range jobs {
			jobIDs = append(jobIDs, job.ID.String())
			jobSlots[job.ID] = index
		}
		stepRows, err := s.db.Query(ctx, `
			SELECT id, job_id, number, name, status, conclusion, started_at, completed_at,
			       COALESCE(duration_ms, 0)
			FROM build_steps WHERE job_id = ANY($1::uuid[]) ORDER BY job_id, number`, jobIDs)
		if err != nil {
			return err
		}
		defer stepRows.Close()
		for stepRows.Next() {
			var step BuildStep
			if err := stepRows.Scan(&step.ID, &step.JobID, &step.Number, &step.Name, &step.Status,
				&step.Conclusion, &step.StartedAt, &step.CompletedAt, &step.DurationMS); err != nil {
				return err
			}
			if slot, ok := jobSlots[step.JobID]; ok {
				jobs[slot].Steps = append(jobs[slot].Steps, step)
			}
		}
		if err := stepRows.Err(); err != nil {
			return err
		}
	}
	for _, job := range jobs {
		if slot, ok := buildIndex[job.BuildID]; ok {
			w.Builds[slot].Jobs = append(w.Builds[slot].Jobs, job)
		}
	}

	artifactRows, err := s.db.Query(ctx, `
		SELECT id, build_id, external_id, name, size_bytes, download_url, expired, expires_at,
		       created_at, updated_at
		FROM build_artifacts WHERE build_id = ANY($1::uuid[]) ORDER BY created_at, external_id`, buildIDs)
	if err != nil {
		return err
	}
	defer artifactRows.Close()
	for artifactRows.Next() {
		var artifact BuildArtifact
		if err := artifactRows.Scan(&artifact.ID, &artifact.BuildID, &artifact.ExternalID, &artifact.Name,
			&artifact.SizeBytes, &artifact.DownloadURL, &artifact.Expired, &artifact.ExpiresAt,
			&artifact.CreatedAt, &artifact.UpdatedAt); err != nil {
			return err
		}
		if slot, ok := buildIndex[artifact.BuildID]; ok {
			w.Builds[slot].Artifacts = append(w.Builds[slot].Artifacts, artifact)
		}
	}
	return artifactRows.Err()
}

// deploymentSyncHistoryLimit bounds the per-deployment evidence returned in
// the workspace snapshot. Older observations remain in the database for audit
// and can be added to an export later without inflating every page load.
const deploymentSyncHistoryLimit = 20

func (s *Store) loadDeploymentSyncs(ctx context.Context, projectID uuid.UUID, w *Workspace, deployIndex map[uuid.UUID]int) error {
	rows, err := s.db.Query(ctx, `
		SELECT s.id, s.deployment_id, s.app_name, s.sync_status, s.health_status, s.revision,
		       s.target_revision, s.source_repo_url, s.source_path, s.images, s.details,
		       s.observed_via, s.observed_at, s.created_at
		FROM deployment_syncs s
		JOIN deployments d ON d.id = s.deployment_id
		WHERE d.project_id = $1
		ORDER BY s.observed_at DESC, s.created_at DESC`, projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sync DeploymentSync
		var images, details []byte
		if err := rows.Scan(&sync.ID, &sync.DeploymentID, &sync.AppName, &sync.SyncStatus,
			&sync.HealthStatus, &sync.Revision, &sync.TargetRevision, &sync.SourceRepoURL,
			&sync.SourcePath, &images, &details, &sync.ObservedVia, &sync.ObservedAt,
			&sync.CreatedAt); err != nil {
			return err
		}
		sync.Images = []string{}
		if len(images) > 0 {
			_ = json.Unmarshal(images, &sync.Images)
		}
		if sync.Images == nil {
			sync.Images = []string{}
		}
		sync.Details = map[string]interface{}{}
		if len(details) > 0 {
			_ = json.Unmarshal(details, &sync.Details)
		}
		slot, ok := deployIndex[sync.DeploymentID]
		if !ok || len(w.Deployments[slot].Syncs) >= deploymentSyncHistoryLimit {
			continue
		}
		w.Deployments[slot].Syncs = append(w.Deployments[slot].Syncs, sync)
	}
	return rows.Err()
}

func computeMetrics(w Workspace) Metrics {
	m := Metrics{
		PRDCount:        len(w.PRDs),
		EpicCount:       len(w.Epics),
		FeatureCount:    len(w.Features),
		WorkItemCount:   len(w.WorkItems),
		TestCaseCount:   len(w.TestCases),
		TestRunCount:    len(w.TestRuns),
		DeploymentCount: len(w.Deployments),
		TestTrend:       []TestTrendPoint{},
	}
	for _, it := range w.WorkItems {
		if it.Type == TypeBug && it.Status != StatusClosed && it.Status != StatusCancelled && it.Status != StatusVerified {
			m.OpenBugCount++
		}
	}
	totalResults := 0
	passed := 0
	for _, r := range w.TestResults {
		totalResults++
		if r.Status == TestPassed {
			passed++
		}
	}
	if totalResults > 0 {
		m.PassRate = float64(passed) / float64(totalResults) * 100
	}
	testedFeatures := map[uuid.UUID]bool{}
	for _, tc := range w.TestCases {
		if tc.FeatureID != nil {
			testedFeatures[*tc.FeatureID] = true
		}
	}
	for _, f := range w.Features {
		if !testedFeatures[f.ID] {
			m.UntestedFeatures++
		}
	}
	linkedFeatures := map[uuid.UUID]bool{}
	for _, it := range w.WorkItems {
		if it.FeatureID != nil {
			linkedFeatures[*it.FeatureID] = true
		}
	}
	for _, f := range w.Features {
		if !linkedFeatures[f.ID] {
			m.UnlinkedFeatures++
		}
	}
	if len(w.Features) > 0 {
		m.CoveragePercent = float64(len(w.Features)-m.UntestedFeatures) / float64(len(w.Features)) * 100
	}
	currentEnvironment := map[uuid.UUID]bool{}
	for _, d := range w.Deployments {
		// Deployments are ordered newest first. Drift is a current-state
		// signal, so only the latest row per environment counts; an old
		// out-of-sync revision that recovered must not keep the metric red.
		isCurrent := !currentEnvironment[d.EnvironmentID]
		currentEnvironment[d.EnvironmentID] = true
		if d.HealthStatus == "healthy" || d.Status == "healthy" {
			m.HealthyDeployments++
		}
		if d.HealthStatus == "degraded" || d.HealthStatus == "unhealthy" || d.Status == "degraded" {
			m.DegradedDeployments++
		}
		if isCurrent && d.SyncStatus == "out_of_sync" {
			m.DriftedDeployments++
		}
	}
	m.FlakyTestCount = len(flakyTests(w, w.Project.Settings.FlakyWindowRunsFor()))
	m.TestTrend = testTrend(w)
	m.CycleTimeHours = cycleTimeHours(w)
	m.DeliveryConfidence = deliveryConfidence(w, m)
	return m
}

// flakyTestCount retains the helper signature used by older tests while using
// the shared windowed detector with the default window.
func flakyTestCount(w Workspace) int {
	return len(flakyTests(w, DefaultProjectSettings().FlakyWindowRunsFor()))
}

func testTrend(w Workspace) []TestTrendPoint {
	points := make([]TestTrendPoint, 0, len(w.TestRuns))
	// TestRuns are newest-first; produce the last 12 completed runs oldest-first.
	for _, run := range w.TestRuns {
		if run.Status != "completed" && run.Status != "aborted" {
			continue
		}
		total, pass, fail := 0, 0, 0
		for _, result := range run.Results {
			if result.Status == TestNotRun {
				continue
			}
			total++
			switch result.Status {
			case TestPassed:
				pass++
			case TestFailed:
				fail++
			}
		}
		point := TestTrendPoint{
			RunID: run.ID, Name: run.Name, Total: total, Passed: pass, Failed: fail,
			Date: run.CreatedAt.UTC().Format("2006-01-02"),
		}
		if total > 0 {
			point.PassRate = float64(pass) / float64(total) * 100
		}
		points = append(points, point)
		if len(points) == 12 {
			break
		}
	}
	for i, j := 0, len(points)-1; i < j; i, j = i+1, j-1 {
		points[i], points[j] = points[j], points[i]
	}
	return points
}

func cycleTimeHours(w Workspace) float64 {
	var total float64
	var count int
	for _, item := range w.WorkItems {
		if item.ClosedAt == nil || item.CreatedAt.IsZero() || item.ClosedAt.Before(item.CreatedAt) {
			continue
		}
		total += item.ClosedAt.Sub(item.CreatedAt).Hours()
		count++
	}
	if count == 0 {
		return 0
	}
	return total / float64(count)
}

func deliveryConfidence(w Workspace, m Metrics) float64 {
	if len(w.Features) == 0 && len(w.WorkItems) == 0 {
		return 0
	}
	score := 0.0
	score += m.PassRate * 0.35
	score += m.CoveragePercent * 0.25
	if len(w.Environments) > 0 {
		score += (float64(m.HealthyDeployments) / float64(len(w.Environments))) * 0.20 * 100
	}
	openCritical := 0
	for _, item := range w.WorkItems {
		if item.Type == TypeBug && item.Status != StatusClosed && item.Status != StatusCancelled && item.Status != StatusVerified &&
			item.Priority == PriorityCritical {
			openCritical++
		}
	}
	bugScore := 100.0
	if openCritical > 0 {
		bugScore = 0
	} else if m.OpenBugCount > 0 {
		bugScore = 70
	}
	score += bugScore * 0.20
	if score > 100 {
		return 100
	}
	if score < 0 {
		return 0
	}
	return score
}

func decodeSettings(raw []byte) ProjectSettings {
	settings := DefaultProjectSettings()
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &settings)
	}
	settings.MergePolicy = settings.MergePolicy.Normalized()
	return settings
}

func parseUUIDPtr(raw string) *uuid.UUID {
	if raw == "" {
		return nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return nil
	}
	return &id
}

func nullString(raw string) interface{} {
	if raw == "" {
		return nil
	}
	return raw
}

func fmtTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func requireProject(ctx context.Context, db *pgxpool.Pool, projectID uuid.UUID) error {
	var exists bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE id = $1)`, projectID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return pgx.ErrNoRows
	}
	return nil
}

func parseTimePtr(raw *string) (*time.Time, error) {
	if raw == nil || *raw == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, *raw); err == nil {
		return &t, nil
	}
	if t, err := time.Parse("2006-01-02", *raw); err == nil {
		return &t, nil
	}
	return nil, fmt.Errorf("invalid timestamp %q: expected RFC3339 or YYYY-MM-DD", *raw)
}
