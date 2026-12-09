package gitengine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workflowRequestLog records the Actions paths the client requested.
type workflowRequestLog struct {
	mu    sync.Mutex
	paths []string
}

func (l *workflowRequestLog) add(path string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.paths = append(l.paths, path)
}

func (l *workflowRequestLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.paths...)
}

// newWorkflowGitea serves the Actions endpoints DEL-01 depends on.
func newWorkflowGitea(t *testing.T, runJSON, jobsJSON, artifactsJSON string) (*httptest.Server, *workflowRequestLog) {
	t.Helper()
	requests := &workflowRequestLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "token test-token", r.Header.Get("Authorization"))
		requests.add(r.URL.Path + "?" + r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/tasks"):
			w.Write([]byte(`{"total_count":2,"workflow_runs":` + runJSON + `}`))
		case strings.HasSuffix(r.URL.Path, "/actions/runs/42"):
			w.Write([]byte(`{"id":42,"run_number":7,"run_attempt":2,"name":"ci","display_title":"fix checkout",
				"status":"completed","conclusion":"success","head_sha":"abc123","head_branch":"feature/ATL-12",
				"event":"pull_request","html_url":"http://gitea/spm/demo/actions/runs/42",
				"started_at":"2026-12-07T10:00:00Z","completed_at":"2026-12-07T10:02:30Z",
				"trigger_actor":{"login":"kilany"},
				"pull_requests":[{"number":9,"url":"http://gitea/spm/demo/pulls/9"}]}`))
		case strings.HasSuffix(r.URL.Path, "/actions/runs/42/jobs"):
			w.Write([]byte(jobsJSON))
		case strings.HasSuffix(r.URL.Path, "/actions/runs/42/artifacts"):
			w.Write([]byte(artifactsJSON))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, requests
}

func TestListWorkflowRunsOrdersNewestFirst(t *testing.T) {
	srv, requests := newWorkflowGitea(t, `[
		{"id":7,"run_number":3,"name":"ci","status":"success","head_sha":"older","head_branch":"main",
		 "run_started_at":"2026-12-07T09:00:00Z"},
		{"id":8,"run_number":4,"name":"ci","status":"running","head_sha":"newer","head_branch":"main",
		 "run_started_at":"2026-12-07T10:00:00Z"}]`, `{}`, `{}`)
	client := NewWithConfig(srv.URL, "test-token", "spm")

	runs, err := client.ListWorkflowRuns(context.Background(), "demo", 50)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	assert.Equal(t, int64(8), runs[0].ID)
	assert.Equal(t, int64(7), runs[1].ID)
	paths := requests.list()
	require.Len(t, paths, 1)
	assert.Contains(t, paths[0], "/repos/spm/demo/actions/tasks")
	assert.Contains(t, paths[0], "limit=50")
}

func TestGetWorkflowRunParsesAttemptTriggerAndPullRequests(t *testing.T) {
	srv, _ := newWorkflowGitea(t, `[]`, `{}`, `{}`)
	client := NewWithConfig(srv.URL, "test-token", "spm")

	run, err := client.GetWorkflowRun(context.Background(), "demo", 42)
	require.NoError(t, err)
	assert.Equal(t, int64(42), run.ID)
	assert.Equal(t, 2, run.RunAttempt)
	assert.Equal(t, "kilany", run.TriggerActor.Login)
	assert.Equal(t, "pull_request", run.Event)
	require.Len(t, run.PullRequests, 1)
	assert.Equal(t, int64(9), run.PullRequests[0].Number)
	require.NotNil(t, run.StartedAt)
	require.NotNil(t, run.CompletedAt)
	assert.Equal(t, 150000, int(run.CompletedAt.Sub(*run.StartedAt).Milliseconds()))
}

func TestListWorkflowJobsParsesInlineSteps(t *testing.T) {
	jobs := `{"total_count":1,"jobs":[{
		"id":501,"run_id":42,"run_attempt":2,"name":"build","status":"completed","conclusion":"success",
		"runner_name":"ubuntu-latest","head_sha":"abc123",
		"html_url":"http://gitea/spm/demo/actions/runs/42/jobs/501",
		"started_at":"2026-12-07T10:00:05Z","completed_at":"2026-12-07T10:01:35Z",
		"steps":[
			{"number":1,"name":"Set up job","status":"completed","conclusion":"success",
			 "started_at":"2026-12-07T10:00:05Z","completed_at":"2026-12-07T10:00:10Z"},
			{"number":2,"name":"Run tests","status":"completed","conclusion":"success",
			 "started_at":"2026-12-07T10:00:10Z","completed_at":"2026-12-07T10:01:35Z"}
		]}]}`
	srv, requests := newWorkflowGitea(t, `[]`, jobs, `{}`)
	client := NewWithConfig(srv.URL, "test-token", "spm")

	list, err := client.ListWorkflowJobs(context.Background(), "demo", 42)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, int64(501), list[0].ID)
	assert.Equal(t, 2, list[0].RunAttempt)
	assert.Equal(t, "build", list[0].Name)
	assert.Equal(t, "ubuntu-latest", list[0].RunnerName)
	require.Len(t, list[0].Steps, 2)
	assert.Equal(t, "Run tests", list[0].Steps[1].Name)
	assert.Equal(t, 2, list[0].Steps[1].Number)
	paths := requests.list()
	require.Len(t, paths, 1)
	assert.Contains(t, paths[0], "/actions/runs/42/jobs")
	assert.Contains(t, paths[0], "limit=100")
}

func TestListWorkflowArtifactsParsesEvidence(t *testing.T) {
	artifacts := `{"total_count":1,"artifacts":[{
		"id":9001,"name":"coverage","size_in_bytes":2048,
		"archive_download_url":"http://gitea/spm/demo/actions/artifacts/9001/zip",
		"expired":false,"expires_at":"2027-01-07T10:00:00Z",
		"created_at":"2026-12-07T10:02:00Z"}]}`
	srv, requests := newWorkflowGitea(t, `[]`, `{}`, artifacts)
	client := NewWithConfig(srv.URL, "test-token", "spm")

	list, err := client.ListWorkflowArtifacts(context.Background(), "demo", 42)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, int64(9001), list[0].ID)
	assert.Equal(t, "coverage", list[0].Name)
	assert.Equal(t, int64(2048), list[0].SizeInBytes)
	assert.False(t, list[0].Expired)
	require.NotNil(t, list[0].ExpiresAt)
	paths := requests.list()
	require.Len(t, paths, 1)
	assert.Contains(t, paths[0], "/actions/runs/42/artifacts")
}

func TestWorkflowEvidenceRejectsInvalidRunID(t *testing.T) {
	client := NewWithConfig("http://127.0.0.1:1", "test-token", "spm")
	ctx := context.Background()

	_, err := client.GetWorkflowRun(ctx, "demo", 0)
	require.Error(t, err)
	_, err = client.ListWorkflowJobs(ctx, "demo", -1)
	require.Error(t, err)
	_, err = client.ListWorkflowArtifacts(ctx, "demo", 0)
	require.Error(t, err)
}

func TestWorkflowRunJSONMatchesProviderSchema(t *testing.T) {
	// Guard the field names against accidental renaming: the fake above decodes
	// into the real struct, and this test asserts the raw keys stay aligned.
	var run WorkflowRunDetail
	require.NoError(t, json.Unmarshal([]byte(`{"run_attempt":3,"trigger_actor":{"login":"actor"},
		"pull_requests":[{"number":12}],"started_at":"2026-12-07T10:00:00Z"}`), &run))
	assert.Equal(t, 3, run.RunAttempt)
	assert.Equal(t, "actor", run.TriggerActor.Login)
	require.Len(t, run.PullRequests, 1)
	assert.Equal(t, int64(12), run.PullRequests[0].Number)
}
