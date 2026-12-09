//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/webhook"
)

// fakeActionsSnapshot is the mutable provider state used to prove that a
// re-run replaces evidence on the same build identity.
type fakeActionsSnapshot struct {
	attempt      int
	status       string
	conclusion   string
	headSHA      string
	startedAt    string
	completedAt  string
	jobID        int64
	jobName      string
	steps        []map[string]any
	artifactID   int64
	artifactName string
	omit         bool
}

type fakeActionsState struct {
	mu       sync.Mutex
	snapshot fakeActionsSnapshot
}

func (f *fakeActionsState) read() fakeActionsSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	copy := f.snapshot
	copy.steps = append([]map[string]any(nil), f.snapshot.steps...)
	return copy
}

func (f *fakeActionsState) update(mutate func(*fakeActionsSnapshot)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mutate(&f.snapshot)
}

func newFakeActionsServer(t *testing.T, state *fakeActionsState) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snapshot := state.read()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/tasks"):
			if snapshot.omit {
				w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
				return
			}
			w.Write([]byte(fmt.Sprintf(`{"total_count":1,"workflow_runs":[{
				"id":4242,"run_number":7,"name":"ci","status":%q,"head_sha":%q,
				"head_branch":"feature/ATL-12","event":"pull_request","run_started_at":%q}]}`,
				snapshot.status, snapshot.headSHA, snapshot.startedAt)))
		case strings.HasSuffix(r.URL.Path, "/actions/runs/4242/jobs"):
			steps, _ := json.Marshal(snapshot.steps)
			w.Write([]byte(fmt.Sprintf(`{"total_count":1,"jobs":[{
				"id":%d,"run_id":4242,"run_attempt":%d,"name":%q,"status":%q,"conclusion":%q,
				"runner_name":"ubuntu-latest","head_sha":%q,
				"started_at":%q,"completed_at":%q,"steps":%s}]}`,
				snapshot.jobID, snapshot.attempt, snapshot.jobName, snapshot.status, snapshot.conclusion,
				snapshot.headSHA, snapshot.startedAt, snapshot.completedAt, steps)))
		case strings.HasSuffix(r.URL.Path, "/actions/runs/4242/artifacts"):
			w.Write([]byte(fmt.Sprintf(`{"total_count":1,"artifacts":[{
				"id":%d,"name":%q,"size_in_bytes":2048,
				"archive_download_url":"http://gitea/spm/%s/actions/artifacts/%d/zip",
				"expired":false,"expires_at":"2027-01-07T10:00:00Z"}]}`,
				snapshot.artifactID, snapshot.artifactName, snapshot.artifactName, snapshot.artifactID)))
		case strings.HasSuffix(r.URL.Path, "/actions/runs/4242"):
			w.Write([]byte(fmt.Sprintf(`{"id":4242,"run_number":7,"run_attempt":%d,"name":"ci",
				"display_title":"fix checkout","status":%q,"conclusion":%q,"head_sha":%q,
				"head_branch":"feature/ATL-12","event":"pull_request",
				"html_url":"http://gitea/spm/demo/actions/runs/4242",
				"started_at":%q,"completed_at":%q,"trigger_actor":{"login":"kilany"},
				"pull_requests":[{"number":9,"url":"http://gitea/spm/demo/pulls/9"}]}`,
				snapshot.attempt, snapshot.status, snapshot.conclusion, snapshot.headSHA,
				snapshot.startedAt, snapshot.completedAt)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func deliveryPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func deliveryProjectAndRepo(t *testing.T, pool *pgxpool.Pool, repoName string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	var projectID, repoID uuid.UUID
	err := pool.QueryRow(ctx, `
		INSERT INTO projects (name, owner_id, repo_name, default_branch, app_name)
		VALUES ($1, gen_random_uuid(), $1, 'main', $1) RETURNING id`, repoName).Scan(&projectID)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id=$1`, projectID)
	})
	err = pool.QueryRow(ctx, `
		INSERT INTO git_repositories (project_id, provider, name, default_branch)
		VALUES ($1, 'gitea', $2, 'main') RETURNING id`, projectID, repoName).Scan(&repoID)
	require.NoError(t, err)
	return projectID, repoID
}

func TestDeliveryIngestion_ReconcilesRunEvidenceAndRerun(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("del01-repo-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)

	var workItemID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO work_items (project_id, type, title) VALUES ($1, 'story', 'Checkout retry')
		RETURNING id`, projectID).Scan(&workItemID))
	var pullRequestID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO pull_requests (repository_id, work_item_id, number, title)
		VALUES ($1, $2, 9, 'fix checkout') RETURNING id`, repoID, workItemID).Scan(&pullRequestID))

	state := &fakeActionsState{snapshot: fakeActionsSnapshot{
		attempt: 1, status: "completed", conclusion: "success",
		headSHA:   "sha-attempt-1",
		startedAt: "2026-12-07T10:00:00Z", completedAt: "2026-12-07T10:02:30Z",
		jobID: 501, jobName: "build",
		steps: []map[string]any{
			{"number": 1, "name": "Set up job", "status": "completed", "conclusion": "success",
				"started_at": "2026-12-07T10:00:05Z", "completed_at": "2026-12-07T10:00:10Z"},
			{"number": 2, "name": "Run tests", "status": "completed", "conclusion": "success",
				"started_at": "2026-12-07T10:00:10Z", "completed_at": "2026-12-07T10:02:20Z"},
		},
		artifactID: 9001, artifactName: "coverage-attempt-1",
	}}
	server := newFakeActionsServer(t, state)
	syncer := webhook.NewDeliverySyncer(pool, nil,
		gitengine.NewWithConfig(server.URL, "test-token", "spm"), nil)

	syncer.ReconcileNow(ctx)

	var buildID uuid.UUID
	var status, triggerEvent, triggerActor, triggerSHA, evidenceStatus string
	var attempt, jobsCount, stepsCount, artifactsCount int
	var durationMS int64
	var linkedPR, linkedItem *uuid.UUID
	var evidenceSynced *time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT id, status, attempt, trigger_event, trigger_actor, commit_sha, duration_ms,
		       pull_request_id, work_item_id, evidence_synced_at, evidence_status,
		       (SELECT COUNT(*) FROM build_jobs WHERE build_id=builds.id),
		       (SELECT COUNT(*) FROM build_steps s JOIN build_jobs j ON j.id=s.job_id WHERE j.build_id=builds.id),
		       (SELECT COUNT(*) FROM build_artifacts WHERE build_id=builds.id)
		FROM builds WHERE repository_id=$1 AND external_id='4242'`, repoID).
		Scan(&buildID, &status, &attempt, &triggerEvent, &triggerActor, &triggerSHA, &durationMS,
			&linkedPR, &linkedItem, &evidenceSynced, &evidenceStatus, &jobsCount, &stepsCount, &artifactsCount))
	assert.Equal(t, "success", status)
	assert.Equal(t, 1, attempt)
	assert.Equal(t, "pull_request", triggerEvent)
	assert.Equal(t, "kilany", triggerActor)
	assert.Equal(t, "sha-attempt-1", triggerSHA)
	assert.Equal(t, int64(150000), durationMS)
	require.NotNil(t, linkedPR)
	assert.Equal(t, pullRequestID, *linkedPR)
	require.NotNil(t, linkedItem)
	assert.Equal(t, workItemID, *linkedItem)
	require.NotNil(t, evidenceSynced)
	assert.Equal(t, "success", evidenceStatus)
	assert.Equal(t, 1, jobsCount)
	assert.Equal(t, 2, stepsCount)
	assert.Equal(t, 1, artifactsCount)

	var artifactName string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT name FROM build_artifacts WHERE build_id=$1`, buildID).Scan(&artifactName))
	assert.Equal(t, "coverage-attempt-1", artifactName)

	// Re-run: same run ID, attempt 2, new jobs/steps/artifacts. SPM must keep
	// one build row and replace the evidence for the new attempt.
	state.update(func(f *fakeActionsSnapshot) {
		f.attempt = 2
		f.headSHA = "sha-attempt-2"
		f.startedAt = "2026-12-07T11:00:00Z"
		f.completedAt = "2026-12-07T11:01:00Z"
		f.jobID = 502
		f.jobName = "build-rerun"
		f.steps = []map[string]any{
			{"number": 1, "name": "Run tests", "status": "completed", "conclusion": "success",
				"started_at": "2026-12-07T11:00:05Z", "completed_at": "2026-12-07T11:00:55Z"},
		}
		f.artifactID = 9002
		f.artifactName = "coverage-attempt-2"
	})
	syncer.ReconcileNow(ctx)

	var totalBuilds, rerunAttempt int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT COUNT(*), MAX(attempt) FROM builds WHERE repository_id=$1 AND external_id='4242'`, repoID).
		Scan(&totalBuilds, &rerunAttempt))
	assert.Equal(t, 1, totalBuilds, "a re-run updates the same build identity")
	assert.Equal(t, 2, rerunAttempt)

	var jobExternalID, jobName string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT external_id, name FROM build_jobs WHERE build_id=$1`, buildID).Scan(&jobExternalID, &jobName))
	assert.Equal(t, "502", jobExternalID)
	assert.Equal(t, "build-rerun", jobName)
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT name FROM build_artifacts WHERE build_id=$1`, buildID).Scan(&artifactName))
	assert.Equal(t, "coverage-attempt-2", artifactName)
	var rerunSteps int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM build_steps s JOIN build_jobs j ON j.id=s.job_id WHERE j.build_id=$1`, buildID).
		Scan(&rerunSteps))
	assert.Equal(t, 1, rerunSteps, "old attempt steps are replaced")

	var activityCount int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM activity_events WHERE project_id=$1 AND entity_type='build'`, projectID).
		Scan(&activityCount))
	assert.GreaterOrEqual(t, activityCount, 1)
}

func TestDeliveryIngestion_StaleInFlightBuildTimesOut(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("del01-stale-%d", time.Now().UnixNano())
	_, repoID := deliveryProjectAndRepo(t, pool, repoName)

	state := &fakeActionsState{snapshot: fakeActionsSnapshot{omit: true}}
	server := newFakeActionsServer(t, state)
	syncer := webhook.NewDeliverySyncer(pool, nil,
		gitengine.NewWithConfig(server.URL, "test-token", "spm"), nil)
	syncer.SetStaleAfter(30 * time.Minute)

	var staleID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO builds (project_id, repository_id, commit_sha, branch, provider, external_id, number,
			status, started_at, last_seen_at)
		SELECT project_id, id, 'sha-stale', 'main', 'gitea-actions', 'stale-1', '1',
		       'running', NOW() - INTERVAL '3 hours', NOW() - INTERVAL '2 hours'
		FROM git_repositories WHERE id=$1 RETURNING id`, repoID).Scan(&staleID))

	syncer.ReconcileNow(ctx)

	var status, staleReason string
	var completedAt *time.Time
	var durationMS int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT status, COALESCE(metadata->>'stale_reason',''), completed_at, COALESCE(duration_ms,0)
		FROM builds WHERE id=$1`, staleID).Scan(&status, &staleReason, &completedAt, &durationMS))
	assert.Equal(t, "timed_out", status)
	assert.Equal(t, "not observed in Gitea Actions runs", staleReason)
	require.NotNil(t, completedAt)
	assert.Positive(t, durationMS)
}
